package sessionruntime_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// These tests hold one History append at a deterministic barrier and prove,
// through the full SessionRuntime composition, that cancellation signaling,
// control-plane observation, and collection of already-admitted work stay
// responsive while storage waits, without implying acceptance or authorizing
// dependent work. Every latch and held append registers its release after the
// fixture, so cleanup releases it before the fixture's Manager.Shutdown.

// heldMode selects whether a held append writes before or after its barrier.
type heldMode int

const (
	// holdThenWrite appends only when released; an attempt that ends first
	// fails before write.
	holdThenWrite heldMode = iota
	// writeThenHold appends on entry; an attempt that ends before release
	// loses the acknowledgement of an accepted write.
	writeThenHold
)

func (m heldMode) String() string {
	if m == writeThenHold {
		return "lost ack"
	}
	return "failed before write"
}

// held returns a hook that enters b and holds the append until b opens or the
// attempt context ends (CommitTimeout, an expired Shutdown drain, or ownership
// loss), which it reports as the attempt's error. Unlike barrier.hook it
// honors the attempt context, so the gate's bounds still apply.
func (b *barrier) held(mode heldMode) appendHook {
	return func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		var obs history.Observation
		if mode == writeThenHold {
			var err error
			if obs, err = next(ctx); err != nil {
				return obs, err
			}
		}
		close(b.entered)
		select {
		case <-b.release:
			if mode == writeThenHold {
				return obs, nil
			}
			return next(ctx)
		case <-ctx.Done():
			return history.Observation{}, ctx.Err()
		}
	}
}

// holdAppend holds the nth append from now at a new barrier; later appends,
// including a retry of the held one, pass through.
func (p *prepared) holdAppend(t *testing.T, n int32, mode heldMode) *barrier {
	t.Helper()
	b := newBarrier(t)
	p.store.setHook(onAppends(map[int32]appendHook{n: b.held(mode)}))
	return b
}

// heldRecord returns the nth append after base.
func (p *prepared) heldRecord(t *testing.T, base, n int32) appendRecord {
	t.Helper()
	log := p.store.appendLog()
	if int(base+n) > len(log) {
		t.Fatalf("append log has %d entries, want at least %d", len(log), base+n)
	}
	return log[base+n-1]
}

// expireCommit waits until the in-flight attempt waits on its CommitTimeout,
// then advances the commit clock past it.
func (p *prepared) expireCommit(t *testing.T) {
	t.Helper()
	c := p.h.commitClock
	c.WaitForDeadline(t, c.Now().Add(commitTimeout))
	c.Advance(commitTimeout)
}

// latch is a test-owned signal opened at most once.
type latch struct {
	ch   chan struct{}
	once sync.Once
}

func newLatch() *latch { return &latch{ch: make(chan struct{})} }

func (l *latch) open() { l.once.Do(func() { close(l.ch) }) }

// openOnCleanup releases each latch when the test ends; call it after creating
// the fixture so the release precedes Manager.Shutdown.
func openOnCleanup(t *testing.T, ls ...*latch) {
	for _, l := range ls {
		t.Cleanup(l.open)
	}
}

// promptly runs fn off the test goroutine and fails unless it returns, proving
// fn does not wait for the held append.
func promptly(t *testing.T, desc string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	waitSignal(t, done, desc)
}

// readExec classifies "read" calls as parallel reads and everything else as
// serial, delegating Execute to execute.
func readExec(execute func(ctx context.Context, rel uint64) (toolexec.Outcome, error)) *classifyingToolExec {
	exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if in.Call.Name() == "read" {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	})
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		return execute(ctx, in.Invocation.CallID().RequestRelative())
	}
	return exec
}

// requireRefusesCompetingWork checks that StartRun and Commit fail fast with
// ErrBusy while a run or commit owns the unresolved append.
func requireRefusesCompetingWork(t *testing.T, p *prepared) {
	t.Helper()
	promptly(t, "competing StartRun", func() {
		if _, err := p.rt.StartRun(userRun("competing")); !errors.Is(err, sessiongate.ErrBusy) {
			t.Errorf("competing StartRun() = %v, want ErrBusy", err)
		}
	})
	promptly(t, "competing Commit", func() {
		_, err := p.rt.Commit(context.Background(), func(*sessionruntime.Authoring) error {
			t.Error("competing Commit authored")
			return nil
		})
		if !errors.Is(err, sessiongate.ErrBusy) {
			t.Errorf("competing Commit() = %v, want ErrBusy", err)
		}
	})
}

// requireResponsive checks that the runtime's control plane answers without
// waiting for the held append whose expected head is head.
func requireResponsive(t *testing.T, p *prepared, head history.CommitRef) {
	t.Helper()
	promptly(t, "Snapshot", func() {
		s, err := p.rt.Snapshot()
		if err != nil || s.Head() != head {
			t.Errorf("Snapshot() head = %v, %v; want pre-append head %v", s.Head(), err, head)
		}
	})
	promptly(t, "Subscribe", func() {
		_, sub, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
		if err != nil {
			t.Errorf("Subscribe() = %v", err)
			return
		}
		sub.Close()
	})
	requireRefusesCompetingWork(t, p)
}

func TestStorageWaitControlPlaneStaysResponsive(t *testing.T) {
	for name, tc := range map[string]struct {
		append int32
		end    session.RunEndedReason
	}{
		"request commit":   {appendRequest1, session.RunEndedCancelled},
		"outcome commit":   {appendOutcome1, session.RunEndedCancelled},
		"tool invocation":  {appendInvocation, session.RunEndedCancelled},
		"tool disposition": {appendDisposition, session.RunEndedCancelled},
		// The closeout was authored before Cancel, so it keeps its reason.
		"closeout": {appendCloseout, session.RunEndedCompleted},
	} {
		t.Run(name, func(t *testing.T) {
			inv, _ := turns(oneCall(), textResponse("done"))
			p := newToolRuntime(t, inv, &toolExec{})
			base := p.store.appends.Load()
			b := p.holdAppend(t, tc.append, holdThenWrite)
			run := startRun(t, p.rt, userRun("hello"))
			b.await(t)

			requireResponsive(t, p, p.heldRecord(t, base, tc.append).expected)
			promptly(t, "ActiveRun", func() {
				if active, ok := p.rt.ActiveRun(); !ok || active != run {
					t.Errorf("ActiveRun() = %v, %v; want the held run", active, ok)
				}
			})
			promptly(t, "Status", func() {
				if st := run.Status(); st.State != sessionruntime.RunStateRunning {
					t.Errorf("Status() = %+v, want running", st)
				}
			})
			promptly(t, "Cancel twice", func() {
				// Cancel signals the run but never aborts the in-flight append.
				for range 2 {
					if err := run.Cancel(); err != nil {
						t.Errorf("Cancel() = %v", err)
					}
				}
			})
			promptly(t, "Wait with an ended context", func() {
				if _, err := run.Wait(canceledContext()); !errors.Is(err, context.Canceled) {
					t.Errorf("Wait(canceled) = %v, want context.Canceled", err)
				}
			})
			if got := p.store.appends.Load() - base; got != tc.append {
				t.Fatalf("appends while held = %d, want %d", got, tc.append)
			}

			b.open()
			out := receive(t, waitAsync(context.Background(), run))
			if out.res.EndReason != tc.end {
				t.Fatalf("run = %+v, %v; want %q", out.res, out.err, tc.end)
			}
			requireEnded(t, p.loaded(t, p.sid), out.res.RunID, tc.end)
			requireRunDone(t, p.rt, run)
			mustIdle(t, p.rt)
		})
	}

	t.Run("out-of-band commit", func(t *testing.T) {
		p := newPrepared(t, returning(modelexec.Outcome{Response: textResponse("unused")}), nil)
		base := p.store.appends.Load()
		b := p.holdAppend(t, 1, holdThenWrite)
		done := make(chan error, 1)
		go func() {
			_, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
				return a.ReplaceRootInstructions(rootInstructions("out of band"))
			})
			done <- err
		}()
		b.await(t)

		requireResponsive(t, p, p.heldRecord(t, base, 1).expected)
		promptly(t, "ActiveRun", func() {
			if active, ok := p.rt.ActiveRun(); ok || active != nil {
				t.Errorf("ActiveRun() = %v, %v during an out-of-band commit", active, ok)
			}
		})
		if got := p.store.appends.Load() - base; got != 1 {
			t.Fatalf("appends while held = %d, want 1", got)
		}

		b.open()
		if err := receive(t, done); err != nil {
			t.Fatalf("Commit() = %v", err)
		}
		mustIdle(t, p.rt)
	})
}

func TestStorageWaitCancellationSignalsRunningWorker(t *testing.T) {
	// Two parallel reads. Holding R2's invocation leaves R1 running; holding
	// R1's disposition leaves R2 running. Either signal must reach the running
	// worker before the held append is released.
	for _, hold := range []string{"invocation", "disposition"} {
		for _, signal := range []string{"cancel", "shutdown"} {
			t.Run(hold+"/"+signal, func(t *testing.T) {
				r1Entered, r2Entered, sawCancel := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var cause error
				inv, _ := turns(callsResponse(requested("c1", "read", `{"n":1}`), requested("c2", "read", `{"n":2}`)))
				exec := readExec(func(ctx context.Context, rel uint64) (toolexec.Outcome, error) {
					switch rel {
					case 1:
						close(r1Entered)
						if hold == "disposition" {
							<-r2Entered
							return textOutcome(session.ToolReturnSuccess, "r1"), nil
						}
					case 2:
						close(r2Entered)
					}
					<-ctx.Done()
					// Returning the cause guards against mistaking Shutdown's
					// ErrGroupShuttingDown-matching cause for a closed gate.
					cause = context.Cause(ctx)
					close(sawCancel)
					return toolexec.Outcome{}, cause
				})
				p := newToolRuntime(t, inv, exec)
				n, running := int32(4), r1Entered // R2's invocation
				if hold == "disposition" {
					n, running = 5, r2Entered // R1's disposition
				}
				b := p.holdAppend(t, n, holdThenWrite)
				run := startRun(t, p.rt, userRun("hello"))
				b.await(t)
				waitSignal(t, running, "running worker entry")

				var shut chan error
				if signal == "cancel" {
					promptly(t, "Cancel", func() {
						if err := run.Cancel(); err != nil {
							t.Errorf("Cancel() = %v", err)
						}
					})
				} else {
					shut = make(chan error, 1)
					go func() { shut <- p.rt.Shutdown(context.Background()) }()
				}
				waitSignal(t, sawCancel, "running worker cancellation while the append is held")
				if shut != nil {
					select {
					case err := <-shut:
						t.Fatalf("Shutdown() = %v before the held append resolved", err)
					default:
					}
				}

				b.open()
				out := receive(t, waitAsync(context.Background(), run))
				if shut != nil {
					if err := receive(t, shut); err != nil {
						t.Fatalf("Shutdown() = %v", err)
					}
				}
				shutdown := signal == "shutdown"
				reason, indeterminate, notInvoked, wantErr := session.RunEndedCancelled, session.ToolIndeterminateCancelled, session.ToolNotInvokedCancelled, cancelledErr
				if shutdown {
					reason, indeterminate, notInvoked, wantErr = session.RunEndedInterrupted, session.ToolIndeterminateExecutorLost, session.ToolNotInvokedInterrupted, shutdownErr
				}
				if !wantErr(out.err) || out.res.EndReason != reason || out.res.Stage != sessionruntime.RunStageCompleted || inv.calls.Load() != 1 {
					t.Fatalf("run = %+v, %v", out.res, out.err)
				}
				requireSignalCause(t, cause, shutdown)
				s := p.loaded(t, p.sid)
				calls := requestedCalls(s)[0]
				if hold == "invocation" {
					// The canceled running call is indeterminate, never not
					// invoked; the held call's accepted invocation loses final
					// admission. Both reasons follow the signal, never mixed.
					requireDisposition(t, s, calls[0], indeterminateDisposition(indeterminate))
					if _, ok := invocationOf(s, calls[1]); !ok || exec.executesFor(calls[1]) != 0 {
						t.Fatalf("R2 invocation accepted = %v, executes = %d", ok, exec.executesFor(calls[1]))
					}
					requireDisposition(t, s, calls[1], notInvokedDisposition(notInvoked))
				} else {
					requireDisposition(t, s, calls[0], textOutcome(session.ToolReturnSuccess, "r1"))
					requireDisposition(t, s, calls[1], indeterminateDisposition(indeterminate))
				}
				requireEnded(t, s, out.res.RunID, reason)
			})
		}
	}
}

func TestStorageWaitCollectsSiblingOutcomeWithoutAdvancing(t *testing.T) {
	// [R1, R2] parallel reads then serial M3, then a final text turn. While
	// one append is held, the other read finishes, releases its Admission,
	// and hands off its outcome; nothing dependent may advance.
	for _, hold := range []string{"disposition", "invocation"} {
		for _, resolve := range []string{"unblock", "pause and retry"} {
			t.Run(hold+"/"+resolve, func(t *testing.T) {
				r2Entered := make(chan struct{})
				proceed := newLatch()
				returned := make(chan context.Context, 1)
				inv, _ := turns(
					callsResponse(requested("c1", "read", `{"n":1}`), requested("c2", "read", `{"n":2}`), requested("c3", "write", `{}`)),
					textResponse("done"),
				)
				exec := readExec(func(ctx context.Context, rel uint64) (toolexec.Outcome, error) {
					switch rel {
					case 1:
						if hold == "disposition" {
							<-r2Entered
						} else {
							<-proceed.ch
							returned <- ctx
						}
						return textOutcome(session.ToolReturnSuccess, "r1"), nil
					case 2:
						close(r2Entered)
						if hold == "disposition" {
							<-proceed.ch
							returned <- ctx
						}
						return textOutcome(session.ToolReturnSuccess, "r2"), nil
					}
					return textOutcome(session.ToolReturnSuccess, "m3"), nil
				})
				p := newToolRuntime(t, inv, exec)
				openOnCleanup(t, proceed)
				// R1's disposition follows R2's invocation; R2's invocation
				// follows R1's.
				n, collected := int32(5), 1
				if hold == "invocation" {
					n, collected = 4, 0
				}
				base := p.store.appends.Load()
				b := p.holdAppend(t, n, holdThenWrite)
				run := startRun(t, p.rt, userRun("hello"))
				b.await(t)

				// The sibling finishes and releases its Admission (whose
				// context Release cancels) while the append stays held.
				proceed.open()
				ctx := receive(t, returned)
				waitSignal(t, ctx.Done(), "collected sibling's Admission release")
				if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
					t.Fatalf("admission cause = %v, want Release's context.Canceled", cause)
				}

				calls := requestedCalls(p.snapshot(t))[0]
				requireCollectedOnly := func(desc string) {
					t.Helper()
					var s session.Snapshot
					promptly(t, "Snapshot", func() { s, _ = p.rt.Snapshot() })
					if _, ok := dispositionOf(s, calls[collected]); ok {
						t.Fatalf("%s: Snapshot holds the collected sibling's disposition", desc)
					}
					if exec.preparesFor(calls[2]) != 0 || exec.executesFor(calls[2]) != 0 || inv.calls.Load() != 1 {
						t.Fatalf("%s: M3 prepares %d, executes %d; invokes %d", desc,
							exec.preparesFor(calls[2]), exec.executesFor(calls[2]), inv.calls.Load())
					}
					if hold == "invocation" && exec.executesFor(calls[1]) != 0 {
						t.Fatalf("%s: R2 executed before its invocation was accepted", desc)
					}
				}
				requireCollectedOnly("while held")
				if got := p.store.appends.Load() - base; got != n {
					t.Fatalf("appends while held = %d, want %d", got, n)
				}
				if s := p.snapshot(t); s.Head() != p.heldRecord(t, base, n).expected {
					t.Fatalf("Snapshot head advanced past the held append")
				}

				if resolve == "unblock" {
					b.open()
				} else {
					p.expireCommit(t)
					paused, err := run.Wait(context.Background())
					if !errors.Is(err, session.ErrAcceptanceUnknown) || run.Status().State != sessionruntime.RunStatePaused ||
						paused.ToolCommit.Proposal != p.heldRecord(t, base, n).proposal {
						t.Fatalf("paused = %+v, %v", paused, err)
					}
					requireCollectedOnly("while paused")
					requireRefusesCompetingWork(t, p)
					b.open()
					if err := run.RetryCommit(); err != nil {
						t.Fatalf("RetryCommit() = %v", err)
					}
				}
				out := receive(t, waitAsync(context.Background(), run))
				if out.err != nil || out.res.EndReason != session.RunEndedCompleted || out.res.ModelSteps != 2 || out.res.ToolCalls != 3 || inv.calls.Load() != 2 {
					t.Fatalf("run = %+v, %v (invokes %d)", out.res, out.err, inv.calls.Load())
				}
				if resolve != "unblock" {
					if retried := p.heldRecord(t, base, n+1).proposal; retried != p.heldRecord(t, base, n).proposal {
						t.Fatalf("retry proposal = %v, want held %v", retried, p.heldRecord(t, base, n).proposal)
					}
				}
				s := p.loaded(t, p.sid)
				for i, id := range calls {
					if exec.preparesFor(id) != 1 || exec.executesFor(id) != 1 {
						t.Errorf("call %d prepares %d, executes %d; want 1/1", i+1, exec.preparesFor(id), exec.executesFor(id))
					}
				}
				requireDisposition(t, s, calls[0], textOutcome(session.ToolReturnSuccess, "r1"))
				requireDisposition(t, s, calls[1], textOutcome(session.ToolReturnSuccess, "r2"))
				requireDisposition(t, s, calls[2], textOutcome(session.ToolReturnSuccess, "m3"))
				requireRunDone(t, p.rt, run)
			})
		}
	}
}

func TestStorageWaitTimeoutRetriesExactProposal(t *testing.T) {
	// One-call two-turn run; each commit boundary in turn times out under
	// the injected clock and is retried.
	for name, bd := range map[string]struct {
		append                      int32
		stage                       sessionruntime.RunStage
		proposal                    func(sessionruntime.RunResult) history.CommitRef
		prepares, executes, invokes int32
	}{
		"request commit": {appendRequest1, sessionruntime.RunStageRequestCommit,
			func(r sessionruntime.RunResult) history.CommitRef { return r.RequestCommit.Proposal }, 0, 0, 0},
		"outcome commit": {appendOutcome1, sessionruntime.RunStageOutcomeCommit,
			func(r sessionruntime.RunResult) history.CommitRef { return r.OutcomeCommit.Proposal }, 0, 0, 1},
		"tool invocation": {appendInvocation, sessionruntime.RunStageTools,
			func(r sessionruntime.RunResult) history.CommitRef { return r.ToolCommit.Proposal }, 1, 0, 1},
		"tool disposition": {appendDisposition, sessionruntime.RunStageTools,
			func(r sessionruntime.RunResult) history.CommitRef { return r.ToolCommit.Proposal }, 1, 1, 1},
		"closeout": {appendCloseout, sessionruntime.RunStageCloseout,
			func(r sessionruntime.RunResult) history.CommitRef { return r.CloseoutCommit.Proposal }, 1, 1, 2},
	} {
		for _, mode := range []heldMode{holdThenWrite, writeThenHold} {
			t.Run(name+"/"+mode.String(), func(t *testing.T) {
				inv, _ := turns(oneCall(), textResponse("done"))
				exec := &toolExec{}
				p := newToolRuntime(t, inv, exec)
				base := p.store.appends.Load()
				b := p.holdAppend(t, bd.append, mode)
				run := startRun(t, p.rt, userRun("hello"))
				b.await(t)
				p.expireCommit(t)

				paused, err := run.Wait(context.Background())
				if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != bd.stage ||
					run.Status().State != sessionruntime.RunStatePaused {
					t.Fatalf("paused = %+v, %v", paused, err)
				}
				held := p.heldRecord(t, base, bd.append).proposal
				if got := bd.proposal(paused); got == (history.CommitRef{}) || got != held {
					t.Fatalf("paused proposal = %v, want held %v", got, held)
				}
				requireRefusesCompetingWork(t, p)
				if exec.prepares.Load() != bd.prepares || exec.executes.Load() != bd.executes || inv.calls.Load() != bd.invokes {
					t.Fatalf("while paused: prepares %d, executes %d, invokes %d", exec.prepares.Load(), exec.executes.Load(), inv.calls.Load())
				}

				res, err := retryWait(t, run)
				if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 2 || res.ToolCalls != 1 ||
					exec.prepares.Load() != 1 || exec.executes.Load() != 1 || inv.calls.Load() != 2 {
					t.Fatalf("retried run = %+v, %v (prepares %d, executes %d, invokes %d)", res, err,
						exec.prepares.Load(), exec.executes.Load(), inv.calls.Load())
				}
				// The retry is the very next append and resubmits the same
				// proposal; no other append is authored for the boundary.
				if retried := p.heldRecord(t, base, bd.append+1).proposal; retried != held {
					t.Fatalf("retry proposal = %v, want held %v", retried, held)
				}
				if got := p.store.appends.Load() - base; got != appendCloseout+1 {
					t.Fatalf("appends = %d, want %d", got, appendCloseout+1)
				}
				requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCompleted)
				requireRunDone(t, p.rt, run)
			})
		}
	}
}

func TestStorageWaitCancelLosesFinalAdmission(t *testing.T) {
	// The running-sibling-canceled case is
	// TestStorageWaitCancellationSignalsRunningWorker/invocation/cancel.
	t.Run("model request", func(t *testing.T) {
		inv, _ := turns(twoCalls())
		p := newToolRuntime(t, inv, &toolExec{})
		b := p.holdAppend(t, appendRequest1, holdThenWrite)
		run := startRun(t, p.rt, userRun("hello"))
		b.await(t)
		promptly(t, "Cancel", func() { _ = run.Cancel() })
		b.open()
		out := receive(t, waitAsync(context.Background(), run))
		if !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled ||
			!out.res.RequestCommit.Accepted || inv.calls.Load() != 0 {
			t.Fatalf("run = %+v, %v (invokes %d)", out.res, out.err, inv.calls.Load())
		}
		s := p.loaded(t, p.sid)
		if c := countRecords(s); c.requests != 1 || c.responses != 0 {
			t.Fatalf("records = %+v", c)
		}
		requireEnded(t, s, out.res.RunID, session.RunEndedCancelled)
	})

	t.Run("model response", func(t *testing.T) {
		inv, _ := turns(twoCalls())
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		b := p.holdAppend(t, appendOutcome1, holdThenWrite)
		run := startRun(t, p.rt, userRun("hello"))
		b.await(t)
		promptly(t, "Cancel", func() { _ = run.Cancel() })
		b.open()
		out := receive(t, waitAsync(context.Background(), run))
		if !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled || !out.res.OutcomeCommit.Accepted ||
			inv.calls.Load() != 1 || exec.prepares.Load() != 0 || exec.executes.Load() != 0 {
			t.Fatalf("run = %+v, %v (prepares %d, executes %d)", out.res, out.err, exec.prepares.Load(), exec.executes.Load())
		}
		s := p.loaded(t, p.sid)
		requireResponse(t, s, out.res.RequestID, *twoCalls())
		calls := requestedCalls(s)[0]
		if len(calls) != 2 {
			t.Fatalf("requested calls = %v", calls)
		}
		requireNotInvoked(t, s, calls, session.ToolNotInvokedCancelled)
		requireEnded(t, s, out.res.RunID, session.RunEndedCancelled)
	})

	t.Run("tool invocation after sibling returned", func(t *testing.T) {
		proceed := newLatch()
		returned := make(chan context.Context, 1)
		inv, _ := turns(callsResponse(requested("c1", "read", `{"n":1}`), requested("c2", "read", `{"n":2}`)))
		exec := readExec(func(ctx context.Context, rel uint64) (toolexec.Outcome, error) {
			if rel == 1 {
				<-proceed.ch
				returned <- ctx
				return textOutcome(session.ToolReturnSuccess, "r1"), nil
			}
			return toolexec.Outcome{}, errors.New("R2 must not run")
		})
		p := newToolRuntime(t, inv, exec)
		openOnCleanup(t, proceed)
		b := p.holdAppend(t, 4, holdThenWrite) // R2's invocation
		run := startRun(t, p.rt, userRun("hello"))
		b.await(t)
		proceed.open()
		waitSignal(t, receive(t, returned).Done(), "R1 Admission release")
		promptly(t, "Cancel", func() { _ = run.Cancel() })
		b.open()

		out := receive(t, waitAsync(context.Background(), run))
		if !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
		s := p.loaded(t, p.sid)
		calls := requestedCalls(s)[0]
		// R1 finished before Cancel: its return is preserved, not rolled back.
		requireDisposition(t, s, calls[0], textOutcome(session.ToolReturnSuccess, "r1"))
		if _, ok := invocationOf(s, calls[1]); !ok || exec.executesFor(calls[1]) != 0 {
			t.Fatalf("R2 invocation accepted = %v, executes = %d", ok, exec.executesFor(calls[1]))
		}
		requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
		requireEnded(t, s, out.res.RunID, session.RunEndedCancelled)
	})
}

func TestStorageWaitShutdownBoundsUncooperativeWorker(t *testing.T) {
	r1Entered := make(chan struct{})
	release := newLatch()
	admitted := make(chan context.Context, 1)
	inv, _ := turns(callsResponse(requested("c1", "read", `{"n":1}`), requested("c2", "read", `{"n":2}`)))
	exec := readExec(func(ctx context.Context, rel uint64) (toolexec.Outcome, error) {
		if rel == 1 {
			close(r1Entered)
			admitted <- ctx
			<-release.ch // ignores cancellation
			return textOutcome(session.ToolReturnSuccess, "r1"), nil
		}
		return toolexec.Outcome{}, errors.New("R2 must not run")
	})
	p := newToolRuntime(t, inv, exec)
	openOnCleanup(t, release)
	b := p.holdAppend(t, 4, holdThenWrite) // R2's invocation
	run := startRun(t, p.rt, userRun("hello"))
	b.await(t)
	waitSignal(t, r1Entered, "R1 entry")
	r1Ctx := receive(t, admitted)

	drainCtx, expire := context.WithCancel(context.Background())
	defer expire()
	shut := make(chan error, 1)
	go func() { shut <- p.rt.Shutdown(drainCtx) }()
	waitSignal(t, r1Ctx.Done(), "R1 cancellation while the append is held")
	if drainCtx.Err() != nil {
		t.Fatal("drain expired before R1 was signaled")
	}
	select {
	case err := <-shut:
		t.Fatalf("Shutdown() = %v before its drain expired", err)
	default:
	}

	expire()
	err := receive(t, shut)
	if !errors.Is(err, sessiongate.ErrUnresolvedWork) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown(expired) = %v, want ErrUnresolvedWork and context.Canceled", err)
	}

	// The expired drain canceled the held attempt, leaving acceptance unknown;
	// once the uncooperative worker returns, a further Shutdown drains cleanly.
	if out := receive(t, waitAsync(context.Background(), run)); !errors.Is(out.err, session.ErrAcceptanceUnknown) {
		t.Fatalf("run = %+v, %v; want ErrAcceptanceUnknown", out.res, out.err)
	}
	release.open()
	b.open()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := p.rt.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() after release = %v", err)
	}
}

func TestStorageWaitSiblingFailureStopsHeldInvocation(t *testing.T) {
	// Three parallel reads: R1 fails while R3's invocation is held and R2 runs.
	for _, captureFailed := range []bool{false, true} {
		name := "execute error"
		if captureFailed {
			name = "capture failed"
		}
		t.Run(name, func(t *testing.T) {
			r1Entered, r2Entered, r2Canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			fail := newLatch()
			inv, _ := turns(callsResponse(
				requested("c1", "read", `{"n":1}`),
				requested("c2", "read", `{"n":2}`),
				requested("c3", "read", `{"n":3}`),
			))
			exec := readExec(func(ctx context.Context, rel uint64) (toolexec.Outcome, error) {
				switch rel {
				case 1:
					close(r1Entered)
					<-fail.ch
					if captureFailed {
						return toolexec.Outcome{}, nil
					}
					return toolexec.Outcome{}, errExecute
				case 2:
					close(r2Entered)
					<-ctx.Done()
					close(r2Canceled)
					return toolexec.Outcome{}, ctx.Err()
				}
				return toolexec.Outcome{}, errors.New("R3 must not run")
			})
			p := newToolRuntime(t, inv, exec)
			openOnCleanup(t, fail)
			base := p.store.appends.Load()
			b := p.holdAppend(t, 5, holdThenWrite) // R3's invocation
			run := startRun(t, p.rt, userRun("hello"))
			b.await(t)
			waitSignal(t, r1Entered, "R1 entry")
			waitSignal(t, r2Entered, "R2 entry")
			fail.open()
			waitSignal(t, r2Canceled, "R2 cancellation while R3's invocation is held")

			b.open()
			out := receive(t, waitAsync(context.Background(), run))
			s := p.loaded(t, p.sid)
			calls := requestedCalls(s)[0]
			if exec.executesFor(calls[2]) != 0 {
				t.Fatalf("R3 executed %d times", exec.executesFor(calls[2]))
			}
			if captureFailed {
				if !errors.Is(out.err, toolexec.ErrCaptureFailed) || out.res.EndReason != session.RunEndedCaptureFailed {
					t.Fatalf("run = %+v, %v", out.res, out.err)
				}
				// Only R3's accepted invocation and the bulk closeout follow.
				if got := p.store.appends.Load() - base; got != 6 {
					t.Fatalf("appends = %d, want 6", got)
				}
				if !requireEnded(t, s, out.res.RunID, session.RunEndedCaptureFailed).BulkToolCloseout() {
					t.Fatal("capture-failed closeout is not bulk")
				}
				return
			}
			if !errors.Is(out.err, errExecute) || errors.Is(out.err, context.Canceled) || out.res.EndReason != session.RunEndedError {
				t.Fatalf("run = %+v, %v; want primary errExecute", out.res, out.err)
			}
			requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateOther))
			requireDisposition(t, s, calls[1], indeterminateDisposition(session.ToolIndeterminateCancelled))
			requireDisposition(t, s, calls[2], notInvokedDisposition(session.ToolNotInvokedOther))
			requireEnded(t, s, out.res.RunID, session.RunEndedError)
		})
	}
}
