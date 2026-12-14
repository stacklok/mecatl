package sessionruntime_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// requireForeignRun checks that rt does not drive the active run it loaded.
func requireForeignRun(t *testing.T, rt *sessionruntime.SessionRuntime, run session.RunID) {
	t.Helper()
	s, err := rt.Snapshot()
	if err != nil || s.ActiveRun() != run || run == (session.RunID{}) {
		t.Fatalf("active run = %v, %v; want %v", s.ActiveRun(), err, run)
	}
	ctx := context.Background()
	if _, err := rt.Run(ctx, userRun("blocked")); !errors.Is(err, session.ErrTransition) {
		t.Fatalf("Run() = %v, want session.ErrTransition", err)
	}
	if err := rt.Cancel(ctx); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
		t.Fatalf("Cancel() = %v", err)
	}
	if _, err := rt.WaitRun(ctx); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
		t.Fatalf("WaitRun() = %v", err)
	}
	if _, err := rt.RetryRun(ctx); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
		t.Fatalf("RetryRun() = %v", err)
	}
}

// successor releases p's group gracefully and loads sid on a new Manager.
func (p *prepared) successor(t *testing.T) *sessionruntime.SessionRuntime {
	t.Helper()
	ctx := context.Background()
	if err := p.g.Shutdown(ctx); err != nil {
		t.Fatalf("Group Shutdown() = %v", err)
	}
	return p.loadOn(t, p.h.manager(t))
}

// loadOn loads p's session on a group from m.
func (p *prepared) loadOn(t *testing.T, m *resourcegroup.Manager) *sessionruntime.SessionRuntime {
	t.Helper()
	ctx := context.Background()
	g, err := m.Load(ctx, p.g.GroupID())
	if err != nil {
		t.Fatalf("successor group Load() = %v", err)
	}
	rt, err := sessionruntime.Load(ctx, g, p.sid, p.config())
	if err != nil {
		t.Fatalf("successor sessionruntime.Load() = %v", err)
	}
	return rt
}

func TestReloadIsMemberLocal(t *testing.T) {
	invA := returning(modelexec.Outcome{Response: textResponse("a")})
	p := newPrepared(t, invA, nil)
	bB := newBarrier(t)
	p.inv = &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		close(bB.entered)
		<-bB.release
		return modelexec.Outcome{Response: textResponse("b")}, nil
	}}
	rtB, _ := p.create(t, p.g)
	doneB := runAsync(context.Background(), rtB, userRun("b"))
	bB.await(t)

	p.commitBehind(t, p.sid)
	res, err := p.rt.Run(context.Background(), userRun("a"))
	if !errors.Is(err, session.ErrConflict) || !res.ReloadRequired || res.Invoked || invA.calls.Load() != 0 {
		t.Fatalf("stale Run() = %+v, %v", res, err)
	}
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
		t.Fatalf("second Reload() = %v", err)
	}
	if s := p.snapshot(t); s.Head() != p.loaded(t, p.sid).Head() {
		t.Fatal("Reload did not reconstruct accepted state")
	}
	res, err = p.rt.Run(context.Background(), userRun("a"))
	requireCompleted(t, p, invA, res, err)

	bB.open()
	outB := receive(t, doneB)
	if outB.err != nil || outB.res.EndReason != session.RunEndedCompleted {
		t.Fatalf("sibling Run() = %+v, %v", outB.res, outB.err)
	}
	if p.g.Err() != nil {
		t.Fatalf("group ended: %v", p.g.Err())
	}
}

func TestReloadRevealsForeignActiveRun(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	p := newPrepared(t, inv, nil)
	p.store.setHook(lostAckAppend)
	if _, err := p.rt.Run(context.Background(), userRun("hello")); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Run() = %v", err)
	}
	p.store.setHook(nil)
	p.commitBehind(t, p.sid)
	res, err := p.rt.RetryRun(context.Background())
	if !errors.Is(err, session.ErrReloadRequired) || !res.RequestCommit.Accepted || !res.ReloadRequired {
		t.Fatalf("RetryRun() = %+v, %v", res, err)
	}
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	// Accepted history now holds a run this runtime stopped driving; its
	// recovery is deferred (#2665).
	requireForeignRun(t, p.rt, res.RunID)
	if inv.calls.Load() != 0 {
		t.Fatal("reload invoked the model")
	}
}

func TestReloadPreservesUnobservedOutcomesUntilSuccess(t *testing.T) {
	t.Run("refused reload preserves unobserved run", func(t *testing.T) {
		b := newBarrier(t)
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			close(b.entered)
			<-b.release
			return modelexec.Outcome{Response: textResponse("late")}, nil
		}}
		p := newPrepared(t, inv, nil)
		waitCtx, cancel := context.WithCancel(context.Background())
		done := runAsync(waitCtx, p.rt, userRun("hello"))
		b.await(t)
		cancel()
		if out := receive(t, done); !errors.Is(out.err, context.Canceled) {
			t.Fatalf("Run() = %+v, %v", out.res, out.err)
		}
		b.open()
		if err := spin(func() bool {
			_, err := p.rt.RetryRun(context.Background())
			return errors.Is(err, sessionruntime.ErrNoActiveRun)
		}); err != nil {
			t.Fatal(err)
		}
		if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
			t.Fatalf("Reload() = %v, want ErrNotReloadRequired", err)
		}
		res, err := p.rt.WaitRun(context.Background())
		requireCompleted(t, p, inv, res, err)
		if _, err := p.rt.WaitRun(context.Background()); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
			t.Fatalf("second WaitRun() = %v", err)
		}
	})
	t.Run("refused reload preserves unobserved commit", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		p := newPrepared(t, inv, nil)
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
		b.open()
		if err := spin(func() bool {
			_, err := p.rt.RetryCommit(context.Background())
			return errors.Is(err, sessiongate.ErrNoPendingCommit)
		}); err != nil {
			t.Fatal(err)
		}
		if err := p.rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
			t.Fatalf("Reload() = %v, want ErrNotReloadRequired", err)
		}
		res, err := p.rt.WaitCommit(context.Background())
		if err != nil || !res.Accepted {
			t.Fatalf("WaitCommit() = %+v, %v", res, err)
		}
		if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
			t.Fatalf("second WaitCommit() = %v", err)
		}
	})
	t.Run("failed reload preserves unobserved run and succeeding reload discards it", func(t *testing.T) {
		staleDetachedRun := func(t *testing.T) *prepared {
			t.Helper()
			inv := returning(modelexec.Outcome{Response: textResponse("unused")})
			p := newPrepared(t, inv, nil)
			p.commitBehind(t, p.sid)
			b := newBarrier(t)
			p.store.setHook(b.hook())
			waitCtx, cancel := context.WithCancel(context.Background())
			done := runAsync(waitCtx, p.rt, userRun("stale"))
			b.await(t)
			cancel()
			if out := receive(t, done); !errors.Is(out.err, context.Canceled) {
				t.Fatalf("Run() = %+v, %v", out.res, out.err)
			}
			b.open()
			if err := spin(func() bool {
				_, err := p.rt.RetryRun(context.Background())
				return errors.Is(err, sessionruntime.ErrNoActiveRun)
			}); err != nil {
				t.Fatal(err)
			}
			p.store.setHook(nil)
			return p
		}

		// A loader failure keeps the unobserved outcome available to WaitRun.
		p := staleDetachedRun(t)
		p.store.failRead.Store(true)
		if err := p.rt.Reload(context.Background()); !errors.Is(err, errStorage) {
			t.Fatalf("failed Reload() = %v, want errStorage", err)
		}
		p.store.failRead.Store(false)
		res, err := p.rt.WaitRun(context.Background())
		if !errors.Is(err, session.ErrConflict) || !res.ReloadRequired {
			t.Fatalf("WaitRun() after failed Reload = %+v, %v", res, err)
		}

		// A succeeding Reload discards the unobserved outcome.
		p2 := staleDetachedRun(t)
		if err := p2.rt.Reload(context.Background()); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
		if _, err := p2.rt.WaitRun(context.Background()); !errors.Is(err, sessionruntime.ErrNoActiveRun) {
			t.Fatalf("WaitRun() after successful Reload = %v, want ErrNoActiveRun", err)
		}
	})
}

func TestSuccessorLoadRecognizesLostAckOutcome(t *testing.T) {
	var p *prepared
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		p.store.setHook(lostAckAppend)
		return modelexec.Outcome{Response: textResponse("accepted")}, nil
	}}
	p = newPrepared(t, inv, nil)
	paused, err := p.rt.Run(context.Background(), userRun("hello"))
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageOutcomeCommit {
		t.Fatalf("Run() = %+v, %v", paused, err)
	}
	p.store.setHook(nil)
	// The paused run does not block a graceful handoff.
	rt := p.successor(t)
	s, err := rt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if lastResponse(t, s).RequestID() != paused.RequestID || inv.calls.Load() != 1 {
		t.Fatalf("successor missed the accepted response (calls %d)", inv.calls.Load())
	}
	requireForeignRun(t, rt, paused.RunID)
	if inv.calls.Load() != 1 {
		t.Fatal("successor re-invoked")
	}
}

func TestLeaseLossBeforeAdmissionWritesNothing(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("unused")})
	p := newPrepared(t, inv, nil)
	appends := p.store.appends.Load()
	p.store.setHook(afterAppend(func() {
		p.store.setHook(nil)
		if err := p.loseLease(); err != nil {
			t.Error(err)
		}
	}))
	res, err := p.rt.Run(context.Background(), userRun("hello"))
	if err == nil || res.Invoked || !res.RequestCommit.Accepted || res.EndReason != "" || inv.calls.Load() != 0 {
		t.Fatalf("Run() = %+v, %v", res, err)
	}
	if p.store.appends.Load() != appends+1 {
		t.Fatal("closeout written under lost ownership")
	}
	if c := countRecords(p.loaded(t, p.sid)); c.requests != 1 || c.ended != 0 {
		t.Fatalf("records = %+v", c)
	}
}

func TestLeaseLossDuringInvokeIsNotPersisted(t *testing.T) {
	b := newBarrier(t)
	inv := &invoker{fn: func(ctx context.Context, _ modelrequest.Request) (modelexec.Outcome, error) {
		close(b.entered)
		<-ctx.Done()
		return modelexec.Outcome{}, ctx.Err()
	}}
	p := newPrepared(t, inv, nil)
	appends := p.store.appends.Load()
	done := runAsync(context.Background(), p.rt, userRun("hello"))
	b.await(t)
	if err := p.loseLease(); err != nil {
		t.Fatal(err)
	}
	out := receive(t, done)
	if _, ctx := inv.last(); ctx.Err() == nil {
		t.Fatal("invocation context survived lease loss")
	}
	if out.err == nil || !out.res.Invoked || out.res.OutcomeKind != modelexec.OutcomeNone || out.res.EndReason != "" {
		t.Fatalf("Run() = %+v, %v", out.res, out.err)
	}
	if p.store.appends.Load() != appends+1 {
		t.Fatal("outcome or closeout written under lost ownership")
	}
	rt := p.loadOn(t, p.takeOverManager(t))
	s, _ := rt.Snapshot()
	if c := countRecords(s); c.requests != 1 || c.responses != 0 || c.failures != 0 || c.ended != 0 {
		t.Fatalf("records = %+v", c)
	}
	requireForeignRun(t, rt, out.res.RunID)
	if inv.calls.Load() != 1 {
		t.Fatal("re-invoked")
	}
}

// takeOverManager expires p's lost lease in storage and returns a new Manager
// that can claim the next generation.
func (p *prepared) takeOverManager(t *testing.T) *resourcegroup.Manager {
	t.Helper()
	p.store.superseded.Store(false)
	p.h.clock.Advance(leaseDuration)
	return p.h.manager(t)
}

func TestDelayedAppendFencedAfterTakeover(t *testing.T) {
	b := newBarrier(t)
	fenced := make(chan error, 1)
	var p *prepared
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		p.store.setHook(func(_ context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
			p.store.setHook(nil)
			close(b.entered)
			<-b.release
			obs, err := next(context.Background()) // already in flight: ignores cancellation
			fenced <- err
			return obs, err
		})
		return modelexec.Outcome{Response: textResponse("late")}, nil
	}}
	p = newPrepared(t, inv, nil)
	done := runAsync(context.Background(), p.rt, userRun("hello"))
	b.await(t)
	if err := p.loseLease(); err != nil {
		t.Fatal(err)
	}
	successor := p.takeOverManager(t)
	g, err := successor.Load(context.Background(), p.g.GroupID())
	if err != nil {
		t.Fatalf("takeover Load() = %v", err)
	}
	b.open()
	if err := receive(t, fenced); !errors.Is(err, groupstorage.ErrSuperseded) {
		t.Fatalf("delayed append = %v, want groupstorage.ErrSuperseded", err)
	}
	out := receive(t, done)
	if !errors.Is(out.err, session.ErrAcceptanceUnknown) || out.res.Stage != sessionruntime.RunStageOutcomeCommit || !out.res.Invoked || inv.calls.Load() != 1 {
		t.Fatalf("Run() = %+v, %v", out.res, out.err)
	}
	if _, err := p.rt.RetryRun(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("RetryRun() after takeover = %v", err)
	}
	rt, err := sessionruntime.Load(context.Background(), g, p.sid, p.config())
	if err != nil {
		t.Fatal(err)
	}
	s, _ := rt.Snapshot()
	if c := countRecords(s); c.responses != 0 || c.failures != 0 || c.ended != 0 {
		t.Fatalf("outcome accepted under lost generation: %+v", c)
	}
}

func TestGracefulShutdownInterruptsRun(t *testing.T) {
	t.Run("between acceptance and admission", func(t *testing.T) {
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		p := newPrepared(t, inv, nil)
		shut := make(chan error, 1)
		p.store.setHook(afterAppend(func() {
			p.store.setHook(nil)
			go func() { shut <- p.g.Shutdown(context.Background()) }()
			if err := awaitClosing(p.rt); err != nil {
				t.Error(err)
			}
		}))
		res, err := p.rt.Run(context.Background(), userRun("hello"))
		if !errors.Is(err, context.Canceled) || res.Invoked || res.EndReason != session.RunEndedInterrupted || inv.calls.Load() != 0 {
			t.Fatalf("Run() = %+v, %v", res, err)
		}
		requireCleanHandoff(t, p, shut, res.RunID)
	})
	t.Run("during cooperative invoke", func(t *testing.T) {
		b := newBarrier(t)
		inv := &invoker{fn: func(ctx context.Context, _ modelrequest.Request) (modelexec.Outcome, error) {
			close(b.entered)
			<-ctx.Done()
			return modelexec.Outcome{}, ctx.Err()
		}}
		p := newPrepared(t, inv, nil)
		done := runAsync(context.Background(), p.rt, userRun("hello"))
		b.await(t)
		shut := make(chan error, 1)
		go func() { shut <- p.g.Shutdown(context.Background()) }()
		out := receive(t, done)
		if !errors.Is(out.err, context.Canceled) || !out.res.Invoked || out.res.EndReason != session.RunEndedInterrupted || inv.calls.Load() != 1 {
			t.Fatalf("Run() = %+v, %v", out.res, out.err)
		}
		requireCleanHandoff(t, p, shut, out.res.RunID)
	})
}

// requireCleanHandoff checks that the graceful group shutdown released the
// lease and left run interrupted for a successor.
func requireCleanHandoff(t *testing.T, p *prepared, shut <-chan error, run session.RunID) {
	t.Helper()
	if err := receive(t, shut); err != nil {
		t.Fatalf("Group Shutdown() = %v", err)
	}
	if p.store.releases.Load() != 1 {
		t.Fatalf("releases = %d", p.store.releases.Load())
	}
	rt := p.loadOn(t, p.h.manager(t))
	s, err := rt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	requireEnded(t, s, run, session.RunEndedInterrupted)
}

func TestBoundedShutdownWithUnresolvedWork(t *testing.T) {
	cases := map[string]func(p **prepared, b *barrier) *invoker{
		"uncooperative invoker": func(_ **prepared, b *barrier) *invoker {
			return &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
				close(b.entered)
				<-b.release // ignores cancellation
				return modelexec.Outcome{Response: textResponse("late")}, nil
			}}
		},
		"hung append": func(p **prepared, b *barrier) *invoker {
			return &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
				(*p).store.setHook(b.hook())
				return modelexec.Outcome{Response: textResponse("late")}, nil
			}}
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			b := newBarrier(t)
			var p *prepared
			p = newPrepared(t, build(&p, b), nil)
			done := runAsync(context.Background(), p.rt, userRun("hello"))
			b.await(t)
			ctx, cancel := context.WithCancel(context.Background())
			shut := make(chan error, 1)
			go func() { shut <- p.g.Shutdown(ctx) }()
			if err := awaitClosing(p.rt); err != nil {
				t.Fatal(err)
			}
			cancel()
			if err := receive(t, shut); err == nil {
				t.Fatal("Group Shutdown() reported a clean drain")
			}
			select {
			case <-p.g.Done():
			case <-time.After(testTimeout):
				t.Fatal("group teardown hung")
			}
			if p.g.Err() == nil || p.store.releases.Load() != 0 {
				t.Fatalf("teardown = %v, releases = %d; want error and no release", p.g.Err(), p.store.releases.Load())
			}
			// The runtime still reports its unresolved work.
			if err := p.rt.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
				t.Fatalf("runtime Shutdown() = %v", err)
			}
			b.open()
			receive(t, done)
		})
	}
}
