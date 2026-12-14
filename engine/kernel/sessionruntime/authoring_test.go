package sessionruntime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// authoringErrors exercises every Authoring method.
func authoringErrors(a *sessionruntime.Authoring) []error {
	_, usageErr := a.AddUsage(nil, nil, session.UsagePurposeMain, *usageReport())
	return []error{
		a.ReplaceModelBinding(binding()),
		a.ReplaceRootInstructions(rootInstructions("x")),
		a.ReplaceUserInstructions(session.UserInstructions{}),
		a.ReplaceToolCatalog(session.ToolCatalog{}),
		usageErr,
		a.ReplaceUsage(session.UsageID{}, *usageReport()),
	}
}

func TestCommitAuthorsOutOfBandRecords(t *testing.T) {
	p := newPrepared(t, nil, nil)
	var usage session.UsageID
	res, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceUserInstructions(session.UserInstructions{}); err != nil {
			return err
		}
		if err := a.ReplaceToolCatalog(session.ToolCatalog{}); err != nil {
			return err
		}
		var err error
		usage, err = a.AddUsage(nil, nil, "session", *usageReport())
		return err
	})
	if err != nil || !res.Accepted || res.ReloadRequired {
		t.Fatalf("Commit() = %+v, %v", res, err)
	}
	replaced := usageReport()
	*replaced.Buckets[0].Counters.Output = 7
	if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error { return a.ReplaceUsage(usage, *replaced) }); err != nil {
		t.Fatalf("ReplaceUsage Commit() = %v", err)
	}
	s := p.loaded(t, p.sid)
	if s.Head() != p.snapshot(t).Head() || !lastUsage(t, s).Report().MutableClone().Equal(*replaced) {
		t.Fatal("accepted out-of-band records differ")
	}
	// The detached outcome was observed by Commit itself.
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() = %v", err)
	}
}

func TestAuthoringInvalidOutsideCallback(t *testing.T) {
	p := newPrepared(t, nil, nil)
	var leaked *sessionruntime.Authoring
	if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		leaked = a
		return a.ReplaceRootInstructions(rootInstructions("inside"))
	}); err != nil {
		t.Fatal(err)
	}
	head := p.snapshot(t).Head()
	for _, a := range []*sessionruntime.Authoring{leaked, nil, {}} {
		for i, err := range authoringErrors(a) {
			if !errors.Is(err, session.ErrBatch) {
				t.Fatalf("method %d = %v, want session.ErrBatch", i, err)
			}
		}
	}
	// A leaked handle cannot reach a later batch either.
	if _, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error {
		return leaked.ReplaceModelBinding(binding())
	}); !errors.Is(err, session.ErrBatch) {
		t.Fatalf("leaked use in later Commit() = %v", err)
	}
	if p.snapshot(t).Head() != head {
		t.Fatal("leaked Authoring changed history")
	}
}

func TestCommitCallbackFailureAndPanic(t *testing.T) {
	p := newPrepared(t, nil, nil)
	appends := p.store.appends.Load()
	errAuthor := errors.New("author failed")
	if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		_ = a.ReplaceRootInstructions(rootInstructions("discarded"))
		return errAuthor
	}); !errors.Is(err, errAuthor) {
		t.Fatalf("Commit() = %v", err)
	}
	var leaked *sessionruntime.Authoring
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic swallowed")
			}
		}()
		_, _ = p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
			leaked = a
			panic("author bug")
		})
	}()
	if p.store.appends.Load() != appends {
		t.Fatal("failed authoring appended")
	}
	if err := leaked.ReplaceModelBinding(binding()); !errors.Is(err, session.ErrBatch) {
		t.Fatalf("Authoring after panic = %v", err)
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() after panic = %v", err)
	}
	mustIdle(t, p.rt)
}

func TestCommitDetachedWait(t *testing.T) {
	for _, observeLate := range []bool{false, true} {
		name := "observed while running"
		if observeLate {
			name = "observed after completion"
		}
		t.Run(name, func(t *testing.T) {
			inv := returning(modelexec.Outcome{Response: textResponse("unused")})
			p := newPrepared(t, inv, nil)
			before := p.snapshot(t)
			appends := p.store.appends.Load()
			b := newBarrier(t)
			p.store.setHook(b.hook())
			waitCtx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, err := p.rt.Commit(waitCtx, func(a *sessionruntime.Authoring) error {
					return a.ReplaceRootInstructions(rootInstructions("detached"))
				})
				done <- err
			}()
			b.await(t)
			cancel()
			if err := receive(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("Commit() = %v", err)
			}
			// The attempt keeps running without blocking readers or admitting
			// overlapping work.
			if s := p.snapshot(t); s.Head() != before.Head() {
				t.Fatal("snapshot advanced before acceptance")
			}
			if _, err := p.rt.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
				t.Fatalf("RetryCommit() = %v", err)
			}
			if _, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error { return nil }); !errors.Is(err, sessiongate.ErrBusy) {
				t.Fatalf("Commit() = %v", err)
			}
			if _, err := p.rt.Run(context.Background(), userRun("hello")); !errors.Is(err, sessiongate.ErrBusy) {
				t.Fatalf("Run() = %v", err)
			}
			if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
				t.Fatalf("Reload() = %v", err)
			}
			if _, err := p.rt.WaitRun(context.Background()); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
				t.Fatalf("WaitRun() = %v", err)
			}
			if _, err := p.rt.WaitCommit(canceledContext()); !errors.Is(err, context.Canceled) {
				t.Fatalf("WaitCommit(canceled) = %v", err)
			}
			var res session.CommitResult
			var err error
			if observeLate {
				b.open()
				if err := spin(func() bool {
					_, err := p.rt.RetryCommit(context.Background())
					return errors.Is(err, sessiongate.ErrNoPendingCommit)
				}); err != nil {
					t.Fatal(err)
				}
				res, err = p.rt.WaitCommit(context.Background())
			} else {
				waited := make(chan error, 1)
				go func() {
					var err error
					res, err = p.rt.WaitCommit(context.Background())
					waited <- err
				}()
				b.open()
				err = receive(t, waited)
			}
			if err != nil || !res.Accepted || res.Proposal == (history.CommitRef{}) || p.snapshot(t).Head() != res.Proposal {
				t.Fatalf("WaitCommit() = %+v, %v", res, err)
			}
			if p.store.appends.Load() != appends+1 || inv.calls.Load() != 0 {
				t.Fatal("detached commit duplicated its append")
			}
			if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
				t.Fatalf("second WaitCommit() = %v", err)
			}
		})
	}
}

func TestRetryCommitDetachedWait(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("unused")}), nil)
	appends := p.store.appends.Load()
	p.store.setHook(failAppend)
	first, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		return a.ReplaceRootInstructions(rootInstructions("detached-retry"))
	})
	if !errors.Is(err, session.ErrAcceptanceUnknown) || first.Proposal == (history.CommitRef{}) {
		t.Fatalf("Commit() = %+v, %v", first, err)
	}
	b := newBarrier(t)
	p.store.setHook(b.hook())
	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.rt.RetryCommit(waitCtx)
		done <- err
	}()
	b.await(t)
	cancel()
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryCommit() = %v; want Canceled", err)
	}
	if _, err := p.rt.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("competing RetryCommit() = %v", err)
	}
	waited := make(chan session.CommitResult, 1)
	waitErr := make(chan error, 1)
	go func() {
		res, err := p.rt.WaitCommit(context.Background())
		waited <- res
		waitErr <- err
	}()
	b.open()
	res, err := receive(t, waited), receive(t, waitErr)
	if err != nil || !res.Accepted || res.Proposal != first.Proposal || p.snapshot(t).Head() != first.Proposal {
		t.Fatalf("WaitCommit() = %+v, %v; want %v", res, err, first.Proposal)
	}
	if p.store.appends.Load() != appends+2 {
		t.Fatalf("appends = %d; want %d", p.store.appends.Load(), appends+2)
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("second WaitCommit() = %v", err)
	}
}

func TestCommitUnknownPausesForRetryCommit(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("unused")}), nil)
	p.store.setHook(failAppend)
	paused, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		return a.ReplaceRootInstructions(rootInstructions("uncertain"))
	})
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Proposal == (history.CommitRef{}) || paused.Accepted {
		t.Fatalf("Commit() = %+v, %v", paused, err)
	}
	appends := p.store.appends.Load()
	for range 2 { // Waiting never retries.
		if res, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) || res != paused {
			t.Fatalf("WaitCommit() = %+v, %v", res, err)
		}
	}
	if _, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error { return nil }); !errors.Is(err, sessiongate.ErrPendingCommit) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := p.rt.Run(context.Background(), userRun("hello")); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Run() = %v", err)
	}
	if _, err := p.rt.RetryRun(context.Background()); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
		t.Fatalf("RetryRun() = %v", err)
	}
	if err := p.rt.Cancel(context.Background()); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
		t.Fatalf("Cancel() = %v", err)
	}
	if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Reload() = %v", err)
	}
	if p.store.appends.Load() != appends {
		t.Fatal("refused operations appended")
	}
	p.store.setHook(nil)
	res, err := p.rt.RetryCommit(context.Background())
	if err != nil || !res.Accepted || res.Proposal != paused.Proposal {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	mustIdle(t, p.rt)
}

func TestRunExcludesOutOfBandCommit(t *testing.T) {
	b := newBarrier(t)
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		close(b.entered)
		<-b.release
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	p := newPrepared(t, inv, nil)
	done := runAsync(context.Background(), p.rt, userRun("hello"))
	b.await(t)
	if _, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error { return nil }); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() = %v", err)
	}
	if _, err := p.rt.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Reload() = %v", err)
	}
	if _, err := p.rt.Run(context.Background(), userRun("second")); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("overlapping Run() = %v", err)
	}
	b.open()
	out := receive(t, done)
	requireCompleted(t, p, inv, out.res, out.err)
}
