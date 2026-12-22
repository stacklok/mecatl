package sessiongate_test

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestNewValidates(t *testing.T) {
	f := newFixture(t)
	sess, err := f.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := session.New(f.history(t, f.backend), sessionid.NewSessionID(), f.sessionConfig())
	if err != nil {
		t.Fatal(err)
	}
	noClock := f.config()
	noClock.Clock = nil
	noTimeout := f.config()
	noTimeout.CommitTimeout = 0
	for _, tc := range []struct {
		name   string
		handle *resourcegroup.Handle
		sess   *session.Session
		cfg    sessiongate.Config
	}{
		{"nil handle", nil, sess, f.config()},
		{"zero handle", &resourcegroup.Handle{}, sess, f.config()},
		{"nil session", f.handle, nil, f.config()},
		{"nil clock", f.handle, sess, noClock},
		{"zero timeout", f.handle, sess, noTimeout},
		{"foreign session", f.handle, foreign, f.config()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if g, err := sessiongate.New(tc.handle, tc.sess, tc.cfg); g != nil || !errors.Is(err, sessiongate.ErrInvalid) {
				t.Fatalf("New() = %v, %v; want nil, ErrInvalid", g, err)
			}
		})
	}
	g, err := sessiongate.New(f.handle, sess, f.config())
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	snap, err := g.Snapshot()
	if err != nil || snap.SessionID() != f.sid || snap.Head().Sequence != 1 {
		t.Fatalf("Snapshot() = %v head %v, %v", snap.SessionID(), snap.Head(), err)
	}
}

func TestNilAndZeroGatesAreSafe(t *testing.T) {
	author := func(*session.SessionCommit) error { return nil }
	for name, g := range map[string]*sessiongate.Gate{"nil": nil, "zero": {}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := g.Snapshot(); !errors.Is(err, sessiongate.ErrInvalid) {
				t.Errorf("Snapshot() = %v", err)
			}
			if _, err := g.Commit(author); !errors.Is(err, sessiongate.ErrInvalid) {
				t.Errorf("Commit() = %v", err)
			}
			if _, err := g.Retry(); !errors.Is(err, sessiongate.ErrInvalid) {
				t.Errorf("Retry() = %v", err)
			}
			if a, err := g.Admit(ctx); a != nil || !errors.Is(err, sessiongate.ErrInvalid) {
				t.Errorf("Admit() = %v, %v", a, err)
			}
			if err := g.Reload(ctx); !errors.Is(err, sessiongate.ErrInvalid) {
				t.Errorf("Reload() = %v", err)
			}
			if err := g.Shutdown(ctx); err != nil {
				t.Errorf("Shutdown() = %v", err)
			}
		})
	}
}

func TestNilArgumentsAreInvalid(t *testing.T) {
	f := newFixture(t)
	var nilCtx context.Context
	if _, err := f.gate.Commit(nil); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Errorf("Commit(nil author) = %v", err)
	}
	if _, err := f.gate.Admit(nilCtx); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Errorf("Admit(nil) = %v", err)
	}
	if err := f.gate.Reload(nilCtx); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Errorf("Reload(nil) = %v", err)
	}
	if err := f.gate.Shutdown(nilCtx); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Errorf("Shutdown(nil) = %v", err)
	}
	if f.backend.appends.Load() != 0 || f.authored.Load() != 0 {
		t.Fatalf("invalid calls appended %d, authored %d", f.backend.appends.Load(), f.authored.Load())
	}
}

func TestCommitAcceptsAndRefreshesSnapshot(t *testing.T) {
	f := newFixture(t)
	res, err := f.gate.Commit(f.instructions("one"))
	if err != nil || !res.Accepted || res.ReloadRequired || res.Proposal != res.Head || res.Proposal.Sequence != 2 {
		t.Fatalf("Commit() = %+v, %v", res, err)
	}
	snap, err := f.gate.Snapshot()
	if err != nil || snap.Head() != res.Proposal {
		t.Fatalf("Snapshot() head = %v, %v; want %v", snap.Head(), err, res.Proposal)
	}
	if f.authored.Load() != 1 || f.backend.appends.Load() != 1 {
		t.Fatalf("authored %d, appends %d", f.authored.Load(), f.backend.appends.Load())
	}
}

// TestAuthoringReservesSlot runs every competing operation from inside author,
// proving they fail fast instead of blocking behind authoring.
func TestAuthoringReservesSlot(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	res, err := f.gate.Commit(func(b *session.SessionCommit) error {
		if _, err := f.gate.Commit(f.instructions("nested")); !errors.Is(err, sessiongate.ErrBusy) {
			t.Errorf("nested Commit() = %v", err)
		}
		if _, err := f.gate.Retry(); !errors.Is(err, sessiongate.ErrBusy) {
			t.Errorf("Retry() = %v", err)
		}
		if a, err := f.gate.Admit(ctx); !errors.Is(err, sessiongate.ErrBusy) {
			a.Release()
			t.Errorf("Admit() = %v", err)
		}
		// Reload requires a pending reload before it considers the slot.
		if err := f.gate.Reload(ctx); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
			t.Errorf("Reload() = %v", err)
		}
		if snap, err := f.gate.Snapshot(); err != nil || snap.Head().Sequence != 1 {
			t.Errorf("Snapshot() = %v, %v", snap.Head(), err)
		}
		return f.instructions("outer")(b)
	})
	if err != nil || !res.Accepted {
		t.Fatalf("Commit() = %+v, %v", res, err)
	}
	if f.backend.appends.Load() != 1 {
		t.Fatalf("appends = %d", f.backend.appends.Load())
	}
}

func TestAuthoringFailuresReleaseSlotWithoutIO(t *testing.T) {
	errAuthor := errors.New("author failed")
	for _, tc := range []struct {
		name   string
		author func(*session.SessionCommit) error
		want   error
	}{
		{"error", func(*session.SessionCommit) error { return errAuthor }, errAuthor},
		{"discard", func(b *session.SessionCommit) error { return b.Discard() }, session.ErrBatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			res, err := f.gate.Commit(tc.author)
			if !errors.Is(err, tc.want) || res != (session.CommitResult{}) {
				t.Fatalf("Commit() = %+v, %v; want %v", res, err, tc.want)
			}
			if res, err := f.gate.Commit(f.instructions("next")); err != nil || !res.Accepted {
				t.Fatalf("next Commit() = %+v, %v", res, err)
			}
			if f.backend.appends.Load() != 1 {
				t.Fatalf("appends = %d; want only the next commit", f.backend.appends.Load())
			}
		})
	}
}

func TestAuthorPanicPropagatesAndReleasesSlot(t *testing.T) {
	f := newFixture(t)
	type boom struct{}
	func() {
		defer func() {
			if r := recover(); r != (boom{}) {
				t.Fatalf("recover() = %v; want boom", r)
			}
		}()
		_, _ = f.gate.Commit(func(b *session.SessionCommit) error {
			if err := f.instructions("doomed")(b); err != nil {
				t.Error(err)
			}
			panic(boom{})
		})
		t.Fatal("Commit returned instead of panicking")
	}()
	if res, err := f.gate.Commit(f.instructions("next")); err != nil || !res.Accepted || res.Proposal.Sequence != 2 {
		t.Fatalf("Commit() after panic = %+v, %v", res, err)
	}
	if f.backend.appends.Load() != 1 {
		t.Fatalf("appends = %d", f.backend.appends.Load())
	}
}

func TestSubmitPanicFailsClosedAndReleasesSlot(t *testing.T) {
	f := newFixture(t)
	type boom struct{}
	f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
		panic(boom{})
	})
	func() {
		defer func() {
			if r := recover(); r != (boom{}) {
				t.Fatalf("recover() = %v; want boom", r)
			}
		}()
		_, _ = f.gate.Commit(f.instructions("panic-append"))
		t.Fatal("Commit returned instead of panicking")
	}()
	f.backend.setHook(nil)
	if _, err := f.gate.Commit(f.instructions("blocked")); !errors.Is(err, session.ErrReloadRequired) {
		t.Fatalf("Commit() after submit panic = %v; want ErrReloadRequired", err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, session.ErrReloadRequired) {
		t.Fatalf("Retry() after submit panic = %v; want ErrReloadRequired", err)
	}
	if err := f.gate.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() after submit panic = %v", err)
	}
	if res, err := f.gate.Commit(f.instructions("recovered")); err != nil || !res.Accepted || res.Proposal.Sequence != 2 {
		t.Fatalf("Commit() after Reload = %+v, %v", res, err)
	}
	if err := f.gate.Shutdown(canceledContext()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

// startBlockedCommit runs a Commit in a goroutine whose append blocks until
// release closes, waits until the append is entered, and returns its outcome
// channel.
func startBlockedCommit(t *testing.T, f *fixture, release chan struct{}) <-chan outcome {
	t.Helper()
	entered := make(chan struct{}, 1)
	f.backend.setHook(blockAppend(entered, release))
	done := make(chan outcome, 1)
	go func() {
		res, err := f.gate.Commit(f.instructions("blocked"))
		done <- outcome{res, err}
	}()
	recv(t, entered)
	return done
}

func TestInFlightCommitBlocksCompetitorsAndAllowsSnapshot(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	done := startBlockedCommit(t, f, release)
	if snap, err := f.gate.Snapshot(); err != nil || snap.Head().Sequence != 1 {
		t.Fatalf("Snapshot() during append = %v, %v", snap.Head(), err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Retry() = %v", err)
	}
	if _, err := f.gate.Commit(f.instructions("second")); !errors.Is(err, sessiongate.ErrBusy) {
		t.Fatalf("Commit() = %v", err)
	}
	close(release)
	got := recv(t, done)
	if got.err != nil || !got.res.Accepted || got.res.Proposal.Sequence != 2 {
		t.Fatalf("Commit() = %+v, %v", got.res, got.err)
	}
	if snap, _ := f.gate.Snapshot(); snap.Head() != got.res.Proposal {
		t.Fatalf("Snapshot() head = %v; want %v", snap.Head(), got.res.Proposal)
	}
	if f.backend.appends.Load() != 1 || f.authored.Load() != 1 {
		t.Fatalf("appends %d, authored %d", f.backend.appends.Load(), f.authored.Load())
	}
}

func TestCommitTimeoutUsesInjectedClock(t *testing.T) {
	f := newFixture(t)
	entered := make(chan struct{}, 1)
	f.backend.setHook(blockAppend(entered, make(chan struct{})))
	deadline := f.gateClock.Now().Add(commitTimeout)
	done := make(chan outcome, 1)
	go func() {
		res, err := f.gate.Commit(f.instructions("slow"))
		done <- outcome{res, err}
	}()
	recv(t, entered)
	f.gateClock.WaitForDeadline(t, deadline)
	f.gateClock.Advance(commitTimeout)
	got := recv(t, done)
	if !errors.Is(got.err, session.ErrAcceptanceUnknown) || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("Commit() err = %v; want unknown acceptance from deadline", got.err)
	}
	if got.res.Proposal == (history.CommitRef{}) || got.res.Accepted || got.res.ReloadRequired {
		t.Fatalf("Commit() = %+v", got.res)
	}
}

func TestPausedUncertainCommitAwaitsExplicitRetry(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.backend.setHook(failAppend)
	first, err := f.gate.Commit(f.instructions("uncertain"))
	if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, errStorage) || first.Proposal == (history.CommitRef{}) {
		t.Fatalf("Commit() = %+v, %v", first, err)
	}
	if _, err := f.gate.Commit(f.instructions("blocked")); !errors.Is(err, sessiongate.ErrPendingCommit) {
		t.Fatalf("Commit() while paused = %v", err)
	}
	if _, err := f.gate.Admit(ctx); !errors.Is(err, sessiongate.ErrPendingCommit) {
		t.Fatalf("Admit() while paused = %v", err)
	}
	if f.backend.appends.Load() != 1 {
		t.Fatalf("appends = %d", f.backend.appends.Load())
	}
	// An uncertain Retry keeps the exact same frozen batch pending.
	second, err := f.gate.Retry()
	if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, errStorage) || second.Proposal != first.Proposal {
		t.Fatalf("uncertain Retry() = %+v, %v; want %v", second, err, first.Proposal)
	}
	if _, err := f.gate.Commit(f.instructions("still blocked")); !errors.Is(err, sessiongate.ErrPendingCommit) {
		t.Fatalf("Commit() after uncertain Retry = %v", err)
	}
	if f.authored.Load() != 1 || f.backend.appends.Load() != 2 {
		t.Fatalf("authored %d, appends %d", f.authored.Load(), f.backend.appends.Load())
	}
	f.backend.setHook(nil)
	res, err := f.gate.Retry()
	if err != nil || !res.Accepted || res.Proposal != first.Proposal || res.Head != first.Proposal {
		t.Fatalf("Retry() = %+v, %v; want accepted %v", res, err, first.Proposal)
	}
	if f.authored.Load() != 1 || f.backend.appends.Load() != 3 {
		t.Fatalf("authored %d, appends %d", f.authored.Load(), f.backend.appends.Load())
	}
	if _, err := f.gate.Retry(); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("Retry() with nothing pending = %v", err)
	}
	if snap, _ := f.gate.Snapshot(); snap.Head() != first.Proposal {
		t.Fatalf("Snapshot() head = %v", snap.Head())
	}
}

func TestRetryAcceptedWithNewerHeadRequiresReload(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.backend.setHook(lostAckAppend)
	first, err := f.gate.Commit(f.instructions("lost ack"))
	if !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %+v, %v", first, err)
	}
	f.commitBehind(t)
	res, err := f.gate.Retry()
	if err != nil || !res.Accepted || !res.ReloadRequired || res.Proposal != first.Proposal || res.Head.Sequence != 3 {
		t.Fatalf("Retry() = %+v, %v", res, err)
	}
	if snap, _ := f.gate.Snapshot(); snap.Head() != res.Proposal {
		t.Fatalf("Snapshot() head = %v; want applied %v", snap.Head(), res.Proposal)
	}
	if _, err := f.gate.Commit(f.instructions("stale")); !errors.Is(err, session.ErrReloadRequired) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, session.ErrReloadRequired) {
		t.Fatalf("Retry() = %v", err)
	}
	if err := f.gate.Reload(ctx); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	if snap, _ := f.gate.Snapshot(); snap.Head() != res.Head {
		t.Fatalf("reloaded head = %v; want %v", snap.Head(), res.Head)
	}
	if res, err := f.gate.Commit(f.instructions("fresh")); err != nil || res.Proposal.Sequence != 4 {
		t.Fatalf("Commit() after Reload = %+v, %v", res, err)
	}
}

func TestReload(t *testing.T) {
	ctx := context.Background()
	t.Run("not required", func(t *testing.T) {
		f := newFixture(t)
		if err := f.gate.Reload(ctx); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
			t.Fatalf("Reload() = %v", err)
		}
	})
	t.Run("no callback", func(t *testing.T) {
		f := newFixture(t)
		sess, err := f.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		cfg := f.config()
		cfg.Reload = nil
		g, err := sessiongate.New(f.handle, sess, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.Reload(ctx); !errors.Is(err, sessiongate.ErrInvalid) {
			t.Fatalf("Reload() = %v", err)
		}
	})
	t.Run("bad results keep reload required", func(t *testing.T) {
		f := newFixture(t)
		f.requireReload(t)
		errLoad := errors.New("load failed")
		foreign, err := session.New(f.history(t, f.backend), sessionid.NewSessionID(), f.sessionConfig())
		if err != nil {
			t.Fatal(err)
		}
		regressed, err := session.New(f.history(t, mem.NewUnfenced()), f.sid, f.sessionConfig())
		if err != nil {
			t.Fatal(err)
		}
		diverged, err := session.New(f.history(t, mem.NewUnfenced()), f.sid, f.sessionConfig())
		if err != nil {
			t.Fatal(err)
		}
		db, err := diverged.BeginCommit()
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Create(); err != nil {
			t.Fatal(err)
		}
		if _, err := db.StartRun(); err != nil {
			t.Fatal(err)
		}
		if _, err := diverged.SubmitCommit(ctx, db); err != nil {
			t.Fatal(err)
		}
		divergedAhead, err := session.New(f.history(t, mem.NewUnfenced()), f.sid, f.sessionConfig())
		if err != nil {
			t.Fatal(err)
		}
		dab, err := divergedAhead.BeginCommit()
		if err != nil {
			t.Fatal(err)
		}
		if err := dab.Create(); err != nil {
			t.Fatal(err)
		}
		if _, err := dab.StartRun(); err != nil {
			t.Fatal(err)
		}
		if _, err := divergedAhead.SubmitCommit(ctx, dab); err != nil {
			t.Fatal(err)
		}
		dab2, err := divergedAhead.BeginCommit()
		if err != nil {
			t.Fatal(err)
		}
		if err := dab2.EndRun(session.RunEndedInterrupted); err != nil {
			t.Fatal(err)
		}
		if _, err := divergedAhead.SubmitCommit(ctx, dab2); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name   string
			reload func(context.Context) (*session.Session, error)
			want   error
		}{
			{"error", func(context.Context) (*session.Session, error) { return nil, errLoad }, errLoad},
			{"nil", func(context.Context) (*session.Session, error) { return nil, nil }, sessiongate.ErrInvalid},
			{"foreign", func(context.Context) (*session.Session, error) { return foreign, nil }, sessiongate.ErrInvalid},
			{"regressed", func(context.Context) (*session.Session, error) { return regressed, nil }, session.ErrIdentity},
			{"diverged", func(context.Context) (*session.Session, error) { return diverged, nil }, session.ErrIdentity},
			{"diverged-ahead", func(context.Context) (*session.Session, error) { return divergedAhead, nil }, session.ErrIdentity},
		} {
			f.reload = tc.reload
			if err := f.gate.Reload(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("%s: Reload() = %v; want %v", tc.name, err, tc.want)
			}
			if !f.gate.ReloadRequired() {
				t.Fatalf("%s: ReloadRequired() = false after failed Reload", tc.name)
			}
			if _, err := f.gate.Commit(f.instructions("x")); !errors.Is(err, session.ErrReloadRequired) {
				t.Fatalf("%s: Commit() = %v", tc.name, err)
			}
		}
		if err := f.gate.Reload(canceledContext()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Reload(canceled) = %v", err)
		}
		f.reload = nil
		if err := f.gate.Reload(ctx); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
	})
	t.Run("after conflict", func(t *testing.T) {
		var nilGate *sessiongate.Gate
		var zeroGate sessiongate.Gate
		if nilGate.ReloadRequired() || zeroGate.ReloadRequired() {
			t.Fatal("nil or zero Gate reported ReloadRequired() == true")
		}
		f := newFixture(t)
		if f.gate.ReloadRequired() {
			t.Fatal("fresh Gate reported ReloadRequired() == true")
		}
		f.requireReload(t)
		if !f.gate.ReloadRequired() {
			t.Fatal("Gate after conflict reported ReloadRequired() == false")
		}
		if _, err := f.gate.Admit(ctx); !errors.Is(err, session.ErrReloadRequired) {
			t.Fatalf("Admit() = %v", err)
		}
		if snap, _ := f.gate.Snapshot(); snap.Head().Sequence != 1 {
			t.Fatalf("stale Snapshot() head = %v", snap.Head())
		}
		f.reload = func(ctx context.Context) (*session.Session, error) {
			if !f.gate.ReloadRequired() {
				t.Error("ReloadRequired() = false during Reload")
			}
			if err := f.gate.Reload(ctx); !errors.Is(err, sessiongate.ErrBusy) {
				t.Errorf("nested Reload() = %v", err)
			}
			if _, err := f.gate.Admit(ctx); !errors.Is(err, session.ErrReloadRequired) {
				t.Errorf("Admit() during Reload = %v", err)
			}
			if _, err := f.gate.Snapshot(); err != nil {
				t.Errorf("Snapshot() during Reload = %v", err)
			}
			return f.load(ctx)
		}
		if err := f.gate.Reload(ctx); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
		if f.gate.ReloadRequired() {
			t.Fatal("Gate after Reload reported ReloadRequired() == true")
		}
		if snap, _ := f.gate.Snapshot(); snap.Head().Sequence != 2 {
			t.Fatalf("reloaded Snapshot() head = %v", snap.Head())
		}
		if err := f.gate.Reload(ctx); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
			t.Fatalf("second Reload() = %v", err)
		}
		if res, err := f.gate.Commit(f.instructions("after")); err != nil || res.Proposal.Sequence != 3 {
			t.Fatalf("Commit() = %+v, %v", res, err)
		}
	})
	t.Run("busy with admission", func(t *testing.T) {
		f := newFixture(t)
		adm, err := f.gate.Admit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		f.requireReload(t) // admissions do not block Commit
		if err := f.gate.Reload(ctx); !errors.Is(err, sessiongate.ErrBusy) {
			t.Fatalf("Reload() with admission = %v", err)
		}
		adm.Release()
		if err := f.gate.Reload(ctx); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
	})
	t.Run("shutdown discards result", func(t *testing.T) {
		f := newFixture(t)
		f.requireReload(t)
		f.reload = func(ctx context.Context) (*session.Session, error) {
			if err := f.gate.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) {
				t.Errorf("expired Shutdown() during Reload = %v", err)
			}
			if cause := context.Cause(ctx); !errors.Is(cause, resourcegroup.ErrGroupShuttingDown) {
				t.Errorf("reload context cause = %v", cause)
			}
			return f.load(context.Background())
		}
		if err := f.gate.Reload(ctx); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("Reload() = %v", err)
		}
		if err := f.gate.Shutdown(canceledContext()); err != nil {
			t.Fatalf("Shutdown() after Reload = %v", err)
		}
	})
	t.Run("panic releases slot", func(t *testing.T) {
		f := newFixture(t)
		f.requireReload(t)
		f.reload = func(context.Context) (*session.Session, error) { panic("reload boom") }
		func() {
			defer func() {
				if r := recover(); r != "reload boom" {
					t.Fatalf("recover() = %v", r)
				}
			}()
			_ = f.gate.Reload(ctx)
		}()
		f.reload = nil
		if err := f.gate.Reload(ctx); err != nil {
			t.Fatalf("Reload() after panic = %v", err)
		}
	})
}

func TestShutdownDrainsAdmissionAndCommit(t *testing.T) {
	f := newFixture(t)
	adm, err := f.gate.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	commitDone := startBlockedCommit(t, f, release)
	done := make(chan error, 1)
	go func() { done <- f.gate.Shutdown(context.Background()) }()
	<-adm.Context().Done()
	if cause := context.Cause(adm.Context()); !errors.Is(cause, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("admission cause = %v", cause)
	}
	if !f.gate.ShuttingDown() {
		t.Fatal("ShuttingDown() = false while Shutdown is draining")
	}
	if _, err := f.gate.Snapshot(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Snapshot() = %v", err)
	}
	adm.Release()
	select {
	case err := <-done:
		t.Fatalf("Shutdown() returned %v before the commit finished", err)
	default:
	}
	close(release)
	if got := recv(t, commitDone); got.err != nil || !got.res.Accepted {
		t.Fatalf("Commit() = %+v, %v", got.res, got.err)
	}
	if err := recv(t, done); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if err := f.gate.Shutdown(canceledContext()); err != nil {
		t.Fatalf("repeated Shutdown() = %v", err)
	}
}

func TestShutdownClosesGate(t *testing.T) {
	var nilGate *sessiongate.Gate
	var zeroGate sessiongate.Gate
	if nilGate.ShuttingDown() || zeroGate.ShuttingDown() {
		t.Fatal("nil or zero Gate reported ShuttingDown() == true")
	}
	f := newFixture(t)
	if f.gate.ShuttingDown() {
		t.Fatal("live Gate reported ShuttingDown() == true")
	}
	if err := f.gate.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.gate.ShuttingDown() {
		t.Fatal("shut-down Gate reported ShuttingDown() == false")
	}
	ctx := context.Background()
	if _, err := f.gate.Commit(f.instructions("x")); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Errorf("Commit() = %v", err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Errorf("Retry() = %v", err)
	}
	if _, err := f.gate.Admit(ctx); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Errorf("Admit() = %v", err)
	}
	if err := f.gate.Reload(ctx); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Errorf("Reload() = %v", err)
	}
	if f.authored.Load() != 0 || f.backend.appends.Load() != 0 {
		t.Fatalf("authored %d, appends %d", f.authored.Load(), f.backend.appends.Load())
	}
}

func TestShutdownWhilePausedIsClean(t *testing.T) {
	f := newFixture(t)
	f.backend.setHook(failAppend)
	if _, err := f.gate.Commit(f.instructions("uncertain")); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatal(err)
	}
	if err := f.gate.Shutdown(canceledContext()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Retry() = %v", err)
	}
}

func TestShutdownTimeoutWithHungAppend(t *testing.T) {
	f := newFixture(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	var appendCause error
	f.backend.setHook(func(ctx context.Context, _ func() (history.Observation, error)) (history.Observation, error) {
		entered <- struct{}{}
		<-release
		appendCause = context.Cause(ctx)
		return history.Observation{}, errStorage
	})
	done := make(chan outcome, 1)
	go func() {
		res, err := f.gate.Commit(f.instructions("hung"))
		done <- outcome{res, err}
	}()
	recv(t, entered)
	drainCtx, cancel := context.WithCancel(context.Background())
	shut := make(chan error, 1)
	go func() { shut <- f.gate.Shutdown(drainCtx) }()
	cancel()
	err := recv(t, shut)
	if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown() = %v", err)
	}
	select {
	case got := <-done:
		t.Fatalf("hung Commit returned %+v, %v", got.res, got.err)
	default:
	}
	release <- struct{}{} // unblock without closing; the deferred close is then harmless
	got := recv(t, done)
	if !errors.Is(got.err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %+v, %v", got.res, got.err)
	}
	if !errors.Is(appendCause, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("append context cause = %v; want ErrGroupShuttingDown", appendCause)
	}
	if err := f.gate.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() after attempt finished = %v", err)
	}
}

func TestShutdownTimeoutWithUncooperativeAdmission(t *testing.T) {
	f := newFixture(t)
	adm, err := f.gate.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = f.gate.Shutdown(canceledContext())
	if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown() = %v", err)
	}
	if cause := context.Cause(adm.Context()); !errors.Is(cause, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("admission cause = %v", cause)
	}
	adm.Release()
	if err := f.gate.Shutdown(canceledContext()); err != nil {
		t.Fatalf("Shutdown() after Release = %v", err)
	}
}

func TestShutdownDuringAuthoringPreventsCommit(t *testing.T) {
	f := newFixture(t)
	shut := make(chan error, 1)
	res, err := f.gate.Commit(func(b *session.SessionCommit) error {
		if err := f.gate.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) {
			t.Errorf("expired Shutdown() during authoring = %v", err)
		}
		go func() { shut <- f.gate.Shutdown(context.Background()) }()
		return f.instructions("too late")(b)
	})
	if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res != (session.CommitResult{}) {
		t.Fatalf("Commit() = %+v, %v", res, err)
	}
	if err := recv(t, shut); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if f.backend.appends.Load() != 0 {
		t.Fatalf("appends = %d; no submit may start after Shutdown", f.backend.appends.Load())
	}
}

// requireNote checks that note chains from prevHead to the applied res.
func requireNote(t *testing.T, note commitNote, prevHead history.CommitRef, res session.CommitResult) {
	t.Helper()
	if note.res != res || note.prev.Head() != prevHead || note.next.Head() != res.Proposal {
		t.Fatalf("OnCommit(prev %v, next %v, %+v); want prev %v, next %v, %+v", note.prev.Head(), note.next.Head(), note.res, prevHead, res.Proposal, res)
	}
}

func TestOnCommitChainsAcceptedCommitsAndRetry(t *testing.T) {
	f := newFixture(t)
	notes := f.recordCommits()
	initial, err := f.gate.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	first, err := f.gate.Commit(f.instructions("one"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.gate.Commit(f.instructions("two"))
	if err != nil {
		t.Fatal(err)
	}
	f.backend.setHook(failAppend)
	if _, err := f.gate.Commit(f.instructions("uncertain")); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("uncertain Retry() = %v", err)
	}
	if len(*notes) != 2 {
		t.Fatalf("OnCommit calls before accepted Retry = %d; want 2", len(*notes))
	}
	f.backend.setHook(nil)
	third, err := f.gate.Retry()
	if err != nil || !third.Accepted {
		t.Fatalf("Retry() = %+v, %v", third, err)
	}
	if len(*notes) != 3 {
		t.Fatalf("OnCommit calls = %d; want 3", len(*notes))
	}
	requireNote(t, (*notes)[0], initial.Head(), first)
	requireNote(t, (*notes)[1], first.Proposal, second)
	requireNote(t, (*notes)[2], second.Proposal, third)
	if snap, _ := f.gate.Snapshot(); snap.Head() != (*notes)[2].next.Head() {
		t.Fatalf("Snapshot() head = %v; want last notified %v", snap.Head(), (*notes)[2].next.Head())
	}
}

func TestOnCommitFiresOnAcceptedWithNewerHead(t *testing.T) {
	f := newFixture(t)
	notes := f.recordCommits()
	initial, err := f.gate.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	f.backend.setHook(lostAckAppend)
	if _, err := f.gate.Commit(f.instructions("lost ack")); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %v", err)
	}
	f.commitBehind(t)
	res, err := f.gate.Retry()
	if err != nil || !res.Accepted || !res.ReloadRequired || res.Head == res.Proposal {
		t.Fatalf("Retry() = %+v, %v", res, err)
	}
	if len(*notes) != 1 {
		t.Fatalf("OnCommit calls = %d; want 1", len(*notes))
	}
	requireNote(t, (*notes)[0], initial.Head(), res)
}

func TestOnCommitSkipsUnappliedOutcomes(t *testing.T) {
	errAuthor := errors.New("author failed")
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, f *fixture)
	}{
		{"author error", func(t *testing.T, f *fixture) {
			if _, err := f.gate.Commit(func(*session.SessionCommit) error { return errAuthor }); !errors.Is(err, errAuthor) {
				t.Fatalf("Commit() = %v", err)
			}
		}},
		{"discarded batch", func(t *testing.T, f *fixture) {
			if _, err := f.gate.Commit(func(b *session.SessionCommit) error { return b.Discard() }); !errors.Is(err, session.ErrBatch) {
				t.Fatalf("Commit() = %v", err)
			}
		}},
		{"acceptance unknown", func(t *testing.T, f *fixture) {
			f.backend.setHook(failAppend)
			if _, err := f.gate.Commit(f.instructions("uncertain")); !errors.Is(err, session.ErrAcceptanceUnknown) {
				t.Fatalf("Commit() = %v", err)
			}
		}},
		{"conflict", func(t *testing.T, f *fixture) { f.requireReload(t) }},
		{"accepted apply failure", func(t *testing.T, f *fixture) {
			applied := session.CommitResult{Proposal: history.CommitRef{Sequence: 2}, Accepted: true, Head: history.CommitRef{Sequence: 2}, ReloadRequired: true}
			sessiongate.SetSubmitCommit(f.gate, func(*session.Session, context.Context, *session.SessionCommit) (session.CommitResult, error) {
				return applied, session.ErrAcceptedApply
			})
			res, err := f.gate.Commit(f.instructions("unapplied"))
			if !errors.Is(err, session.ErrAcceptedApply) || res != applied {
				t.Fatalf("Commit() = %+v, %v", res, err)
			}
			if snap, _ := f.gate.Snapshot(); snap.Head().Sequence != 1 {
				t.Fatalf("Snapshot() head = %v; want unchanged", snap.Head())
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			notes := f.recordCommits()
			tc.run(t, f)
			if len(*notes) != 0 {
				t.Fatalf("OnCommit calls = %d; want 0", len(*notes))
			}
		})
	}
}

// TestOnCommitHoldsSlotWithoutControlLock runs competing operations from
// inside OnCommit, proving Snapshot proceeds while the slot stays reserved.
func TestOnCommitHoldsSlotWithoutControlLock(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	shut := make(chan error, 1)
	calls := 0
	f.onCommit = func(_, next session.Snapshot, res session.CommitResult) {
		calls++
		if snap, err := f.gate.Snapshot(); err != nil || snap.Head() != next.Head() {
			t.Errorf("Snapshot() in OnCommit = %v, %v; want %v", snap.Head(), err, next.Head())
		}
		if !res.ReloadRequired {
			// Commit and Retry check reload before the slot.
			if _, err := f.gate.Commit(f.instructions("nested")); !errors.Is(err, sessiongate.ErrBusy) {
				t.Errorf("Commit() in OnCommit = %v", err)
			}
			if _, err := f.gate.Retry(); !errors.Is(err, sessiongate.ErrBusy) {
				t.Errorf("Retry() in OnCommit = %v", err)
			}
			return
		}
		// Reload checks the slot only once reload is required.
		if err := f.gate.Reload(ctx); !errors.Is(err, sessiongate.ErrBusy) {
			t.Errorf("Reload() in OnCommit = %v", err)
		}
		if err := f.gate.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) {
			t.Errorf("expired Shutdown() in OnCommit = %v", err)
		}
		go func() { shut <- f.gate.Shutdown(ctx) }()
		// Shutdown closes the gate at once, then waits for the held slot.
		for deadline := time.Now().Add(testTimeout); ; runtime.Gosched() {
			if _, err := f.gate.Snapshot(); errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
				break
			}
			if time.Now().After(deadline) {
				t.Error("Shutdown() did not close the gate")
				return
			}
		}
		select {
		case err := <-shut:
			t.Errorf("Shutdown() = %v before OnCommit returned", err)
		default:
		}
	}
	if res, err := f.gate.Commit(f.instructions("clean")); err != nil || !res.Accepted || calls != 1 {
		t.Fatalf("Commit() = %+v, %v; OnCommit calls %d", res, err, calls)
	}
	f.backend.setHook(lostAckAppend)
	if _, err := f.gate.Commit(f.instructions("lost ack")); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %v", err)
	}
	f.commitBehind(t) // the Retry then leaves the gate reload-required
	res, err := f.gate.Retry()
	if err != nil || !res.Accepted || !res.ReloadRequired || calls != 2 {
		t.Fatalf("Retry() = %+v, %v; OnCommit calls %d", res, err, calls)
	}
	if err := recv(t, shut); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
	if f.authored.Load() != 3 {
		t.Fatalf("authored = %d; nested Commit must not author", f.authored.Load())
	}
}

func TestOnCommitPanicReleasesSlot(t *testing.T) {
	f := newFixture(t)
	type boom struct{}
	f.onCommit = func(session.Snapshot, session.Snapshot, session.CommitResult) { panic(boom{}) }
	func() {
		defer func() {
			if r := recover(); r != (boom{}) {
				t.Fatalf("recover() = %v; want boom", r)
			}
		}()
		_, _ = f.gate.Commit(f.instructions("notified"))
		t.Fatal("Commit returned instead of panicking")
	}()
	if snap, _ := f.gate.Snapshot(); snap.Head().Sequence != 2 {
		t.Fatalf("Snapshot() head = %v; want the applied commit", snap.Head())
	}
	f.onCommit = nil
	if res, err := f.gate.Commit(f.instructions("next")); err != nil || !res.Accepted || res.ReloadRequired || res.Proposal.Sequence != 3 {
		t.Fatalf("Commit() after OnCommit panic = %+v, %v", res, err)
	}
	if err := f.gate.Shutdown(canceledContext()); err != nil {
		t.Fatalf("Shutdown() = %v", err)
	}
}

func TestLeaseLossClosesGate(t *testing.T) {
	f := newFixture(t, withShutdownHold)
	adm, err := f.gate.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f.loseLease(t)
	<-adm.Context().Done()
	ctx := context.Background()
	if _, err := f.gate.Snapshot(); !errors.Is(err, context.Canceled) {
		t.Errorf("Snapshot() = %v", err)
	}
	if _, err := f.gate.Commit(f.instructions("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("Commit() = %v", err)
	}
	if _, err := f.gate.Retry(); !errors.Is(err, context.Canceled) {
		t.Errorf("Retry() = %v", err)
	}
	if _, err := f.gate.Admit(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Admit() = %v", err)
	}
	adm.Release()
	if f.authored.Load() != 0 {
		t.Fatalf("authored %d", f.authored.Load())
	}
}
