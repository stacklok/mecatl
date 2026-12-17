package sessiongate_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// heldBarrier returns an append barrier and its idempotent release. Call it
// after newFixture so the cleanup release runs before the Manager shutdown.
func heldBarrier(t *testing.T) (chan struct{}, func()) {
	t.Helper()
	ch := make(chan struct{})
	release := sync.OnceFunc(func() { close(ch) })
	t.Cleanup(release)
	return ch, release
}

// promptly runs fn and fails if it does not return within the safety net,
// proving the call never waits on the held storage append.
func promptly(t *testing.T, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatalf("%s blocked while storage append was held", name)
	}
}

// requireNotDone fails if ch already delivered a value.
func requireNotDone[T any](t *testing.T, name string, ch <-chan T) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s returned %v while storage append was held", name, v)
	default:
	}
}

// requireDone waits for done to close within the safety net.
func requireDone(t *testing.T, name string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatalf("%s did not end while storage append was held", name)
	}
}

func TestHeldAppendKeepsAdmissionControlResponsive(t *testing.T) {
	f := newFixture(t)
	before, err := f.gate.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	opCtx, cancelOp := context.WithCancel(context.Background())
	defer cancelOp()
	adm, err := f.gate.Admit(opCtx)
	if err != nil {
		t.Fatal(err)
	}
	release, unblock := heldBarrier(t)
	commitDone := startBlockedCommit(t, f, release)

	var snap session.Snapshot
	promptly(t, "Snapshot()", func() { snap, err = f.gate.Snapshot() })
	if err != nil || snap.Head() != before.Head() {
		t.Fatalf("Snapshot() during held append = %v, %v; want pre-commit head %v", snap.Head(), err, before.Head())
	}

	cancelOp()
	requireDone(t, "admission context", adm.Context().Done())
	if cause := context.Cause(adm.Context()); !errors.Is(cause, context.Canceled) {
		t.Fatalf("admission cause = %v; want operation cancellation", cause)
	}
	requireNotDone(t, "Commit()", commitDone)
	promptly(t, "Admission.Release()", adm.Release)
	requireNotDone(t, "Commit()", commitDone)

	unblock()
	got := recv(t, commitDone)
	if got.err != nil || !got.res.Accepted || got.res.Proposal.Sequence != before.Head().Sequence+1 {
		t.Fatalf("Commit() = %+v, %v", got.res, got.err)
	}
	if snap, err := f.gate.Snapshot(); err != nil || snap.Head() != got.res.Proposal {
		t.Fatalf("Snapshot() after commit = %v, %v; want %v", snap.Head(), err, got.res.Proposal)
	}
	if f.backend.appends.Load() != 1 || f.authored.Load() != 1 {
		t.Fatalf("appends %d, authored %d", f.backend.appends.Load(), f.authored.Load())
	}
}

func TestShutdownSignalsAdmissionsDuringHeldAppend(t *testing.T) {
	t.Run("drain expires while append is held", func(t *testing.T) {
		f := newFixture(t)
		adm, err := f.gate.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release, unblock := heldBarrier(t)
		entered := make(chan struct{}, 1)
		var appendCause error
		// Uncooperative storage ignores cancellation until released, so the
		// attempt outlives Shutdown's drain.
		f.backend.setHook(func(ctx context.Context, _ func() (history.Observation, error)) (history.Observation, error) {
			entered <- struct{}{}
			<-release
			appendCause = context.Cause(ctx)
			return history.Observation{}, ctx.Err()
		})
		commitDone := make(chan outcome, 1)
		go func() {
			res, err := f.gate.Commit(f.instructions("held"))
			commitDone <- outcome{res, err}
		}()
		recv(t, entered)

		drainCtx, cancelDrain := context.WithCancel(context.Background())
		defer cancelDrain()
		shut := make(chan error, 1)
		go func() { shut <- f.gate.Shutdown(drainCtx) }()
		requireDone(t, "admission context", adm.Context().Done())
		if cause := context.Cause(adm.Context()); !errors.Is(cause, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("admission cause = %v", cause)
		}
		if drainCtx.Err() != nil {
			t.Fatal("drain context ended before admission signaling")
		}
		requireNotDone(t, "Commit()", commitDone)
		requireNotDone(t, "Shutdown()", shut)

		cancelDrain()
		err = recv(t, shut)
		if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, drainCtx.Err()) {
			t.Fatalf("Shutdown() = %v; want ErrUnresolvedWork and %v", err, drainCtx.Err())
		}
		// Shutdown reported unresolved work without waiting for storage to stop.
		requireNotDone(t, "Commit()", commitDone)

		unblock()
		got := recv(t, commitDone)
		if !errors.Is(got.err, session.ErrAcceptanceUnknown) || got.res.Accepted {
			t.Fatalf("Commit() = %+v, %v", got.res, got.err)
		}
		if !errors.Is(appendCause, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("append context cause = %v; want ErrGroupShuttingDown", appendCause)
		}
		if err := f.gate.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) {
			t.Fatalf("Shutdown() with unreleased admission = %v", err)
		}
		adm.Release()
		if err := f.gate.Shutdown(canceledContext()); err != nil {
			t.Fatalf("Shutdown() after Release = %v", err)
		}
	})

	t.Run("drain completes after append and release", func(t *testing.T) {
		f := newFixture(t)
		adm, err := f.gate.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release, unblock := heldBarrier(t)
		commitDone := startBlockedCommit(t, f, release)

		drainCtx, cancelDrain := context.WithCancel(context.Background())
		defer cancelDrain()
		shut := make(chan error, 1)
		go func() { shut <- f.gate.Shutdown(drainCtx) }()
		requireDone(t, "admission context", adm.Context().Done())
		if cause := context.Cause(adm.Context()); !errors.Is(cause, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("admission cause = %v", cause)
		}
		requireNotDone(t, "Commit()", commitDone)

		unblock()
		if got := recv(t, commitDone); got.err != nil || !got.res.Accepted {
			t.Fatalf("Commit() = %+v, %v", got.res, got.err)
		}
		// The finished commit alone does not end the drain; the admission does.
		requireNotDone(t, "Shutdown()", shut)
		adm.Release()
		if err := recv(t, shut); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		if drainCtx.Err() != nil {
			t.Fatal("drain context ended before Shutdown completed")
		}
	})
}

func TestHeldAppendKeepsSingleFrozenProposal(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lostAck writes the proposal before the first attempt times out.
		lostAck bool
	}{
		{"failed before write", false},
		{"lost ack", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			before, err := f.gate.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			release, _ := heldBarrier(t)
			entered := make(chan struct{}, 1)
			f.backend.setHook(func(ctx context.Context, next func() (history.Observation, error)) (history.Observation, error) {
				if tc.lostAck {
					if _, err := next(); err != nil {
						return history.Observation{}, err
					}
				}
				entered <- struct{}{}
				select {
				case <-ctx.Done():
					return history.Observation{}, ctx.Err()
				case <-release: // test cleanup only
					return history.Observation{}, errStorage
				}
			})
			deadline := f.gateClock.Now().Add(commitTimeout)
			commitDone := make(chan outcome, 1)
			go func() {
				res, err := f.gate.Commit(f.instructions("frozen"))
				commitDone <- outcome{res, err}
			}()
			recv(t, entered)

			// In flight: every competitor refuses without waiting on storage.
			var commitErr, retryErr, admitErr, reloadErr error
			promptly(t, "competitors", func() {
				_, commitErr = f.gate.Commit(f.instructions("competitor"))
				_, retryErr = f.gate.Retry()
				_, admitErr = f.gate.Admit(ctx)
				reloadErr = f.gate.Reload(ctx)
			})
			if !errors.Is(commitErr, sessiongate.ErrBusy) || !errors.Is(retryErr, sessiongate.ErrBusy) || !errors.Is(admitErr, sessiongate.ErrBusy) {
				t.Fatalf("in-flight Commit %v, Retry %v, Admit %v; want ErrBusy", commitErr, retryErr, admitErr)
			}
			// A real Session never pairs an in-flight or uncertain batch with a
			// required reload, so Reload refuses on its first check.
			if !errors.Is(reloadErr, sessiongate.ErrNotReloadRequired) {
				t.Fatalf("in-flight Reload() = %v", reloadErr)
			}
			requireNotDone(t, "Commit()", commitDone)

			f.gateClock.WaitForDeadline(t, deadline)
			f.gateClock.Advance(commitTimeout)
			first := recv(t, commitDone)
			if !errors.Is(first.err, session.ErrAcceptanceUnknown) || !errors.Is(first.err, context.DeadlineExceeded) {
				t.Fatalf("Commit() err = %v; want unknown acceptance from deadline", first.err)
			}
			if first.res.Proposal == (history.CommitRef{}) || first.res.Accepted || first.res.ReloadRequired {
				t.Fatalf("Commit() = %+v", first.res)
			}

			// Paused: the uncertain batch blocks new work until Retry resolves it.
			promptly(t, "paused competitors", func() {
				_, commitErr = f.gate.Commit(f.instructions("competitor"))
				_, admitErr = f.gate.Admit(ctx)
				reloadErr = f.gate.Reload(ctx)
			})
			if !errors.Is(commitErr, sessiongate.ErrPendingCommit) || !errors.Is(admitErr, sessiongate.ErrPendingCommit) {
				t.Fatalf("paused Commit %v, Admit %v; want ErrPendingCommit", commitErr, admitErr)
			}
			if !errors.Is(reloadErr, sessiongate.ErrNotReloadRequired) {
				t.Fatalf("paused Reload() = %v", reloadErr)
			}
			if snap, err := f.gate.Snapshot(); err != nil || snap.Head() != before.Head() {
				t.Fatalf("paused Snapshot() = %v, %v; want %v", snap.Head(), err, before.Head())
			}

			f.backend.setHook(nil)
			res, err := f.gate.Retry()
			if err != nil || !res.Accepted || res.ReloadRequired || res.Proposal != first.res.Proposal || res.Head != first.res.Proposal {
				t.Fatalf("Retry() = %+v, %v; want accepted %v", res, err, first.res.Proposal)
			}
			if got, want := f.backend.proposals(), []history.CommitRef{first.res.Proposal, first.res.Proposal}; !slices.Equal(got, want) {
				t.Fatalf("appended proposals = %v; want %v", got, want)
			}
			if f.authored.Load() != 1 {
				t.Fatalf("authored = %d; want 1", f.authored.Load())
			}
			if snap, err := f.gate.Snapshot(); err != nil || snap.Head() != first.res.Proposal {
				t.Fatalf("Snapshot() after Retry = %v, %v; want %v", snap.Head(), err, first.res.Proposal)
			}
			if _, err := f.gate.Retry(); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
				t.Fatalf("Retry() after acceptance = %v", err)
			}
			adm, err := f.gate.Admit(ctx)
			if err != nil {
				t.Fatalf("Admit() after Retry = %v", err)
			}
			adm.Release()
			if next, err := f.gate.Commit(f.instructions("next")); err != nil || !next.Accepted || next.Proposal.Sequence != first.res.Proposal.Sequence+1 {
				t.Fatalf("Commit() after Retry = %+v, %v", next, err)
			}
		})
	}
}
