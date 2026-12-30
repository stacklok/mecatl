package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func testCatalog(names ...string) session.ToolCatalog {
	tools := make([]session.ToolDefinition, len(names))
	for i, name := range names {
		tools[i] = session.ToolDefinition{
			Name:           name,
			Description:    "tool " + name,
			ArgumentSchema: []byte(`{"type":"object"}`),
		}
	}
	return session.ToolCatalog{Tools: tools}
}

func testUserInstructions(text string) session.UserInstructions {
	return session.UserInstructions{Blocks: []session.InstructionBlock{{
		Key:    "test/user",
		Parts:  []session.ContentPart{{Text: new(text)}},
		Source: session.ContentSource{Description: "test", WorkspaceFile: &session.WorkspaceFileSource{Path: "USER.md"}},
	}}}
}

func requestToolNames(req modelrequest.Request) []string {
	var names []string
	for _, td := range req.Tools().All() {
		names = append(names, td.Name())
	}
	return names
}

func blockingPrepare(targetTurn int, gate *barrier, cause *atomic.Pointer[error]) sessionruntime.TurnPreparer {
	return func(ctx context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
		if in.Turn != targetTurn {
			return nil, nil
		}
		close(gate.entered)
		<-ctx.Done()
		c := context.Cause(ctx)
		cause.Store(&c)
		return nil, ctx.Err()
	}
}

func TestPrepareTurnTurn1AtomicAuthoring(t *testing.T) {
	t.Parallel()
	inv, reqs := turns(textResponse("done"))
	var (
		mu       sync.Mutex
		observed []sessionruntime.TurnPrepareInput
	)
	p := newPrepared(t, inv, func(c *sessionruntime.Config) {
		c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
			mu.Lock()
			observed = append(observed, in)
			mu.Unlock()
			return func(a *sessionruntime.Authoring) error {
				if err := a.ReplaceToolCatalog(testCatalog("alpha", "beta")); err != nil {
					return err
				}
				return a.ReplaceUserInstructions(testUserInstructions("prefer concise answers"))
			}, nil
		}
	})
	preSnap := p.snapshot(t)
	appendsBefore := p.store.appends.Load()

	res, err := runWait(p.rt, userRun("hello"))
	if err != nil {
		t.Fatalf("runWait() = %v", err)
	}
	if res.EndReason != session.RunEndedCompleted || res.Turns != 1 {
		t.Fatalf("res = %+v; want completed turn 1", res)
	}
	// RequestCommit (atomic StartRun + inputs + ReplaceToolCatalog +
	// ReplaceUserInstructions + ModelRequest), OutcomeCommit, CloseoutCommit = 3 appends.
	if got := p.store.appends.Load() - appendsBefore; got != 3 {
		t.Fatalf("appends = %d; want 3 (one atomic Turn 1 request commit)", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 1 {
		t.Fatalf("PrepareTurn calls = %d; want 1", len(observed))
	}
	in := observed[0]
	if in.Turn != 1 || in.RunID != (session.RunID{}) || in.Snapshot.Head() != preSnap.Head() || in.Limits != p.config().Session.Policy.PayloadLimits {
		t.Fatalf("TurnPrepareInput = %+v; want turn=1 zero RunID head=%v", in, preSnap.Head())
	}

	allReqs := reqs.all()
	if len(allReqs) != 1 {
		t.Fatalf("requests = %d; want 1", len(allReqs))
	}
	if got := requestToolNames(allReqs[0]); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("request Tools = %v; want [alpha beta]", got)
	}
	if allReqs[0].UserInstructions().Len() != 1 {
		t.Fatalf("request UserInstructions len = %d; want 1", allReqs[0].UserInstructions().Len())
	}
	// Verify record ordering inside Turn 1's atomic commit:
	// StartRun < EffectiveInput < ToolCatalog < ModelRequest.
	var startPos, effPos, catPos, reqPos int
	pos := 0
	for rec := range p.snapshot(t).Records() {
		pos++
		if _, ok := rec.RunStarted(); ok {
			startPos = pos
		} else if _, ok := rec.EffectiveInput(); ok {
			effPos = pos
		} else if _, ok := rec.ToolCatalog(); ok {
			catPos = pos
		} else if _, ok := rec.ModelRequest(); ok {
			reqPos = pos
		}
	}
	if startPos <= 0 || startPos >= effPos || effPos >= catPos || catPos >= reqPos {
		t.Fatalf("record order = (start=%d eff=%d cat=%d req=%d); want start < eff < cat < req",
			startPos, effPos, catPos, reqPos)
	}
}

func TestPrepareTurnBetweenTurnsAndColdLoad(t *testing.T) {
	t.Parallel()
	inv, reqs := turns(oneCall(), textResponse("all done"))
	var (
		mu       sync.Mutex
		observed []sessionruntime.TurnPrepareInput
	)
	p := newPrepared(t, inv, func(c *sessionruntime.Config) {
		c.ToolExecutor = &toolExec{}
		c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
			mu.Lock()
			observed = append(observed, in)
			mu.Unlock()
			switch in.Turn {
			case 1:
				return func(a *sessionruntime.Authoring) error {
					return a.ReplaceToolCatalog(testCatalog("read"))
				}, nil
			case 2:
				return func(a *sessionruntime.Authoring) error {
					return a.ReplaceToolCatalog(testCatalog("read", "search"))
				}, nil
			default:
				return nil, fmt.Errorf("unexpected turn %d", in.Turn)
			}
		}
	})

	res, err := runWait(p.rt, userRun("find and read"))
	if err != nil {
		t.Fatalf("runWait() = %v", err)
	}
	if res.EndReason != session.RunEndedCompleted || res.Turns != 2 || res.ToolCalls != 1 {
		t.Fatalf("res = %+v; want completed 2 turns 1 tool call", res)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 2 {
		t.Fatalf("PrepareTurn calls = %d; want 2", len(observed))
	}
	if observed[0].Turn != 1 || observed[0].RunID != (session.RunID{}) {
		t.Fatalf("turn 1 input = %+v", observed[0])
	}
	if observed[1].Turn != 2 || observed[1].RunID != res.RunID {
		t.Fatalf("turn 2 input = %+v; want turn=2 runID=%v", observed[1], res.RunID)
	}
	// Turn 2's Snapshot must include Turn 1's ModelResponse and settled ToolDisposition.
	var sawResp, sawDisp bool
	for rec := range observed[1].Snapshot.Records() {
		if _, ok := rec.ModelResponse(); ok {
			sawResp = true
		}
		if _, ok := rec.ToolDisposition(); ok {
			sawDisp = true
		}
	}
	if !sawResp || !sawDisp {
		t.Fatalf("turn 2 snapshot missing prior turn state: sawResp=%t sawDisp=%t", sawResp, sawDisp)
	}

	allReqs := reqs.all()
	if len(allReqs) != 2 {
		t.Fatalf("requests = %d; want 2", len(allReqs))
	}
	if got := requestToolNames(allReqs[0]); !slices.Equal(got, []string{"read"}) {
		t.Fatalf("turn 1 Tools = %v; want [read]", got)
	}
	if got := requestToolNames(allReqs[1]); !slices.Equal(got, []string{"read", "search"}) {
		t.Fatalf("turn 2 Tools = %v; want [read search]", got)
	}

	// Cold Load + modelrequest.Reconstruct must reproduce both turns' catalogs.
	cold := p.loaded(t, p.sid)
	mrIDs := modelRequestIDs(cold)
	if len(mrIDs) != 2 {
		t.Fatalf("cold model requests = %d; want 2", len(mrIDs))
	}
	limits := p.config().Session.Policy.PayloadLimits
	r1, err := modelrequest.Reconstruct(cold, mrIDs[0], limits)
	if err != nil {
		t.Fatalf("Reconstruct(turn 1) = %v", err)
	}
	r2, err := modelrequest.Reconstruct(cold, mrIDs[1], limits)
	if err != nil {
		t.Fatalf("Reconstruct(turn 2) = %v", err)
	}
	if got := requestToolNames(r1); !slices.Equal(got, []string{"read"}) {
		t.Fatalf("reconstructed turn 1 Tools = %v; want [read]", got)
	}
	if got := requestToolNames(r2); !slices.Equal(got, []string{"read", "search"}) {
		t.Fatalf("reconstructed turn 2 Tools = %v; want [read search]", got)
	}
}

func TestPrepareTurnNoopMatchesNilPrepareTurn(t *testing.T) {
	t.Parallel()
	runOnce := func(withNoop bool) (appends int32, records int) {
		inv, _ := turns(oneCall(), textResponse("done"))
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			if withNoop {
				c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					return nil, nil
				}
			}
		})
		before := p.store.appends.Load()
		res, err := runWait(p.rt, userRun("hi"))
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("runWait(noop=%t) = %+v, %v", withNoop, res, err)
		}
		return p.store.appends.Load() - before, p.snapshot(t).RecordCount()
	}

	nilAppends, nilRecords := runOnce(false)
	noopAppends, noopRecords := runOnce(true)
	if noopAppends != nilAppends || noopRecords != nilRecords {
		t.Fatalf("noop=(%d appends, %d records) != nil=(%d appends, %d records)",
			noopAppends, noopRecords, nilAppends, nilRecords)
	}
}

func TestPrepareTurnPauseRetryCommitIdempotency(t *testing.T) {
	t.Parallel()
	t.Run("turn 1 request commit pause", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			hook appendHook
		}{
			{"lost ack (persisted)", lostAckAppend},
			{"failed append (re-appended)", failAppend},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				inv, reqs := turns(textResponse("ok"))
				var prepareCalls, authorCalls atomic.Int32
				p := newPrepared(t, inv, func(c *sessionruntime.Config) {
					c.PrepareTurn = func(_ context.Context, _ sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
						prepareCalls.Add(1)
						return func(a *sessionruntime.Authoring) error {
							authorCalls.Add(1)
							return a.ReplaceToolCatalog(testCatalog("t1"))
						}, nil
					}
				})
				p.store.setHook(nth(1, tc.hook))

				run := startRun(t, p.rt, userRun("hello"))
				res, err := run.Wait(context.Background())
				if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != sessionruntime.RunStageRequestCommit {
					t.Fatalf("paused = %+v, %v; want ErrAcceptanceUnknown at RequestCommit", res, err)
				}
				p.store.setHook(nil)
				res, err = retryWait(t, run)
				if err != nil || res.EndReason != session.RunEndedCompleted {
					t.Fatalf("resumed = %+v, %v", res, err)
				}
				if prepareCalls.Load() != 1 || authorCalls.Load() != 1 {
					t.Fatalf("calls: prepare=%d author=%d; want 1, 1", prepareCalls.Load(), authorCalls.Load())
				}
				if got := requestToolNames(reqs.all()[0]); !slices.Equal(got, []string{"t1"}) {
					t.Fatalf("Tools = %v; want [t1]", got)
				}
			})
		}
	})

	t.Run("turn 2 request commit pause", func(t *testing.T) {
		t.Parallel()
		inv, reqs := turns(oneCall(), textResponse("ok"))
		var t1Prep, t2Prep, t2Author atomic.Int32
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				if in.Turn == 1 {
					t1Prep.Add(1)
					return nil, nil
				}
				t2Prep.Add(1)
				return func(a *sessionruntime.Authoring) error {
					t2Author.Add(1)
					return a.ReplaceToolCatalog(testCatalog("t2"))
				}, nil
			}
		})
		// Appends: 1=T1 req, 2=T1 outcome, 3=tool invocation, 4=tool disp, 5=T2 req.
		p.store.setHook(nth(5, lostAckAppend))

		run := startRun(t, p.rt, userRun("hello"))
		res, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != sessionruntime.RunStageRequestCommit {
			t.Fatalf("paused = %+v, %v; want ErrAcceptanceUnknown at RequestCommit", res, err)
		}
		p.store.setHook(nil)
		res, err = retryWait(t, run)
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("resumed = %+v, %v", res, err)
		}
		if t1Prep.Load() != 1 || t2Prep.Load() != 1 || t2Author.Load() != 1 {
			t.Fatalf("calls: t1Prep=%d t2Prep=%d t2Author=%d; want 1, 1, 1",
				t1Prep.Load(), t2Prep.Load(), t2Author.Load())
		}
		if got := requestToolNames(reqs.all()[1]); !slices.Equal(got, []string{"t2"}) {
			t.Fatalf("turn 2 Tools = %v; want [t2]", got)
		}
	})

	t.Run("paused tool batch resumes into turn 2 prepare", func(t *testing.T) {
		t.Parallel()
		inv, reqs := turns(oneCall(), textResponse("ok"))
		var t2Prep atomic.Int32
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				if in.Turn == 2 {
					t2Prep.Add(1)
					return func(a *sessionruntime.Authoring) error {
						return a.ReplaceToolCatalog(testCatalog("after-tool-retry"))
					}, nil
				}
				return nil, nil
			}
		})
		// Append 4 is the tool disposition commit.
		p.store.setHook(nth(4, lostAckAppend))

		run := startRun(t, p.rt, userRun("hello"))
		res, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != sessionruntime.RunStageTools {
			t.Fatalf("paused = %+v, %v; want ErrAcceptanceUnknown at Tools", res, err)
		}
		if t2Prep.Load() != 0 {
			t.Fatalf("t2Prep called %d times before tool batch settled", t2Prep.Load())
		}
		p.store.setHook(nil)
		res, err = retryWait(t, run)
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("resumed = %+v, %v", res, err)
		}
		if t2Prep.Load() != 1 {
			t.Fatalf("t2Prep = %d; want 1", t2Prep.Load())
		}
		if got := requestToolNames(reqs.all()[1]); !slices.Equal(got, []string{"after-tool-retry"}) {
			t.Fatalf("turn 2 Tools = %v; want [after-tool-retry]", got)
		}
	})
}

func TestPrepareTurnErrorsAndLimits(t *testing.T) {
	t.Parallel()
	errPrepBoom := errors.New("prepare turn failed")
	errAuthorBoom := errors.New("author closure failed")

	t.Run("turn 1 prepare error commits nothing", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			prepErr error
		}{
			{"domain error", errPrepBoom},
			{"limit exceeded", fmt.Errorf("too large: %w", codec.ErrLimitExceeded)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				inv := returning(modelexec.Outcome{Response: textResponse("unused")})
				var authorCalled atomic.Bool
				p := newPrepared(t, inv, func(c *sessionruntime.Config) {
					c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
						// Returning a non-nil closure alongside an error must
						// still fail without executing the closure.
						return func(*sessionruntime.Authoring) error {
							authorCalled.Store(true)
							return nil
						}, tc.prepErr
					}
				})
				before := p.store.appends.Load()
				res, err := runWait(p.rt, userRun("hello"))
				if !errors.Is(err, tc.prepErr) {
					t.Fatalf("err = %v; want %v", err, tc.prepErr)
				}
				if res.Stage != sessionruntime.RunStageInitial || res.RunID != (session.RunID{}) || res.UserInputID != (session.UserInputID{}) {
					t.Fatalf("res = %+v; want StageInitial with zero IDs", res)
				}
				if authorCalled.Load() || p.store.appends.Load() != before || inv.calls.Load() != 0 {
					t.Fatalf("authorCalled=%t appends=%d (before %d), inv=%d; want no writes or invoke",
						authorCalled.Load(), p.store.appends.Load(), before, inv.calls.Load())
				}
				if p.snapshot(t).ActiveRun() != (session.RunID{}) {
					t.Fatalf("unexpected active run in snapshot")
				}
				mustIdle(t, p.rt)
			})
		}
	})

	t.Run("turn 2 prepare errors close out run", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name       string
			prepErr    error
			wantReason session.RunEndedReason
		}{
			{"domain error", errPrepBoom, session.RunEndedError},
			{"limit exceeded", fmt.Errorf("catalog too big: %w", codec.ErrLimitExceeded), session.RunEndedLimit},
			// Sibling resource returning ErrGroupShuttingDown while this runtime's
			// gate is open must still close out as RunEndedError.
			{"sibling shutting down", fmt.Errorf("sibling: %w", resourcegroup.ErrGroupShuttingDown), session.RunEndedError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				inv, _ := turns(oneCall(), textResponse("unused"))
				p := newPrepared(t, inv, func(c *sessionruntime.Config) {
					c.ToolExecutor = &toolExec{}
					c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
						if in.Turn == 2 {
							return nil, tc.prepErr
						}
						return nil, nil
					}
				})
				res, err := runWait(p.rt, userRun("hello"))
				if !errors.Is(err, tc.prepErr) || res.EndReason != tc.wantReason {
					t.Fatalf("run = %+v, %v; want reason=%q err=%v", res, err, tc.wantReason, tc.prepErr)
				}
				requireEnded(t, p.snapshot(t), res.RunID, tc.wantReason)
				mustIdle(t, p.rt)
			})
		}
	})

	t.Run("turn 1 author closure error commits nothing", func(t *testing.T) {
		t.Parallel()
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				return func(*sessionruntime.Authoring) error { return errAuthorBoom }, nil
			}
		})
		before := p.store.appends.Load()
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, errAuthorBoom) {
			t.Fatalf("err = %v; want %v", err, errAuthorBoom)
		}
		if res.Stage != sessionruntime.RunStageRequestCommit || res.RunID != (session.RunID{}) || res.UserInputID != (session.UserInputID{}) {
			t.Fatalf("res = %+v; want StageRequestCommit with zero IDs", res)
		}
		if p.store.appends.Load() != before || inv.calls.Load() != 0 {
			t.Fatalf("appends=%d (before %d), inv=%d; want zero storage I/O", p.store.appends.Load(), before, inv.calls.Load())
		}
		mustIdle(t, p.rt)
	})

	t.Run("turn 2 author closure error closes out cleanly", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name       string
			authorErr  error
			wantReason session.RunEndedReason
		}{
			{"domain error", errAuthorBoom, session.RunEndedError},
			{"limit exceeded", fmt.Errorf("limit: %w", codec.ErrLimitExceeded), session.RunEndedLimit},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				inv, _ := turns(oneCall(), textResponse("unused"))
				p := newPrepared(t, inv, func(c *sessionruntime.Config) {
					c.ToolExecutor = &toolExec{}
					c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
						if in.Turn == 2 {
							return func(*sessionruntime.Authoring) error { return tc.authorErr }, nil
						}
						return nil, nil
					}
				})
				before := p.store.appends.Load()
				res, err := runWait(p.rt, userRun("hello"))
				if !errors.Is(err, tc.authorErr) || res.EndReason != tc.wantReason {
					t.Fatalf("run = %+v, %v; want reason=%q err=%v", res, err, tc.wantReason, tc.authorErr)
				}
				// 1=T1 req, 2=T1 outcome, 3=tool inv, 4=tool disp, 5=closeout (no T2 req append).
				if got := p.store.appends.Load() - before; got != 5 {
					t.Fatalf("appends = %d; want 5 (T2 request batch discarded without storage I/O)", got)
				}
				requireEnded(t, p.snapshot(t), res.RunID, tc.wantReason)
				mustIdle(t, p.rt)
			})
		}
	})
}

func TestPrepareTurnLifecycleCancellationShutdownReloadAndLeaseLoss(t *testing.T) {
	t.Parallel()

	t.Run("StartRun is non-blocking and SettlementTimeout does not bound PrepareTurn", func(t *testing.T) {
		t.Parallel()
		inv, _ := turns(textResponse("ok"))
		gate := newBarrier(t)
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				close(gate.entered)
				<-gate.release
				return nil, nil
			}
		})
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		if active, ok := p.rt.ActiveRun(); !ok || active != run {
			t.Fatalf("ActiveRun() = (%v, %t); want (%v, true)", active, ok, run)
		}
		if _, err := p.rt.StartRun(userRun("concurrent")); !errors.Is(err, sessiongate.ErrBusy) {
			t.Fatalf("concurrent StartRun() = %v; want ErrBusy", err)
		}
		// Advancing the runtime clock well past SettlementTimeout must not
		// abandon or fail PrepareTurn.
		p.h.commitClock.Advance(10 * settlementTimeout)
		gate.open()
		res, err := run.Wait(context.Background())
		if err != nil || errors.Is(err, sessionruntime.ErrSettlementTimeout) || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("Wait() = %+v, %v", res, err)
		}
	})

	t.Run("ReloadRequired skips PrepareTurn", func(t *testing.T) {
		t.Parallel()
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		var prepCalls atomic.Int32
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				prepCalls.Add(1)
				return nil, nil
			}
		})
		p.commitBehind(t, p.sid)
		if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
			return a.ReplaceRootInstructions(rootInstructions("stale"))
		}); !errors.Is(err, session.ErrConflict) {
			t.Fatalf("setup Commit() = %v; want ErrConflict", err)
		}

		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, session.ErrReloadRequired) || !res.ReloadRequired || res.Stage != sessionruntime.RunStageInitial {
			t.Fatalf("run = %+v, %v; want ErrReloadRequired + ReloadRequired at Initial", res, err)
		}
		if prepCalls.Load() != 0 {
			t.Fatalf("PrepareTurn calls = %d; want 0 when ReloadRequired", prepCalls.Load())
		}
	})

	t.Run("Cancel during Turn 1 PrepareTurn", func(t *testing.T) {
		t.Parallel()
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		gate := newBarrier(t)
		var cause atomic.Pointer[error]
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = blockingPrepare(1, gate, &cause)
		})
		before := p.store.appends.Load()
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !cancelledErr(err) || res.Stage != sessionruntime.RunStageInitial || res.RunID != (session.RunID{}) {
			t.Fatalf("Wait() = %+v, %v; want cancelledErr at Initial with zero RunID", res, err)
		}
		if p.store.appends.Load() != before {
			t.Fatalf("appends = %d (before %d); want zero writes", p.store.appends.Load(), before)
		}
		requireSignalCause(t, *cause.Load(), false)
		mustIdle(t, p.rt)
	})

	t.Run("Cancel during Turn 2 PrepareTurn", func(t *testing.T) {
		t.Parallel()
		inv, _ := turns(oneCall(), textResponse("unused"))
		gate := newBarrier(t)
		var cause atomic.Pointer[error]
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			c.PrepareTurn = blockingPrepare(2, gate, &cause)
		})
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled {
			t.Fatalf("Wait() = %+v, %v; want cancelledErr + RunEndedCancelled", res, err)
		}
		requireSignalCause(t, *cause.Load(), false)
		requireEnded(t, p.snapshot(t), res.RunID, session.RunEndedCancelled)
		mustIdle(t, p.rt)
	})

	t.Run("Shutdown during Turn 1 PrepareTurn", func(t *testing.T) {
		t.Parallel()
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		gate := newBarrier(t)
		var cause atomic.Pointer[error]
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = blockingPrepare(1, gate, &cause)
		})
		before := p.store.appends.Load()
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)

		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(context.Background()) }()
		res, err := run.Wait(context.Background())
		if !shutdownErr(err) || res.Stage != sessionruntime.RunStageInitial || res.RunID != (session.RunID{}) {
			t.Fatalf("Wait() = %+v, %v; want shutdownErr at Initial with zero RunID", res, err)
		}
		if err := receive(t, shut); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		if p.store.appends.Load() != before {
			t.Fatalf("appends = %d (before %d); want zero writes", p.store.appends.Load(), before)
		}
		requireSignalCause(t, *cause.Load(), true)
	})

	t.Run("Shutdown during Turn 2 PrepareTurn", func(t *testing.T) {
		t.Parallel()
		inv, _ := turns(oneCall(), textResponse("unused"))
		gate := newBarrier(t)
		var cause atomic.Pointer[error]
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			c.PrepareTurn = blockingPrepare(2, gate, &cause)
		})
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)

		shut := make(chan error, 1)
		go func() { shut <- p.rt.Shutdown(context.Background()) }()
		res, err := run.Wait(context.Background())
		if !shutdownErr(err) || res.EndReason != session.RunEndedInterrupted {
			t.Fatalf("Wait() = %+v, %v; want shutdownErr + RunEndedInterrupted", res, err)
		}
		if err := receive(t, shut); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		requireSignalCause(t, *cause.Load(), true)
		requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedInterrupted)
	})

	t.Run("Cancel during Turn 1 PrepareTurn ignores returned authorFn", func(t *testing.T) {
		t.Parallel()
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		gate := newBarrier(t)
		var authorCalled atomic.Bool
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = func(ctx context.Context, _ sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				close(gate.entered)
				<-ctx.Done()
				// Even if a preparer returns a non-nil closure and nil error
				// after cancellation, the runtime must honor cancellation.
				return func(a *sessionruntime.Authoring) error {
					authorCalled.Store(true)
					return a.ReplaceToolCatalog(testCatalog("must-not-commit"))
				}, nil
			}
		})
		before := p.store.appends.Load()
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !cancelledErr(err) || res.Stage != sessionruntime.RunStageInitial || res.RunID != (session.RunID{}) {
			t.Fatalf("Wait() = %+v, %v; want cancelledErr at Initial", res, err)
		}
		if authorCalled.Load() || p.store.appends.Load() != before {
			t.Fatalf("authorCalled=%t appends=%d (before %d); want false and zero writes",
				authorCalled.Load(), p.store.appends.Load(), before)
		}
		mustIdle(t, p.rt)
	})

	t.Run("Expired Shutdown during Turn 2 PrepareTurn skips closeout", func(t *testing.T) {
		t.Parallel()
		inv, _ := turns(oneCall(), textResponse("unused"))
		gate := newBarrier(t)
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			c.PrepareTurn = func(ctx context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				if in.Turn == 2 {
					close(gate.entered)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, nil
			}
		})
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		appendsBefore := p.store.appends.Load()

		expired, cancel := context.WithCancel(context.Background())
		cancel()
		shutErr := p.rt.Shutdown(expired)
		if !errors.Is(shutErr, context.Canceled) {
			t.Fatalf("Shutdown(expired) = %v; want canceled", shutErr)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res.EndReason != "" || res.CloseoutCommit != (session.CommitResult{}) {
			t.Fatalf("Wait() = %+v, %v; want ErrGroupShuttingDown with no closeout", res, err)
		}
		if p.store.appends.Load() != appendsBefore {
			t.Fatalf("appends = %d (was %d); expected no closeout write after closed gate", p.store.appends.Load(), appendsBefore)
		}
	})

	t.Run("Lease loss during Turn 1 PrepareTurn writes nothing", func(t *testing.T) {
		t.Parallel()
		inv := returning(modelexec.Outcome{Response: textResponse("unused")})
		gate := newBarrier(t)
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = func(ctx context.Context, _ sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				close(gate.entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		})
		before := p.store.appends.Load()
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		if err := p.loseLease(); err != nil {
			t.Fatalf("loseLease() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, context.Canceled) || res.RunID != (session.RunID{}) {
			t.Fatalf("Wait() = %+v, %v; want context.Canceled and zero RunID", res, err)
		}
		if p.store.appends.Load() != before {
			t.Fatalf("appends = %d (before %d); want zero writes", p.store.appends.Load(), before)
		}
	})

	t.Run("Lease loss during Turn 2 PrepareTurn writes no closeout", func(t *testing.T) {
		t.Parallel()
		inv, _ := turns(oneCall(), textResponse("unused"))
		gate := newBarrier(t)
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.ToolExecutor = &toolExec{}
			c.PrepareTurn = func(ctx context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				if in.Turn == 2 {
					close(gate.entered)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, nil
			}
		})
		run := startRun(t, p.rt, userRun("hello"))
		gate.await(t)
		appendsAtTurn2 := p.store.appends.Load()
		if err := p.loseLease(); err != nil {
			t.Fatalf("loseLease() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, context.Canceled) || res.EndReason != "" {
			t.Fatalf("Wait() = %+v, %v; want context.Canceled and no closeout", res, err)
		}
		if p.store.appends.Load() != appendsAtTurn2 {
			t.Fatalf("appends = %d (was %d); wrote under lost lease", p.store.appends.Load(), appendsAtTurn2)
		}
		if p.loaded(t, p.sid).ActiveRun() != res.RunID {
			t.Fatalf("run should remain active in history after lease loss")
		}
	})
}

func TestPrepareTurnAuthoringScopingAndCompose(t *testing.T) {
	t.Parallel()

	t.Run("captured Authoring invalidated after return", func(t *testing.T) {
		t.Parallel()
		inv, _ := turns(textResponse("ok"))
		var leaked *sessionruntime.Authoring
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				return func(a *sessionruntime.Authoring) error {
					leaked = a
					return a.ReplaceToolCatalog(testCatalog("valid"))
				}, nil
			}
		})
		if _, err := runWait(p.rt, userRun("hi")); err != nil {
			t.Fatalf("runWait() = %v", err)
		}
		if leaked == nil {
			t.Fatal("Authoring was not captured")
		}
		if err := leaked.ReplaceToolCatalog(testCatalog("late")); !errors.Is(err, session.ErrBatch) {
			t.Fatalf("post-return ReplaceToolCatalog() = %v; want ErrBatch", err)
		}
		if err := leaked.ReplaceUserInstructions(testUserInstructions("late")); !errors.Is(err, session.ErrBatch) {
			t.Fatalf("post-return ReplaceUserInstructions() = %v; want ErrBatch", err)
		}
	})

	t.Run("ComposeTurnPreparers", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		in := sessionruntime.TurnPrepareInput{Turn: 1}

		// Empty / all-nil returns a safe no-op returning (nil, nil).
		for _, composed := range []sessionruntime.TurnPreparer{
			sessionruntime.ComposeTurnPreparers(),
			sessionruntime.ComposeTurnPreparers(nil, nil),
		} {
			if composed == nil {
				t.Fatal("ComposeTurnPreparers returned nil")
			}
			fn, err := composed(ctx, in)
			if fn != nil || err != nil {
				t.Fatalf("empty composed = (fn!=nil:%t, %v); want (false, nil)", fn != nil, err)
			}
		}

		// All preparers returning (nil, nil) yields (nil, nil).
		var seen []string
		noop1 := func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
			seen = append(seen, "p1")
			return nil, nil
		}
		noop2 := func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
			seen = append(seen, "p2")
			return nil, nil
		}
		sliceInput := []sessionruntime.TurnPreparer{nil, noop1, nil, noop2}
		composedNoop := sessionruntime.ComposeTurnPreparers(sliceInput...)
		// Mutating caller's slice must not affect composed preparer.
		sliceInput[1] = nil
		if fn, err := composedNoop(ctx, in); fn != nil || err != nil {
			t.Fatalf("noop composed = (fn!=nil:%t, %v); want (false, nil)", fn != nil, err)
		}
		if !slices.Equal(seen, []string{"p1", "p2"}) {
			t.Fatalf("seen = %v; want [p1 p2]", seen)
		}

		// Short-circuits on first preparer error.
		errStop := errors.New("stop")
		var ranAfter bool
		short := sessionruntime.ComposeTurnPreparers(
			func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				return func(*sessionruntime.Authoring) error { return nil }, nil
			},
			func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				return func(*sessionruntime.Authoring) error { return nil }, errStop
			},
			func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
				ranAfter = true
				return nil, nil
			},
		)
		if fn, err := short(ctx, in); fn != nil || !errors.Is(err, errStop) || ranAfter {
			t.Fatalf("short-circuit = (fn!=nil:%t, %v, ranAfter=%t); want (false, %v, false)", fn != nil, err, ranAfter, errStop)
		}

		// Composes authoring closures in order with last-write-wins for same-kind replacements.
		inv, reqs := turns(textResponse("ok"))
		var order []string
		p := newPrepared(t, inv, func(c *sessionruntime.Config) {
			c.PrepareTurn = sessionruntime.ComposeTurnPreparers(
				nil,
				func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					order = append(order, "prep1")
					return func(a *sessionruntime.Authoring) error {
						order = append(order, "author1")
						return a.ReplaceToolCatalog(testCatalog("first"))
					}, nil
				},
				func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					order = append(order, "prep2")
					return nil, nil
				},
				func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					order = append(order, "prep3")
					return func(a *sessionruntime.Authoring) error {
						order = append(order, "author3")
						if err := a.ReplaceToolCatalog(testCatalog("second")); err != nil {
							return err
						}
						return a.ReplaceUserInstructions(testUserInstructions("composed"))
					}, nil
				},
			)
		})
		res, err := runWait(p.rt, userRun("hi"))
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("composed run = %+v, %v", res, err)
		}
		if !slices.Equal(order, []string{"prep1", "prep2", "prep3", "author1", "author3"}) {
			t.Fatalf("execution order = %v; want [prep1 prep2 prep3 author1 author3]", order)
		}
		req := reqs.all()[0]
		if got := requestToolNames(req); !slices.Equal(got, []string{"second"}) {
			t.Fatalf("Tools = %v; want [second] (last-write-wins)", got)
		}
		if req.UserInstructions().Len() != 1 {
			t.Fatalf("UserInstructions len = %d; want 1", req.UserInstructions().Len())
		}

		// Authoring closure error short-circuits remaining closures.
		var secondAuthorRan bool
		inv2 := returning(modelexec.Outcome{Response: textResponse("unused")})
		p2 := newPrepared(t, inv2, func(c *sessionruntime.Config) {
			c.PrepareTurn = sessionruntime.ComposeTurnPreparers(
				func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					return func(*sessionruntime.Authoring) error { return errStop }, nil
				},
				func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					return func(*sessionruntime.Authoring) error {
						secondAuthorRan = true
						return nil
					}, nil
				},
			)
		})
		if _, err := runWait(p2.rt, userRun("hi")); !errors.Is(err, errStop) || secondAuthorRan {
			t.Fatalf("author short-circuit: err=%v secondAuthorRan=%t; want %v, false", err, secondAuthorRan, errStop)
		}
	})
}
