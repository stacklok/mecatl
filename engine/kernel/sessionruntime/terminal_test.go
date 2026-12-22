package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// terminalResponse returns a one-text response with the given terminal class
// and n requested calls.
func terminalResponse(class session.ResponseTerminalClass, n int) *session.ModelResponse {
	resp := textResponse("answer")
	resp.Terminal = class
	for i := range n {
		resp.Items = append(resp.Items, session.ResponseItem{Call: &session.RequestedCall{
			ProviderCallID: fmt.Sprintf("call-%d", i+1), Name: "read", Arguments: []byte(`{}`),
		}})
	}
	return resp
}

// terminalEnding is the run ending each non-normal class maps to.
var terminalEnding = map[session.ResponseTerminalClass]session.RunEndedReason{
	session.ResponseTerminalLimit:     session.RunEndedLimit,
	session.ResponseTerminalRefusal:   session.RunEndedRefusal,
	session.ResponseTerminalError:     session.RunEndedError,
	session.ResponseTerminalCancelled: session.RunEndedInterrupted,
	session.ResponseTerminalOther:     session.RunEndedError,
}

// requireBulkNotInvoked checks that every call of the first response is
// settled by the bulk closeout alone: no invocation and no disposition record.
func requireBulkNotInvoked(t *testing.T, s session.Snapshot, n int) {
	t.Helper()
	calls := requestedCalls(s)[0]
	if len(calls) != n {
		t.Fatalf("requested calls = %d, want %d", len(calls), n)
	}
	for _, c := range calls {
		if _, ok := dispositionOf(s, c); ok || settlementOf(t, s, c) != session.ToolSettlementNotInvoked {
			t.Fatalf("call %v was not bulk-settled as not invoked", c)
		}
		requireUninvoked(t, s, c)
	}
}

func TestTerminalResponseMatrix(t *testing.T) {
	classes := []session.ResponseTerminalClass{
		session.ResponseTerminalNormal, session.ResponseTerminalLimit, session.ResponseTerminalRefusal,
		session.ResponseTerminalError, session.ResponseTerminalCancelled, session.ResponseTerminalOther,
	}
	for _, class := range classes {
		for _, n := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/%d calls", class, n), func(t *testing.T) {
				inv, _ := turns(terminalResponse(class, n), textResponse("unused"))
				exec := &toolExec{}
				p := newToolRuntime(t, inv, exec)
				res, err := runWait(p.rt, userRun("hello"))
				if err != nil || res.Stage != sessionruntime.RunStageCompleted || !res.CloseoutCommit.Accepted {
					t.Fatalf("run = %+v, %v", res, err)
				}
				s := p.loaded(t, p.sid)
				if class == session.ResponseTerminalNormal {
					if n == 0 {
						if res.EndReason != session.RunEndedCompleted || res.ResponseTerminal != class || res.ModelSteps != 1 || inv.calls.Load() != 1 {
							t.Fatalf("run = %+v", res)
						}
						if requireEnded(t, s, res.RunID, session.RunEndedCompleted).BulkToolCloseout() {
							t.Fatal("completed run closed in bulk")
						}
						return
					}
					// A normal response still executes its tools and continues.
					if res.EndReason != session.RunEndedCompleted || res.ToolCalls != n || res.ModelSteps != 2 ||
						exec.executes.Load() != int32(n) || inv.calls.Load() != 2 {
						t.Fatalf("run = %+v, executes = %d", res, exec.executes.Load())
					}
					requireEnded(t, s, res.RunID, session.RunEndedCompleted)
					return
				}
				want := terminalEnding[class]
				if res.EndReason != want || res.ResponseTerminal != class || res.ToolCalls != 0 || res.ModelSteps != 1 ||
					len(res.RequestedCalls) != n || inv.calls.Load() != 1 || exec.prepares.Load() != 0 || exec.executes.Load() != 0 {
					t.Fatalf("run = %+v, prepares = %d, executes = %d", res, exec.prepares.Load(), exec.executes.Load())
				}
				end := requireEnded(t, s, res.RunID, want)
				if end.BulkToolCloseout() != (n > 0) {
					t.Fatalf("BulkToolCloseout = %v with %d calls", end.BulkToolCloseout(), n)
				}
				if lastResponse(t, s).Terminal() != class {
					t.Fatalf("accepted terminal = %q", lastResponse(t, s).Terminal())
				}
				if n > 0 {
					requireBulkNotInvoked(t, s, n)
				}
				if c := countRecords(s); c.dispositions != 0 || c.ended != 1 {
					t.Fatalf("records = %+v", c)
				}
				// The reloaded and live snapshots agree, and the runtime is idle.
				if live := p.snapshot(t); live.Head() != s.Head() {
					t.Fatal("live and reloaded heads differ")
				}
				mustIdle(t, p.rt)
			})
		}
	}
}

func TestTerminalResponseBeatsMaxModelSteps(t *testing.T) {
	inv, _ := turns(oneCall(), terminalResponse(session.ResponseTerminalRefusal, 2), textResponse("unused"))
	exec := &toolExec{}
	p := newToolRuntime(t, inv, exec)
	in := userRun("hello")
	in.MaxModelSteps = 2
	res, err := runWait(p.rt, in)
	if err != nil || res.EndReason != session.RunEndedRefusal || res.ResponseTerminal != session.ResponseTerminalRefusal ||
		res.ModelSteps != 2 || res.ToolCalls != 1 || len(res.RequestedCalls) != 2 || inv.calls.Load() != 2 ||
		exec.executes.Load() != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	if end := requireEnded(t, s, res.RunID, session.RunEndedRefusal); !end.BulkToolCloseout() {
		t.Fatal("refusal with calls is not a bulk closeout")
	}
	for _, c := range requestedCalls(s)[1] {
		if _, ok := dispositionOf(s, c); ok || settlementOf(t, s, c) != session.ToolSettlementNotInvoked {
			t.Fatalf("call %v was not bulk-settled as not invoked", c)
		}
	}
}

func TestTerminalResponseLocalCancelWins(t *testing.T) {
	inv, _ := turns(terminalResponse(session.ResponseTerminalRefusal, 2), textResponse("unused"))
	exec := &toolExec{}
	p := newToolRuntime(t, inv, exec)
	p.store.setHook(onAppends(map[int32]appendHook{appendOutcome1: afterAppend(cancelActive(t, p))}))
	res, err := runWait(p.rt, userRun("hello"))
	if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled ||
		res.ResponseTerminal != session.ResponseTerminalRefusal || res.ToolCalls != 0 || exec.prepares.Load() != 0 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	if end := requireEnded(t, s, res.RunID, session.RunEndedCancelled); end.BulkToolCloseout() {
		t.Fatal("cancellation closeout is bulk, want explicit dispositions")
	}
	requireNotInvoked(t, s, res.RequestedCalls, session.ToolNotInvokedCancelled)
	if len(res.RequestedCalls) != 2 {
		t.Fatalf("requested calls = %d", len(res.RequestedCalls))
	}
}

// TestTerminalCancelledResponseLocalSignal pins how a provider-reported
// cancelled response combines with a local signal raised during Invoke: the
// local signal decides the ending (without it, TestTerminalResponseMatrix
// expects RunEndedInterrupted with a nil error and a bulk closeout).
func TestTerminalCancelledResponseLocalSignal(t *testing.T) {
	for name, tc := range map[string]struct {
		shutdown   bool
		reason     session.RunEndedReason
		notInvoked session.ToolNotInvokedReason
		wantErr    func(error) bool
	}{
		"cancel":   {reason: session.RunEndedCancelled, notInvoked: session.ToolNotInvokedCancelled, wantErr: cancelledErr},
		"shutdown": {shutdown: true, reason: session.RunEndedInterrupted, notInvoked: session.ToolNotInvokedInterrupted, wantErr: shutdownErr},
	} {
		t.Run(name, func(t *testing.T) {
			var p *prepared
			shut := make(chan error, 1)
			inv := &invoker{fn: func(ctx context.Context, _ modelrequest.Request) (modelexec.Outcome, error) {
				if tc.shutdown {
					go func() { shut <- p.rt.Shutdown(context.Background()) }()
				} else {
					cancelActive(t, p)()
				}
				<-ctx.Done()
				return modelexec.Outcome{Response: terminalResponse(session.ResponseTerminalCancelled, 2)}, nil
			}}
			exec := &toolExec{}
			p = newToolRuntime(t, inv, exec)
			res, err := runWait(p.rt, userRun("hello"))
			if !tc.wantErr(err) || res.EndReason != tc.reason || res.Stage != sessionruntime.RunStageCompleted ||
				res.ResponseTerminal != session.ResponseTerminalCancelled || len(res.RequestedCalls) != 2 || exec.prepares.Load() != 0 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			s := p.loaded(t, p.sid)
			if end := requireEnded(t, s, res.RunID, tc.reason); end.BulkToolCloseout() {
				t.Fatal("local signal closeout is bulk, want explicit dispositions")
			}
			requireNotInvoked(t, s, res.RequestedCalls, tc.notInvoked)
			if tc.shutdown {
				if err := receive(t, shut); err != nil {
					t.Fatalf("Shutdown() = %v", err)
				}
			}
		})
	}
}

func TestTerminalBulkCloseoutSoftLimitFallsBackToLimit(t *testing.T) {
	for _, class := range []session.ResponseTerminalClass{
		session.ResponseTerminalRefusal, session.ResponseTerminalError, session.ResponseTerminalCancelled,
	} {
		t.Run(string(class), func(t *testing.T) {
			inv := returning(modelexec.Outcome{Response: terminalResponse(class, 2)})
			exec := &toolExec{}
			// Three setup records, four request records, and the response reach
			// SoftMaxRetainedRecords, leaving only the reserved minimal ending.
			p := newPrepared(t, inv, func(c *sessionruntime.Config) {
				c.ToolExecutor = exec
				c.Session.Policy.SoftMaxRetainedRecords = 8
			})
			beforeAppends := p.store.appends.Load()
			res, err := runWait(p.rt, userRun("hello"))
			if !errors.Is(err, codec.ErrLimitExceeded) || res.Stage != sessionruntime.RunStageCompleted ||
				res.EndReason != session.RunEndedLimit || res.ResponseTerminal != class ||
				!res.OutcomeCommit.Accepted || !res.CloseoutCommit.Accepted || exec.prepares.Load() != 0 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			// Request, outcome, and the fallback closeout; the rejected bulk ending appended nothing.
			if got := p.store.appends.Load() - beforeAppends; got != 3 {
				t.Fatalf("appends = %d, want 3", got)
			}
			s := p.loaded(t, p.sid)
			if end := requireEnded(t, s, res.RunID, session.RunEndedLimit); !end.BulkToolCloseout() {
				t.Fatal("fallback is not a bulk closeout")
			}
			requireBulkNotInvoked(t, s, 2)
			// The tight limit also refuses mustIdle's authoring commit.
			if active, ok := p.rt.ActiveRun(); ok {
				t.Fatalf("ActiveRun() = %v", active)
			}
		})
	}
}

func TestTerminalBulkCloseoutUnknownRetriesOnlyCloseout(t *testing.T) {
	for _, class := range []session.ResponseTerminalClass{session.ResponseTerminalRefusal, session.ResponseTerminalError} {
		t.Run(string(class), func(t *testing.T) {
			var p *prepared
			inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
				p.store.setHook(nth(2, failAppend)) // the outcome commits; its closeout is uncertain
				return modelexec.Outcome{Response: terminalResponse(class, 2)}, nil
			}}
			exec := &toolExec{}
			p = newToolRuntime(t, inv, exec)
			run := startRun(t, p.rt, userRun("hello"))
			paused, err := run.Wait(context.Background())
			if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageCloseout ||
				!paused.OutcomeCommit.Accepted || paused.CloseoutCommit.Proposal == (history.CommitRef{}) ||
				paused.EndReason != "" || paused.ResponseTerminal != class {
				t.Fatalf("Wait() = %+v, %v", paused, err)
			}
			appends := p.store.appends.Load()
			p.store.setHook(nil)
			res, err := retryWait(t, run)
			if err != nil || res.EndReason != terminalEnding[class] || res.ResponseTerminal != class ||
				res.Stage != sessionruntime.RunStageCompleted || res.CloseoutCommit.Proposal != paused.CloseoutCommit.Proposal ||
				p.store.appends.Load() != appends+1 || inv.calls.Load() != 1 || exec.prepares.Load() != 0 {
				t.Fatalf("retried run = %+v, %v", res, err)
			}
			s := p.loaded(t, p.sid)
			if end := requireEnded(t, s, res.RunID, terminalEnding[class]); !end.BulkToolCloseout() {
				t.Fatal("retried ending is not a bulk closeout")
			}
			requireBulkNotInvoked(t, s, 2)
			requireRunDone(t, p.rt, run)
		})
	}
}

func TestTerminalResponseTracksLatestTurn(t *testing.T) {
	t.Run("later failure clears it", func(t *testing.T) {
		var n atomic.Int32
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			if n.Add(1) == 1 {
				return modelexec.Outcome{Response: oneCall()}, nil
			}
			return modelexec.Outcome{Failure: failure()}, nil
		}}
		p := newToolRuntime(t, inv, &toolExec{})
		res, err := runWait(p.rt, userRun("hello"))
		if err != nil || res.OutcomeKind != modelexec.OutcomeFailure || res.EndReason != session.RunEndedError ||
			res.ResponseTerminal != "" || res.ModelSteps != 2 || res.ToolCalls != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
	})
	t.Run("later non-normal response replaces it", func(t *testing.T) {
		inv, _ := turns(oneCall(), terminalResponse(session.ResponseTerminalLimit, 1))
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if err != nil || res.EndReason != session.RunEndedLimit || res.ResponseTerminal != session.ResponseTerminalLimit ||
			res.ModelSteps != 2 || res.ToolCalls != 1 || exec.executes.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		if end := requireEnded(t, s, res.RunID, session.RunEndedLimit); !end.BulkToolCloseout() {
			t.Fatal("turn 2 call was not bulk-closed")
		}
	})
}
