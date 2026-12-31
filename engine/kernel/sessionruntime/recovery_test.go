package sessionruntime_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// strandRun drives one run on p.rt until its failAt-th append, counted from
// the run's start, fails without appending. The run pauses on unknown
// acceptance, so accepted history keeps it active.
func strandRun(t *testing.T, p *prepared, failAt int32) session.RunID {
	t.Helper()
	p.store.setHook(nth(failAt, failAppend))
	res, err := runWait(p.rt, userRun("hello"))
	if !errors.Is(err, session.ErrAcceptanceUnknown) || res.RunID == (session.RunID{}) {
		t.Fatalf("stranded run = %+v, %v", res, err)
	}
	return res.RunID
}

// writeBehind submits one batch authored by fn through an independent Session
// over the raw backend, bypassing p.rt and the append instrumentation.
func (p *prepared) writeBehind(t *testing.T, fn func(*session.SessionCommit) error) {
	t.Helper()
	ctx := context.Background()
	cfg := p.config()
	hist, err := history.New(p.store.raw(p.sid.ResourceID()), cfg.History)
	if err != nil {
		t.Fatal(err)
	}
	other, err := session.Load(ctx, hist, p.sid, cfg.Session)
	if err != nil {
		t.Fatal(err)
	}
	b, err := other.BeginCommit()
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(b); err != nil {
		t.Fatalf("independent authoring = %v", err)
	}
	if _, err := other.SubmitCommit(ctx, b); err != nil {
		t.Fatalf("independent SubmitCommit() = %v", err)
	}
}

// handoff gracefully releases p's group, which leaves a paused run active in
// accepted history, then loads p's session on a new Manager configured with
// inv and tweak, so p's helpers address the successor. Loading must not append.
func (p *prepared) handoff(t *testing.T, inv modelexec.Invoker, tweak func(*sessionruntime.Config)) {
	t.Helper()
	ctx := context.Background()
	if err := p.g.Shutdown(ctx); err != nil {
		t.Fatalf("Group Shutdown() = %v", err)
	}
	p.store.setHook(nil)
	p.inv, p.h.tweak = inv, tweak
	p.start = p.h.clock.Now()
	p.m = p.h.manager(t)
	g, err := p.m.Load(ctx, p.g.GroupID())
	if err != nil {
		t.Fatalf("successor group Load() = %v", err)
	}
	p.g = g
	before := p.store.appends.Load()
	if p.rt, err = sessionruntime.Load(ctx, g, p.sid, sessionruntime.StaticConfig(p.config())); err != nil {
		t.Fatalf("successor sessionruntime.Load() = %v", err)
	}
	if got := p.store.appends.Load(); got != before {
		t.Fatalf("Load appended %d commits", got-before)
	}
}

type closeInterruptedOutcome struct {
	res sessionruntime.CloseInterruptedRunResult
	err error
}

// closeInterruptedAsync runs CloseInterruptedRun on its own goroutine.
func closeInterruptedAsync(ctx context.Context, rt *sessionruntime.SessionRuntime) <-chan closeInterruptedOutcome {
	ch := make(chan closeInterruptedOutcome, 1)
	go func() {
		res, err := rt.CloseInterruptedRun(ctx)
		ch <- closeInterruptedOutcome{res, err}
	}()
	return ch
}

// requireClosedWithReason closes out run with exactly one append and the
// expected EndReason, leaving no outcome for WaitCommit, and returns the
// result.
func requireClosedWithReason(t *testing.T, p *prepared, run session.RunID, wantReason session.RunEndedReason) sessionruntime.CloseInterruptedRunResult {
	t.Helper()
	before := p.store.appends.Load()
	got, err := p.rt.CloseInterruptedRun(context.Background())
	if err != nil || got.RunID != run || !got.Commit.Accepted || got.Commit.ReloadRequired || got.EndReason != wantReason {
		t.Fatalf("CloseInterruptedRun() = %+v, %v; want accepted closeout of %v with %q", got, err, run, wantReason)
	}
	if n := p.store.appends.Load() - before; n != 1 {
		t.Fatalf("CloseInterruptedRun appended %d times, want 1", n)
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() after CloseInterruptedRun = %v", err)
	}
	if s := p.snapshot(t); s.Head() != got.Commit.Head || s.ActiveRun() != (session.RunID{}) {
		t.Fatalf("snapshot head = %v active = %v; want %v idle", s.Head(), s.ActiveRun(), got.Commit.Head)
	}
	return got
}

// requireRecovered closes out run with session.RunEndedInterrupted.
func requireRecovered(t *testing.T, p *prepared, run session.RunID) sessionruntime.CloseInterruptedRunResult {
	t.Helper()
	return requireClosedWithReason(t, p, run, session.RunEndedInterrupted)
}

// requireRefused checks that CloseInterruptedRun refuses with want before
// starting.
func requireRefused(t *testing.T, rt *sessionruntime.SessionRuntime, want error) {
	t.Helper()
	requireRefusal(t, want)(rt.CloseInterruptedRun(context.Background()))
}

// requireRefusal returns a check that a CloseInterruptedRun result is a
// zero-result refusal with want.
func requireRefusal(t *testing.T, want error) func(sessionruntime.CloseInterruptedRunResult, error) {
	return func(got sessionruntime.CloseInterruptedRunResult, err error) {
		t.Helper()
		if got != (sessionruntime.CloseInterruptedRunResult{}) || !errors.Is(err, want) {
			t.Fatalf("CloseInterruptedRun() = %+v, %v; want zero result and %v", got, err, want)
		}
	}
}

// settled is one expected recovery disposition.
type settled struct {
	call session.RequestedCallID
	want session.ToolDisposition
}

// requireCloseout checks that s holds exactly prev records plus the ordinary
// recovery closeout: wants in order, then a non-bulk ending of run.
func requireCloseout(t *testing.T, s session.Snapshot, prev int, run session.RunID, wants ...settled) {
	t.Helper()
	if s.RecordCount() != prev+len(wants)+1 {
		t.Fatalf("records = %d, want %d", s.RecordCount(), prev+len(wants)+1)
	}
	for i, w := range wants {
		v, ok := s.RecordAt(prev + i).ToolDisposition()
		if !ok || v.CallID() != w.call {
			t.Fatalf("closeout record %d is not the disposition of %v", i, w.call)
		}
		got := v.MutableClone()
		got.RunID, got.RequestID, got.CallID = 0, 0, 0
		if !got.Equal(w.want) {
			t.Fatalf("disposition of %v = %+v, want %+v", w.call, got, w.want)
		}
	}
	end, ok := s.RecordAt(prev + len(wants)).RunEnded()
	if !ok || end.RunID() != run || end.Reason() != session.RunEndedInterrupted || end.BulkToolCloseout() {
		t.Fatalf("closeout ending = %v, %v %q bulk=%t", ok, end.RunID(), end.Reason(), end.BulkToolCloseout())
	}
	if s.ActiveRun() != (session.RunID{}) {
		t.Fatalf("active run %v after closeout", s.ActiveRun())
	}
}

// threeCalls requests call-a (read), call-b (write), then call-c (list).
func threeCalls() *session.ModelResponse {
	return callsResponse(requested("call-a", "read", `{}`), requested("call-b", "write", `{}`), requested("call-c", "list", `{}`))
}

// strandMixed strands a run whose first turn settled one call and whose
// second turn settled call-a, invoked call-b without settling it, and never
// invoked call-c. It returns the run and call-b and call-c.
func strandMixed(t *testing.T) (p *prepared, run session.RunID, invoked, uninvoked session.RequestedCallID) {
	t.Helper()
	inv, _ := turns(oneCall(), threeCalls())
	p = newToolRuntime(t, inv, &toolExec{})
	// Appends: request, outcome, invocation, disposition (turn 1); request,
	// outcome, then call-a's invocation and disposition and call-b's
	// invocation (turn 2); call-b's disposition fails.
	run = strandRun(t, p, 10)
	s := p.snapshot(t)
	calls := requestedCalls(s)
	if len(calls) != 2 || len(calls[0]) != 1 || len(calls[1]) != 3 {
		t.Fatalf("requested calls = %v", calls)
	}
	for _, c := range []session.RequestedCallID{calls[0][0], calls[1][0]} {
		if _, ok := dispositionOf(s, c); !ok {
			t.Fatalf("call %v not settled before stranding", c)
		}
	}
	if _, ok := invocationOf(s, calls[1][1]); !ok {
		t.Fatal("call-b not invoked before stranding")
	}
	if _, ok := dispositionOf(s, calls[1][1]); ok {
		t.Fatal("call-b settled before stranding")
	}
	requireUninvoked(t, s, calls[1][2])
	return p, run, calls[1][1], calls[1][2]
}

func TestCloseInterruptedRunClosesIncompletePrefixes(t *testing.T) {
	type shape struct {
		strand func(t *testing.T) (*prepared, session.RunID)
		// check verifies the stranded prefix s and returns the expected
		// recovery dispositions.
		check func(t *testing.T, s session.Snapshot, run session.RunID) []settled
	}
	finalShape := func(resp *session.ModelResponse) shape {
		return shape{
			strand: func(t *testing.T) (*prepared, session.RunID) {
				inv, _ := turns(resp)
				p := newPrepared(t, inv, nil)
				return p, strandRun(t, p, 3)
			},
			check: func(t *testing.T, s session.Snapshot, _ session.RunID) []settled {
				if _, ok := s.PendingModelRequest(); ok || lastResponse(t, s).Terminal() != resp.Terminal {
					t.Fatal("final response not accepted before stranding")
				}
				return nil
			},
		}
	}
	shapes := map[string]shape{
		"pending model request": {
			strand: func(t *testing.T) (*prepared, session.RunID) {
				p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("unaccepted")}), nil)
				return p, strandRun(t, p, 2)
			},
			check: func(t *testing.T, s session.Snapshot, _ session.RunID) []settled {
				if _, ok := s.PendingModelRequest(); !ok {
					t.Fatal("no pending model request")
				}
				return nil
			},
		},
		"run started alone": {
			strand: func(t *testing.T) (*prepared, session.RunID) {
				p := newPrepared(t, nil, nil)
				var run session.RunID
				p.writeBehind(t, func(b *session.SessionCommit) (err error) {
					run, err = b.StartRun()
					return err
				})
				return p, run
			},
			check: func(t *testing.T, s session.Snapshot, _ session.RunID) []settled {
				if c := countRecords(s); c.runs != 1 || c.inputs != 0 || c.requests != 0 {
					t.Fatalf("records = %+v", c)
				}
				return nil
			},
		},
		"uninvoked requested calls": {
			strand: func(t *testing.T) (*prepared, session.RunID) {
				inv, _ := turns(twoCalls())
				p := newToolRuntime(t, inv, &toolExec{})
				return p, strandRun(t, p, appendInvocation)
			},
			check: func(t *testing.T, s session.Snapshot, _ session.RunID) []settled {
				calls := requestedCalls(s)[0]
				if invocations, dispositions := toolFacts(s); len(calls) != 2 || invocations != 0 || dispositions != 0 {
					t.Fatalf("calls = %v, tool facts = %d, %d", calls, invocations, dispositions)
				}
				notInvoked := notInvokedDisposition(session.ToolNotInvokedInterrupted)
				return []settled{{calls[0], notInvoked}, {calls[1], notInvoked}}
			},
		},
		"mixed tool states": {
			strand: func(t *testing.T) (*prepared, session.RunID) {
				p, run, _, _ := strandMixed(t)
				return p, run
			},
			check: func(_ *testing.T, s session.Snapshot, _ session.RunID) []settled {
				calls := requestedCalls(s)[1]
				return []settled{
					{calls[1], indeterminateDisposition(session.ToolIndeterminateExecutorLost)},
					{calls[2], notInvokedDisposition(session.ToolNotInvokedInterrupted)},
				}
			},
		},
		"uninvoked before invoked": {
			strand: func(t *testing.T) (*prepared, session.RunID) {
				inv, _ := turns(twoCalls())
				p := newToolRuntime(t, inv, &toolExec{})
				// Strand right after ModelResponse (both calls uninvoked), then
				// record a ToolInvocation for only the second call so response
				// order puts uninvoked before invoked.
				run := strandRun(t, p, 3)
				calls := requestedCalls(p.snapshot(t))[0]
				p.writeBehind(t, func(b *session.SessionCommit) error {
					return b.AddToolInvocation(calls[1], session.ToolInvocation{Name: "write"})
				})
				return p, run
			},
			check: func(_ *testing.T, s session.Snapshot, _ session.RunID) []settled {
				calls := requestedCalls(s)[0]
				return []settled{
					{calls[0], notInvokedDisposition(session.ToolNotInvokedInterrupted)},
					{calls[1], indeterminateDisposition(session.ToolIndeterminateExecutorLost)},
				}
			},
		},
		"final normal response":     finalShape(textResponse("final")),
		"final non-normal response": finalShape(terminalResponse(session.ResponseTerminalRefusal, 0)),
		"invocation failure": {
			strand: func(t *testing.T) (*prepared, session.RunID) {
				p := newPrepared(t, returning(modelexec.Outcome{Failure: failure()}), nil)
				return p, strandRun(t, p, 3)
			},
			check: func(t *testing.T, s session.Snapshot, _ session.RunID) []settled {
				if c := countRecords(s); c.failures != 1 || c.responses != 0 {
					t.Fatalf("records = %+v", c)
				}
				return nil
			},
		},
	}
	for name, sh := range shapes {
		for _, forbid := range []bool{false, true} {
			mode := "nil invoker and executor"
			if forbid {
				mode = "forbidding invoker and executor"
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				p, run := sh.strand(t)
				var inv modelexec.Invoker
				var tweak func(*sessionruntime.Config)
				forbidInv, forbidExec := newForbidInvoker(), &forbidToolExecutor{}
				if forbid {
					inv, tweak = forbidInv, func(c *sessionruntime.Config) { c.ToolExecutor = forbidExec }
				}
				p.handoff(t, inv, tweak)
				before := p.snapshot(t)
				if before.ActiveRun() != run {
					t.Fatalf("active run = %v, want %v", before.ActiveRun(), run)
				}
				if active, ok := p.rt.ActiveRun(); ok {
					t.Fatalf("ActiveRun() = %v for a foreign run", active)
				}
				wants := sh.check(t, before, run)
				prevCounts := countRecords(before)

				requireRecovered(t, p, run)
				s := p.loaded(t, p.sid)
				requireCloseout(t, s, before.RecordCount(), run, wants...)
				// A pending request stays unresolved: nothing is fabricated.
				if c := countRecords(s); c.responses != prevCounts.responses || c.failures != prevCounts.failures {
					t.Fatalf("records = %+v, before %+v", c, prevCounts)
				}
				if forbidInv.calls.Load() != 0 {
					t.Fatal("CloseInterruptedRun invoked the model")
				}
				forbidExec.assertZeroCalls(t)
			})
		}
	}
}

func TestCloseInterruptedRunAfterPassiveLoadAndReload(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	p := newPrepared(t, inv, nil)
	run := strandRun(t, p, 2)
	p.handoff(t, inv, nil)

	appends := p.store.appends.Load()
	requireForeignRun(t, p.rt, run)
	// A stale runtime reloads passively, still without owning the run.
	p.commitBehind(t, p.sid)
	if _, err := commitRoot(p.rt, "stale"); !errors.Is(err, session.ErrConflict) {
		t.Fatalf("stale Commit() = %v", err)
	}
	appends++
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	requireForeignRun(t, p.rt, run)
	if got := p.store.appends.Load(); got != appends || inv.calls.Load() != 1 {
		t.Fatalf("passive Load/Reload/StartRun appended %d, invoked %d", got-appends, inv.calls.Load()-1)
	}

	requireRecovered(t, p, run)
	if inv.calls.Load() != 1 {
		t.Fatal("CloseInterruptedRun invoked the model")
	}
	res, err := runWait(p.rt, userRun("after recovery"))
	if err != nil || res.RunID == run || res.RunID == (session.RunID{}) || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run after recovery = %+v, %v", res, err)
	}
}

func TestCloseInterruptedRunAfterReloadRequiredStop(t *testing.T) {
	inv := returning(modelexec.Outcome{Response: textResponse("ok")})
	p := newPrepared(t, inv, nil)
	p.store.setHook(lostAckAppend)
	run := startRun(t, p.rt, userRun("hello"))
	if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Wait() = %v", err)
	}
	p.store.setHook(nil)
	p.commitBehind(t, p.sid)
	stopped, err := retryWait(t, run)
	if !errors.Is(err, session.ErrReloadRequired) || !stopped.RequestCommit.Accepted || !stopped.ReloadRequired {
		t.Fatalf("retried run = %+v, %v", stopped, err)
	}

	appends := p.store.appends.Load()
	requireRefused(t, p.rt, session.ErrReloadRequired)
	if p.store.appends.Load() != appends {
		t.Fatal("refused CloseInterruptedRun appended")
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() after refusal = %v", err)
	}
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatalf("Reload() = %v", err)
	}
	requireRecovered(t, p, stopped.RunID)
	requireCloseout(t, p.loaded(t, p.sid), p.snapshot(t).RecordCount()-1, stopped.RunID)
	if inv.calls.Load() != 0 {
		t.Fatal("CloseInterruptedRun invoked the model")
	}
	next, err := runWait(p.rt, userRun("next"))
	if err != nil || next.RunID == stopped.RunID || next.EndReason != session.RunEndedCompleted {
		t.Fatalf("run after recovery = %+v, %v", next, err)
	}
}

func TestCloseInterruptedRunFallsBackUnderLimits(t *testing.T) {
	// requireBulk checks the lone bulk ending of run and the settlements it
	// derives for the unsettled calls.
	requireBulk := func(t *testing.T, p *prepared, prev int, run session.RunID, reason session.RunEndedReason, invoked, uninvoked session.RequestedCallID) {
		t.Helper()
		s := p.loaded(t, p.sid)
		if end := requireEnded(t, s, run, reason); !end.BulkToolCloseout() || s.RecordCount() != prev+1 {
			t.Fatalf("ending bulk=%t, records = %d; want a lone bulk ending after %d", end.BulkToolCloseout(), s.RecordCount(), prev)
		}
		if invoked == (session.RequestedCallID{}) {
			return
		}
		for _, c := range []session.RequestedCallID{invoked, uninvoked} {
			if _, ok := dispositionOf(s, c); ok {
				t.Fatalf("call %v has an explicit disposition", c)
			}
		}
		if settlementOf(t, s, invoked) != session.ToolSettlementIndeterminate || settlementOf(t, s, uninvoked) != session.ToolSettlementNotInvoked {
			t.Fatal("bulk closeout derived wrong settlements")
		}
	}

	t.Run("ordinary rejected falls back to bulk interrupted", func(t *testing.T) {
		p, run, invoked, uninvoked := strandMixed(t)
		n := p.snapshot(t).RecordCount()
		// The ordinary closeout needs three records; the bulk one fits.
		p.handoff(t, nil, func(c *sessionruntime.Config) { c.Session.Policy.SoftMaxRetainedRecords = n + 1 })
		requireClosedWithReason(t, p, run, session.RunEndedInterrupted)
		requireBulk(t, p, n, run, session.RunEndedInterrupted, invoked, uninvoked)
	})
	t.Run("ordinary and bulk rejected fall back to minimal limit ending", func(t *testing.T) {
		p, run, invoked, uninvoked := strandMixed(t)
		n := p.snapshot(t).RecordCount()
		p.handoff(t, nil, func(c *sessionruntime.Config) {
			c.Session.Policy.SoftMaxRetainedRecords, c.Session.Policy.MaxRetainedRecords = n, n+1
		})
		requireClosedWithReason(t, p, run, session.RunEndedLimit)
		requireBulk(t, p, n, run, session.RunEndedLimit, invoked, uninvoked)
	})
	t.Run("no unsettled calls falls back to minimal limit ending", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("unaccepted")}), nil)
		run := strandRun(t, p, 2)
		n := p.snapshot(t).RecordCount()
		p.handoff(t, nil, func(c *sessionruntime.Config) {
			c.Session.Policy.SoftMaxRetainedRecords, c.Session.Policy.MaxRetainedRecords = n, n+1
		})
		requireClosedWithReason(t, p, run, session.RunEndedLimit)
		requireBulk(t, p, n, run, session.RunEndedLimit, session.RequestedCallID{}, session.RequestedCallID{})
	})
	t.Run("uncertain limit failure never falls back", func(t *testing.T) {
		p, run, _, _ := strandMixed(t)
		p.handoff(t, nil, nil)
		n := p.snapshot(t).RecordCount()
		p.store.setHook(failWithErr(codec.ErrLimitExceeded))
		before := p.store.appends.Load()
		got, err := p.rt.CloseInterruptedRun(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || !errors.Is(err, codec.ErrLimitExceeded) ||
			got.RunID != run || got.Commit.Accepted || got.Commit.Proposal == (history.CommitRef{}) || got.EndReason != "" {
			t.Fatalf("CloseInterruptedRun() = %+v, %v", got, err)
		}
		if n := p.store.appends.Load() - before; n != 1 {
			t.Fatalf("appends = %d, want 1 (no fallback)", n)
		}
		// Paused in modeCommit with the same outcome.
		res, err := p.rt.WaitCommit(context.Background())
		if res != got.Commit || !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("WaitCommit() = %+v, %v", res, err)
		}
		if c := p.loaded(t, p.sid).RecordCount(); c != n {
			t.Fatalf("records = %d, want %d", c, n)
		}
	})
}

func TestCloseInterruptedRunPreconditions(t *testing.T) {
	ctx := context.Background()
	t.Run("nil, zero, and nil context", func(t *testing.T) {
		for _, r := range []*sessionruntime.SessionRuntime{nil, {}} {
			requireRefused(t, r, resourcegroup.ErrInvalid)
		}
		p := newPrepared(t, nil, nil)
		var nilCtx context.Context
		requireRefusal(t, resourcegroup.ErrInvalid)(p.rt.CloseInterruptedRun(nilCtx))
	})
	t.Run("shutdown", func(t *testing.T) {
		p := newPrepared(t, nil, nil)
		if err := p.rt.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		requireRefused(t, p.rt, resourcegroup.ErrGroupShuttingDown)
	})
	t.Run("lease loss", func(t *testing.T) {
		p := newPrepared(t, nil, nil)
		if err := p.loseLease(); err != nil {
			t.Fatal(err)
		}
		// Involuntary teardown may shut the runtime down first.
		got, err := p.rt.CloseInterruptedRun(ctx)
		if got != (sessionruntime.CloseInterruptedRunResult{}) || !errors.Is(err, context.Canceled) && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("CloseInterruptedRun() = %+v, %v; want the ownership error", got, err)
		}
	})
	t.Run("ended wait context", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
		run := strandRun(t, p, 2)
		p.handoff(t, nil, nil)
		appends := p.store.appends.Load()
		requireRefusal(t, context.Canceled)(p.rt.CloseInterruptedRun(canceledContext()))
		if p.store.appends.Load() != appends {
			t.Fatal("refused CloseInterruptedRun appended")
		}
		requireRecovered(t, p, run)
	})
	idleCases := map[string]struct {
		stale bool
		want  error
	}{
		"idle without active run":          {false, session.ErrTransition},
		"stale idle requires reload first": {true, session.ErrReloadRequired},
	}
	for name, tc := range idleCases {
		t.Run(name, func(t *testing.T) {
			p := newPrepared(t, nil, nil)
			if tc.stale {
				p.commitBehind(t, p.sid)
				if _, err := commitRoot(p.rt, "stale"); !errors.Is(err, session.ErrConflict) {
					t.Fatalf("stale Commit() = %v", err)
				}
			}
			appends := p.store.appends.Load()
			requireRefused(t, p.rt, tc.want)
			if p.store.appends.Load() != appends {
				t.Fatal("refused CloseInterruptedRun appended")
			}
			if _, err := p.rt.WaitCommit(ctx); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
				t.Fatalf("WaitCommit() after refusal = %v", err)
			}
		})
	}
	t.Run("pre-start refusals preserve unobserved commit outcome", func(t *testing.T) {
		for _, stale := range []bool{false, true} {
			name := "idle ErrTransition"
			if stale {
				name = "stale ErrReloadRequired"
			}
			t.Run(name, func(t *testing.T) {
				p := newPrepared(t, nil, nil)
				b := newBarrier(t)
				p.store.setHook(b.hook())
				waitCtx, cancel := context.WithCancel(ctx)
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
					t.Fatalf("detached Commit() = %v", err)
				}
				if stale {
					p.commitBehind(t, p.sid)
				}
				b.open()
				if err := spin(func() bool {
					_, err := p.rt.RetryCommit(ctx)
					return errors.Is(err, sessiongate.ErrNoPendingCommit)
				}); err != nil {
					t.Fatal(err)
				}
				wantErr := session.ErrTransition
				if stale {
					wantErr = session.ErrReloadRequired
				}
				requireRefused(t, p.rt, wantErr)
				if stale {
					if _, err := commitRoot(p.rt, "refused"); !errors.Is(err, session.ErrReloadRequired) {
						t.Fatalf("Commit() on reload-required = %v; want ErrReloadRequired", err)
					}
				}
				// Neither pre-start refusal entered modeCommit or cleared the
				// detached commit's unobserved outcome.
				res, err := p.rt.WaitCommit(ctx)
				if stale {
					if !errors.Is(err, session.ErrConflict) || !res.ReloadRequired {
						t.Fatalf("WaitCommit() = %+v, %v; want detached ErrConflict", res, err)
					}
				} else if err != nil || !res.Accepted {
					t.Fatalf("WaitCommit() = %+v, %v; want detached accepted commit", res, err)
				}
			})
		}
	})
}

func TestCloseInterruptedRunRefusesCompetingWork(t *testing.T) {
	ctx := context.Background()
	t.Run("driving run", func(t *testing.T) {
		b := newBarrier(t)
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			close(b.entered)
			<-b.release
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		}}
		p := newPrepared(t, inv, nil)
		done := waitAsync(ctx, startRun(t, p.rt, userRun("hello")))
		b.await(t)
		requireRefused(t, p.rt, sessiongate.ErrBusy)
		b.open()
		if out := receive(t, done); out.err != nil {
			t.Fatalf("run = %v", out.err)
		}
	})
	t.Run("paused run", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
		strandRun(t, p, 2)
		requireRefused(t, p.rt, sessiongate.ErrBusy)
	})
	t.Run("running commit", func(t *testing.T) {
		p := newPrepared(t, nil, nil)
		b := newBarrier(t)
		p.store.setHook(b.hook())
		done := commitAsync(p.rt, "running")
		b.await(t)
		requireRefused(t, p.rt, sessiongate.ErrBusy)
		b.open()
		if out := receive(t, done); out.err != nil {
			t.Fatalf("Commit() = %v", out.err)
		}
	})
	t.Run("running recovery", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
		run := strandRun(t, p, 2)
		p.handoff(t, nil, nil)
		b := newBarrier(t)
		p.store.setHook(b.hook())
		done := closeInterruptedAsync(ctx, p.rt)
		b.await(t)
		requireRefused(t, p.rt, sessiongate.ErrBusy)
		if _, err := commitRoot(p.rt, "competing"); !errors.Is(err, sessiongate.ErrBusy) {
			t.Fatalf("Commit() during CloseInterruptedRun = %v", err)
		}
		b.open()
		if out := receive(t, done); out.err != nil || out.res.RunID != run || !out.res.Commit.Accepted || out.res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("CloseInterruptedRun() = %+v, %v", out.res, out.err)
		}
	})
	t.Run("reload", func(t *testing.T) {
		p := newPrepared(t, nil, nil)
		p.commitBehind(t, p.sid)
		if _, err := commitRoot(p.rt, "stale"); !errors.Is(err, session.ErrConflict) {
			t.Fatalf("stale Commit() = %v", err)
		}
		b := newBarrier(t)
		p.store.readBlock.Store(b)
		reloaded := make(chan error, 1)
		go func() { reloaded <- p.rt.Reload(ctx) }()
		b.await(t)
		requireRefused(t, p.rt, sessiongate.ErrBusy)
		b.open()
		if err := receive(t, reloaded); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
	})
}

func TestCloseInterruptedRunPausedOutOfBandCommitBlocksRecovery(t *testing.T) {
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	run := strandRun(t, p, 2)
	p.handoff(t, nil, nil)
	p.store.setHook(failAppend)
	if _, err := commitRoot(p.rt, "paused"); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("Commit() = %v", err)
	}
	requireRefused(t, p.rt, sessiongate.ErrPendingCommit)
	p.store.setHook(nil)
	if res, err := p.rt.RetryCommit(context.Background()); err != nil || !res.Accepted {
		t.Fatalf("RetryCommit() = %+v, %v", res, err)
	}
	requireRecovered(t, p, run)
}

// strandForRecovery returns a successor runtime holding a foreign active run
// with a pending model request, configured by tweak.
func strandForRecovery(t *testing.T, tweak func(*sessionruntime.Config)) (*prepared, session.RunID) {
	t.Helper()
	p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("ok")}), nil)
	run := strandRun(t, p, 2)
	p.handoff(t, nil, tweak)
	return p, run
}

func TestCloseInterruptedRunDetachedWait(t *testing.T) {
	p, run := strandForRecovery(t, nil)
	b := newBarrier(t)
	p.store.setHook(b.hook())
	waitCtx, cancel := context.WithCancel(context.Background())
	done := closeInterruptedAsync(waitCtx, p.rt)
	b.await(t)
	cancel()
	if out := receive(t, done); out.res != (sessionruntime.CloseInterruptedRunResult{RunID: run}) || !errors.Is(out.err, context.Canceled) {
		t.Fatalf("CloseInterruptedRun() = %+v, %v; want only the run and context.Canceled", out.res, out.err)
	}
	b.open()
	res, err := p.rt.WaitCommit(context.Background())
	if err != nil || !res.Accepted {
		t.Fatalf("WaitCommit() = %+v, %v", res, err)
	}
	if _, err := p.rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("second WaitCommit() = %v", err)
	}
	requireEnded(t, p.loaded(t, p.sid), run, session.RunEndedInterrupted)
}

func TestCloseInterruptedRunAcceptedWithNewerHead(t *testing.T) {
	p, run := strandForRecovery(t, func(c *sessionruntime.Config) {
		c.CommitRetry = sessionruntime.CommitRetryPolicy{BaseBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, Rand: fixedRand(0.5)}
	})
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	p.store.setHook(failFirstN(1, lostAckAppend))
	done := closeInterruptedAsync(context.Background(), p.rt)
	p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
	requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)
	// An independent writer builds on the lost-ack recovery commit.
	p.commitBehind(t, p.sid)
	p.h.commitClock.Advance(50 * time.Millisecond)

	out := receive(t, done)
	if out.err != nil || out.res.RunID != run || !out.res.Commit.Accepted || !out.res.Commit.ReloadRequired || out.res.EndReason != session.RunEndedInterrupted {
		t.Fatalf("CloseInterruptedRun() = %+v, %v; want accepted with newer head", out.res, out.err)
	}
	ev := requireEvents(t, sub, committed)[0].Committed
	if ev.Source != sessionruntime.CommitSourceRecovery || ev.Run != nil || !ev.ReloadRequired {
		t.Fatalf("EventCommitted = %+v", ev)
	}
	if s := p.loaded(t, p.sid); countRecords(s).ended != 1 {
		t.Fatal("recovery closeout not accepted exactly once")
	}
	requireRefused(t, p.rt, session.ErrReloadRequired)
}

func TestCloseInterruptedRunShutdown(t *testing.T) {
	t.Run("drains in-flight recovery and wakes its backoff", func(t *testing.T) {
		p, run := strandForRecovery(t, func(c *sessionruntime.Config) {
			c.CommitRetry = sessionruntime.CommitRetryPolicy{BaseBackoff: 10 * time.Minute, MaxBackoff: 30 * time.Minute, Rand: fixedRand(0.5)}
		})
		p.store.setHook(failFirstN(2, failAppend))
		done := closeInterruptedAsync(context.Background(), p.rt)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(5*time.Minute))
		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(context.Background()) }()
		// Shutdown wakes attempt 2 early; it fails and backs off 10m.
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(10*time.Minute))
		select {
		case err := <-shut:
			t.Fatalf("Shutdown() returned before recovery finished: %v", err)
		default:
		}
		p.h.commitClock.Advance(10 * time.Minute)
		if out := receive(t, done); out.err != nil || out.res.RunID != run || !out.res.Commit.Accepted || out.res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("CloseInterruptedRun() = %+v, %v", out.res, out.err)
		}
		if err := receive(t, shut); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		requireEnded(t, p.loaded(t, p.sid), run, session.RunEndedInterrupted)
	})
	t.Run("expired drain reports unresolved recovery", func(t *testing.T) {
		p, _ := strandForRecovery(t, nil)
		b := newBarrier(t)
		p.store.setHook(b.hook())
		done := closeInterruptedAsync(context.Background(), p.rt)
		b.await(t)
		if err := p.rt.Shutdown(canceledContext()); !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown() = %v", err)
		}
		b.open()
		receive(t, done)
	})
	t.Run("paused recovery does not hold up shutdown", func(t *testing.T) {
		p, run := strandForRecovery(t, nil)
		p.store.setHook(failAppend)
		if got, err := p.rt.CloseInterruptedRun(context.Background()); got.RunID != run || got.EndReason != "" || !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("CloseInterruptedRun() = %+v, %v", got, err)
		}
		if err := within(t, func() error { return p.rt.Shutdown(context.Background()) }); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
	})
}

func TestCloseInterruptedRunRacingSuccessors(t *testing.T) {
	t.Run("fenced takeover wins", func(t *testing.T) {
		p, run := strandForRecovery(t, nil)
		loser := p.rt
		b := newBarrier(t)
		fenced := make(chan error, 1)
		p.store.setHook(func(_ context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
			p.store.setHook(nil)
			close(b.entered)
			<-b.release
			obs, err := next(context.Background()) // already in flight: ignores local cancellation
			fenced <- err
			return obs, err
		})
		done := closeInterruptedAsync(context.Background(), loser)
		b.await(t)
		if err := p.loseLease(); err != nil {
			t.Fatal(err)
		}
		m := p.takeOverManager(t)
		winner := p.loadOn(t, m)
		got, err := winner.CloseInterruptedRun(context.Background())
		if err != nil || got.RunID != run || !got.Commit.Accepted || got.EndReason != session.RunEndedInterrupted {
			t.Fatalf("winner CloseInterruptedRun() = %+v, %v", got, err)
		}
		b.open() // the loser's delayed append is fenced by the higher generation
		if err := receive(t, fenced); !errors.Is(err, groupstorage.ErrSuperseded) {
			t.Fatalf("delayed append = %v; want groupstorage.ErrSuperseded", err)
		}
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) || !errors.Is(out.err, groupstorage.ErrSuperseded) ||
			out.res.RunID != run || out.res.Commit.Accepted || out.res.Commit.Proposal == (history.CommitRef{}) || out.res.EndReason != "" {
			t.Fatalf("loser CloseInterruptedRun() = %+v, %v; want uncertain superseded for %v", out.res, out.err, run)
		}
		s := p.loaded(t, p.sid)
		requireEnded(t, s, run, session.RunEndedInterrupted)
		if countRecords(s).ended != 1 {
			t.Fatal("duplicate recovery closeout")
		}
		requireRefused(t, winner, session.ErrTransition)
	})
	t.Run("competing writer causes conflict", func(t *testing.T) {
		p, run := strandForRecovery(t, nil)
		p.writeBehind(t, func(b *session.SessionCommit) error {
			return b.AddRunEnded(run, session.RunEnded{Reason: session.RunEndedInterrupted, BulkToolCloseout: true})
		})
		got, err := p.rt.CloseInterruptedRun(context.Background())
		if !errors.Is(err, session.ErrConflict) || got.RunID != run || got.Commit.Accepted || !got.Commit.ReloadRequired || got.EndReason != "" {
			t.Fatalf("CloseInterruptedRun() = %+v, %v; want conflict", got, err)
		}
		if err := p.rt.Reload(context.Background()); err != nil {
			t.Fatalf("Reload() = %v", err)
		}
		requireRefused(t, p.rt, session.ErrTransition)
		if s := p.loaded(t, p.sid); countRecords(s).ended != 1 {
			t.Fatal("duplicate recovery closeout")
		}
	})
}

// requireRecoveryStatus checks a recovery EventCommitStatus's attribution.
func requireRecoveryStatus(t *testing.T, ev *sessionruntime.CommitStatusEvent, run session.RunID) {
	t.Helper()
	if ev.Source != sessionruntime.CommitSourceRecovery || ev.Run != nil || ev.RunID != run ||
		ev.RequestID != (session.ModelRequestID{}) || ev.Stage != sessionruntime.RunStageInitial {
		t.Fatalf("CommitStatusEvent = %+v; want recovery of %v", ev, run)
	}
}

// requireRecoveryCommitted reads the next event as a recovery EventCommitted.
func requireRecoveryCommitted(t *testing.T, sub *sessionruntime.Subscription) {
	t.Helper()
	ev := requireEvents(t, sub, committed)[0].Committed
	if ev.Source != sessionruntime.CommitSourceRecovery || ev.Run != nil || ev.ReloadRequired {
		t.Fatalf("EventCommitted = %+v; want recovery", ev)
	}
}

func TestCloseInterruptedRunCommitRetry(t *testing.T) {
	policy := sessionruntime.CommitRetryPolicy{BaseBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, Rand: fixedRand(0.5)}
	t.Run("retries the frozen proposal", func(t *testing.T) {
		p, run := strandForRecovery(t, func(c *sessionruntime.Config) { c.CommitRetry = policy })
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		p.store.setHook(failFirstN(1, failAppend))
		baseLog := len(p.store.appendLog())
		done := closeInterruptedAsync(context.Background(), p.rt)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		w := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2)
		requireRecoveryStatus(t, w, run)
		late, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		if late.CommitStatus == nil || !late.CommitStatus.Status.Equal(w.Status) {
			t.Fatalf("late SubscribeState.CommitStatus = %+v; want %+v", late.CommitStatus, w.Status)
		}
		requireRecoveryStatus(t, late.CommitStatus, run)

		p.h.commitClock.Advance(50 * time.Millisecond)
		if out := receive(t, done); out.err != nil || out.res.RunID != run || !out.res.Commit.Accepted || out.res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("CloseInterruptedRun() = %+v, %v", out.res, out.err)
		}
		requireRecoveryCommitted(t, sub)
		requireNoCommitStatus(t, p.rt, "after recovery")
		log := p.store.appendLog()[baseLog:]
		if len(log) != 2 || log[0].proposal != w.Status.Proposal || log[1].proposal != w.Status.Proposal {
			t.Fatalf("appends = %+v; want the frozen proposal twice", log)
		}
		requireCloseout(t, p.loaded(t, p.sid), p.snapshot(t).RecordCount()-1, run)
	})
	t.Run("exhaustion pauses with cleared status", func(t *testing.T) {
		capped := policy
		capped.MaxAttempts = 2
		p, run := strandForRecovery(t, func(c *sessionruntime.Config) { c.CommitRetry = capped })
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		p.store.setHook(failAppend)
		done := closeInterruptedAsync(context.Background(), p.rt)
		p.h.commitClock.WaitForDeadline(t, p.h.commitClock.Now().Add(50*time.Millisecond))
		requireRecoveryStatus(t, requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusWaitingRetry, 2), run)
		p.h.commitClock.Advance(50 * time.Millisecond)

		out := receive(t, done)
		if !errors.Is(out.err, session.ErrAcceptanceUnknown) || out.res.RunID != run || out.res.Commit.Accepted || out.res.Commit.Proposal == (history.CommitRef{}) || out.res.EndReason != "" {
			t.Fatalf("CloseInterruptedRun() = %+v, %v", out.res, out.err)
		}
		cleared := requireCommitStatusEvent(t, sub, sessionruntime.CommitStatusCleared, 0)
		requireRecoveryStatus(t, cleared, run)
		requireNoCommitStatus(t, p.rt, "after exhaustion")
		if res, err := p.rt.WaitCommit(context.Background()); res != out.res.Commit || !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("WaitCommit() = %+v, %v", res, err)
		}
		p.store.setHook(nil)
		if res, err := p.rt.RetryCommit(context.Background()); err != nil || !res.Accepted {
			t.Fatalf("RetryCommit() = %+v, %v", res, err)
		}
		requireRecoveryCommitted(t, sub)
	})
}

func TestCloseInterruptedRunManualPause(t *testing.T) {
	ctx := context.Background()
	p, run := strandForRecovery(t, nil)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	p.store.setHook(failAppend)
	baseLog := len(p.store.appendLog())
	got, err := p.rt.CloseInterruptedRun(ctx)
	if !errors.Is(err, session.ErrAcceptanceUnknown) || got.RunID != run || got.Commit.Accepted || got.Commit.Proposal == (history.CommitRef{}) || got.EndReason != "" {
		t.Fatalf("CloseInterruptedRun() = %+v, %v", got, err)
	}
	requireNoEvent(t, sub)
	for range 2 {
		if res, err := p.rt.WaitCommit(ctx); res != got.Commit || !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("WaitCommit() = %+v, %v", res, err)
		}
	}
	if _, err := commitRoot(p.rt, "blocked"); !errors.Is(err, sessiongate.ErrPendingCommit) {
		t.Fatalf("Commit() while paused = %v", err)
	}
	requireRefused(t, p.rt, sessiongate.ErrPendingCommit)
	if n := len(p.store.appendLog()) - baseLog; n != 1 {
		t.Fatalf("appends while paused = %d, want 1", n)
	}

	if _, err := p.rt.RetryCommit(ctx); !errors.Is(err, session.ErrAcceptanceUnknown) {
		t.Fatalf("first RetryCommit() = %v", err)
	}
	requireNoEvent(t, sub)
	p.store.setHook(nil)
	if res, err := p.rt.RetryCommit(ctx); err != nil || !res.Accepted {
		t.Fatalf("second RetryCommit() = %+v, %v", res, err)
	}
	requireRecoveryCommitted(t, sub)
	log := p.store.appendLog()[baseLog:]
	if len(log) != 3 {
		t.Fatalf("appends = %d, want 3", len(log))
	}
	for _, rec := range log {
		if rec.proposal != got.Commit.Proposal {
			t.Fatalf("appends = %+v; want the frozen proposal", log)
		}
	}
	requireCloseout(t, p.loaded(t, p.sid), p.snapshot(t).RecordCount()-1, run)
	if _, err := p.rt.WaitCommit(ctx); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() after acceptance = %v", err)
	}
}
