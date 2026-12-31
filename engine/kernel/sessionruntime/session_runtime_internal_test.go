package sessionruntime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

// TestOwnershipEndedRefusesWork uses the zero Handle, whose Context is already
// canceled, to reach the lease-loss checks without teardown racing them. The
// ownership check precedes any gate access, so a zero Gate suffices.
func TestOwnershipEndedRefusesWork(t *testing.T) {
	r := &SessionRuntime{handle: &resourcegroup.Handle{}, sessionID: sessionid.NewSessionID(), gate: &sessiongate.Gate{}, stateChanged: make(chan struct{})}
	snap, err := r.Snapshot()
	if !errors.Is(err, context.Canceled) || snap.SessionID() != (sessionid.SessionID{}) {
		t.Fatalf("Snapshot() = %v, %v; want zero, context.Canceled", snap.SessionID(), err)
	}
	ctx := context.Background()
	if _, _, err := r.Subscribe(SubscribeOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Subscribe() = %v", err)
	}
	if active, ok := r.ActiveRun(); ok {
		t.Fatalf("ActiveRun() = %v", active)
	}
	if err := r.Reload(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reload() = %v", err)
	}
	if _, err := r.Commit(ctx, func(*Authoring) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := r.WaitCommit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitCommit() = %v", err)
	}
	if _, err := r.RetryCommit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	// A run handle whose runtime lost ownership refuses control first.
	run := &Run{rt: r, state: RunStatePaused, step: &runStep{done: make(chan struct{})}}
	r.run, r.mode = run, modeRun
	if err := run.RetryCommit(); !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	if err := run.Cancel(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Cancel() = %v", err)
	}
}

// TestDriveToolsLeaseLossWritesNoCloseout reaches driveTools' pre-batch check
// with a canceled run and lost ownership, which no hook can interleave between
// driveModel's ownership check and it. The zero Handle stands in for lost
// ownership while the gate (holding the real lease) would still accept a
// closeout, so only the ownership guard keeps it unwritten.
func TestDriveToolsLeaseLossWritesNoCloseout(t *testing.T) {
	rt, runID, reqID, calls := newToolCallRuntime(t, false)
	before, err := rt.gate.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancelCause(rt.handle.Context())
	defer cancelRun(nil)
	cancelRun(errRunCancelled)
	run := &Run{rt: rt, ctx: runCtx, cancel: cancelRun, gate: rt.gate, acceptedRunID: runID, acceptedRequestID: reqID, pendingCalls: calls}
	rt.handle = &resourcegroup.Handle{}

	cont, paused, err := rt.driveTools(run)
	if cont || paused || !errors.Is(err, context.Canceled) || run.res.EndReason != "" || run.closingOut || run.pendingCalls != nil {
		t.Fatalf("driveTools() = cont=%v paused=%v err=%v res=%+v", cont, paused, err, run.res)
	}
	after, err := rt.gate.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after.Head() != before.Head() || after.ActiveRun() != runID {
		t.Fatalf("head = %v, active = %v; want unchanged %v with run %v active", after.Head(), after.ActiveRun(), before.Head(), runID)
	}
}

// TestRunCancelCauses pins the cause contract Invokers and Executors observe:
// Cancel opts into user cancellation (context.Canceled + toolexec.ErrCancelled),
// Shutdown marks host interruption (ErrGroupShuttingDown only), and neither
// matches the other's sentinel.
func TestRunCancelCauses(t *testing.T) {
	if !errors.Is(errRunCancelled, context.Canceled) || !errors.Is(errRunCancelled, toolexec.ErrCancelled) ||
		errors.Is(errRunCancelled, resourcegroup.ErrGroupShuttingDown) || errors.Is(errRunCancelled, errRunShutdown) {
		t.Fatalf("errRunCancelled = %v; want context.Canceled and toolexec.ErrCancelled only", errRunCancelled)
	}
	if !errors.Is(errRunShutdown, resourcegroup.ErrGroupShuttingDown) || errors.Is(errRunShutdown, toolexec.ErrCancelled) ||
		errors.Is(errRunShutdown, errRunCancelled) || errors.Is(errRunShutdown, context.Canceled) {
		t.Fatalf("errRunShutdown = %v; want ErrGroupShuttingDown only", errRunShutdown)
	}
}

func TestRunStageString(t *testing.T) {
	for s, want := range map[RunStage]string{
		RunStageInitial:       "initial",
		RunStageRequestCommit: "request-commit",
		RunStageAdmission:     "admission",
		RunStageInvoke:        "invoke",
		RunStageOutcomeCommit: "outcome-commit",
		RunStageTools:         "tools",
		RunStageCaptureFailed: "capture-failed",
		RunStageCloseout:      "closeout",
		RunStageCompleted:     "completed",
		RunStage(99):          "RunStage(99)",
	} {
		if got := s.String(); got != want {
			t.Errorf("RunStage(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

// TestCloseUnsettledToolBatchSettlement directly exercises
// closeUnsettledToolBatch's invoked-vs-uninvoked split and closeRun settlement:
// invoked calls whose disposition commit did not succeed are settled as
// ToolIndeterminate (never NotInvoked), while uninvoked calls are settled as
// ToolNotInvoked.
func TestCloseUnsettledToolBatchSettlement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		invoked          bool
		cause            error // run.ctx cancellation cause, or nil
		callErr          error
		wantReason       session.RunEndedReason
		wantErr          error
		wantIndetReason  session.ToolIndeterminateReason
		wantNotInvReason session.ToolNotInvokedReason
	}{
		{
			name:             "invoked error",
			invoked:          true,
			callErr:          errors.New("disposition failed"),
			wantReason:       session.RunEndedError,
			wantIndetReason:  session.ToolIndeterminateOther,
			wantNotInvReason: session.ToolNotInvokedOther,
		},
		{
			name:             "invoked cancelled",
			invoked:          true,
			cause:            errRunCancelled,
			callErr:          errors.New("disposition failed"),
			wantReason:       session.RunEndedCancelled,
			wantErr:          context.Canceled,
			wantIndetReason:  session.ToolIndeterminateCancelled,
			wantNotInvReason: session.ToolNotInvokedCancelled,
		},
		{
			name:             "invoked interrupted",
			invoked:          true,
			cause:            errRunShutdown,
			callErr:          errors.New("disposition failed"),
			wantReason:       session.RunEndedInterrupted,
			wantErr:          resourcegroup.ErrGroupShuttingDown,
			wantIndetReason:  session.ToolIndeterminateExecutorLost,
			wantNotInvReason: session.ToolNotInvokedInterrupted,
		},
		{
			name:             "invoked unexpected cause fails closed",
			invoked:          true,
			cause:            context.Canceled,
			callErr:          errors.New("disposition failed"),
			wantReason:       session.RunEndedInterrupted,
			wantErr:          context.Canceled,
			wantIndetReason:  session.ToolIndeterminateExecutorLost,
			wantNotInvReason: session.ToolNotInvokedInterrupted,
		},
		{
			name:             "uninvoked error",
			invoked:          false,
			callErr:          errors.New("invocation failed"),
			wantReason:       session.RunEndedError,
			wantNotInvReason: session.ToolNotInvokedOther,
		},
		{
			name:             "uninvoked cancelled",
			invoked:          false,
			cause:            errRunCancelled,
			callErr:          context.Canceled,
			wantReason:       session.RunEndedCancelled,
			wantErr:          context.Canceled,
			wantNotInvReason: session.ToolNotInvokedCancelled,
		},
		{
			name:             "uninvoked interrupted",
			invoked:          false,
			cause:            errRunShutdown,
			callErr:          context.Canceled,
			wantReason:       session.RunEndedInterrupted,
			wantErr:          resourcegroup.ErrGroupShuttingDown,
			wantNotInvReason: session.ToolNotInvokedInterrupted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, runID, reqID, calls := newToolCallRuntime(t, tc.invoked)

			runCtx, cancelRun := context.WithCancelCause(rt.handle.Context())
			defer cancelRun(nil)
			if tc.cause != nil {
				cancelRun(tc.cause)
			}
			run := &Run{
				rt:                rt,
				ctx:               runCtx,
				cancel:            cancelRun,
				gate:              rt.gate,
				acceptedRunID:     runID,
				acceptedRequestID: reqID,
				pendingCalls:      calls,
			}
			wantErr := tc.callErr
			if tc.wantErr != nil {
				wantErr = tc.wantErr
			}
			var bRes toolexec.BatchResult
			if tc.invoked {
				bRes = toolexec.BatchResult{
					UnsettledInvoked:   calls[:1],
					UnsettledUninvoked: calls[1:],
				}
			} else {
				bRes = toolexec.BatchResult{
					UnsettledUninvoked: calls,
				}
			}
			cont, paused, err := rt.closeUnsettledToolBatch(run, bRes, tc.callErr)
			if cont || paused || !errors.Is(err, wantErr) || run.res.EndReason != tc.wantReason || run.res.Stage != RunStageCompleted {
				t.Fatalf("closeUnsettledToolBatch() = cont=%v paused=%v err=%v res=%+v", cont, paused, err, run.res)
			}
			if tc.cause != nil && (!errors.Is(err, context.Canceled) || errors.Is(err, resourcegroup.ErrGroupShuttingDown) != (tc.cause == errRunShutdown)) {
				t.Fatalf("closeUnsettledToolBatch() err = %v; want Canceled, ErrGroupShuttingDown only for Shutdown", err)
			}

			snap, err := rt.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			var gotCall0, gotCall1, gotEnded bool
			for r := range snap.Records() {
				if d, ok := r.ToolDisposition(); ok {
					switch d.CallID() {
					case calls[0]:
						if tc.invoked {
							ind, ok := d.Indeterminate()
							if !ok || ind.Reason() != tc.wantIndetReason || ind.Output().Capture() != session.ToolCaptureOmitted {
								t.Fatalf("call[0] disposition = %v; want Indeterminate(%q, omitted)", d.CallID(), tc.wantIndetReason)
							}
						} else {
							ni, ok := d.NotInvoked()
							if !ok || ni.Reason() != tc.wantNotInvReason {
								t.Fatalf("call[0] disposition = %v; want NotInvoked(%q)", d.CallID(), tc.wantNotInvReason)
							}
						}
						gotCall0 = true
					case calls[1]:
						ni, ok := d.NotInvoked()
						if !ok || ni.Reason() != tc.wantNotInvReason {
							t.Fatalf("call[1] disposition = %v; want NotInvoked(%q)", d.CallID(), tc.wantNotInvReason)
						}
						gotCall1 = true
					}
				}
				if end, ok := r.RunEnded(); ok && end.RunID() == runID {
					if end.Reason() != tc.wantReason {
						t.Fatalf("RunEnded reason = %q, want %q", end.Reason(), tc.wantReason)
					}
					gotEnded = true
				}
			}
			if !gotCall0 || !gotCall1 || !gotEnded {
				t.Fatalf("missing records: call0=%v call1=%v ended=%v", gotCall0, gotCall1, gotEnded)
			}
		})
	}

	t.Run("interleaved multi-call closeout preserves response order", func(t *testing.T) {
		ctx := context.Background()
		clock := frozenClock{now: time.Unix(1_000_000, 0)}
		store := mem.New(clock.Now)
		m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
			ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
				return store.OpenGroup(ctx, gid)
			},
			Clock:           clock,
			LeaseDuration:   10 * time.Second,
			RenewInterval:   4 * time.Second,
			AttemptTimeout:  time.Second,
			RetryInterval:   500 * time.Millisecond,
			ShutdownTimeout: 3 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Shutdown(ctx) })
		g, err := m.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatal(err)
		}
		limits := codec.Limits{
			MaxBytes: 4096, MaxStringBytes: 256, MaxByteStringBytes: 1024,
			MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 16, MaxNodes: 512, MaxCollectionElements: 128,
		}
		cfg := Config{
			Session: session.Config{
				Policy: session.Policy{
					CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16,
					SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 65536, SoftMaxDecodedWork: 1 << 24,
					MaxRetainedRecords: 128, MaxPayloadBytes: 65536, MaxDecodedWork: 1 << 24,
				},
				InstanceID: 1,
				Now:        clock.Now,
			},
			History:           history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2},
			Clock:             clock,
			CommitTimeout:     time.Second,
			SettlementTimeout: time.Hour,
		}
		rt, sid, err := Create(ctx, g, StaticConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}

		var (
			runID session.RunID
			reqID session.ModelRequestID
			calls []session.RequestedCallID
		)
		if _, err := rt.gate.Commit(func(b *session.SessionCommit) error {
			if err := b.ReplaceModelBinding(sid, session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"}); err != nil {
				return err
			}
			started, err := b.StartRun()
			if err != nil {
				return err
			}
			runID = started
			view, err := b.View()
			if err != nil {
				return err
			}
			built, err := modelrequest.Construct(view, modelrequestformat.ParametersV1{}, cfg.Session.Policy.PayloadLimits)
			if err != nil {
				return err
			}
			reqID, err = b.AddModelRequest(runID, view, session.ModelRequest{Recipe: built.Recipe()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.gate.Commit(func(b *session.SessionCommit) error {
			if err := b.AddModelResponse(reqID, session.ModelResponse{
				Terminal: session.ResponseTerminalNormal,
				Items: []session.ResponseItem{
					{Call: &session.RequestedCall{ProviderCallID: "c1", Name: "t1", Arguments: []byte(`{}`)}},
					{Call: &session.RequestedCall{ProviderCallID: "c2", Name: "t2", Arguments: []byte(`{}`)}},
					{Call: &session.RequestedCall{ProviderCallID: "c3", Name: "t3", Arguments: []byte(`{}`)}},
				},
			}); err != nil {
				return err
			}
			view, err := b.View()
			if err != nil {
				return err
			}
			resp, _ := view.RecordAt(view.RecordCount() - 1).ModelResponse()
			for c := range resp.Calls() {
				calls = append(calls, c.ID())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Mark calls[0] and calls[2] invoked; leave calls[1] uninvoked.
		if _, err := rt.gate.Commit(func(b *session.SessionCommit) error {
			if err := b.AddToolInvocation(calls[0], session.ToolInvocation{Name: "t1"}); err != nil {
				return err
			}
			return b.AddToolInvocation(calls[2], session.ToolInvocation{Name: "t3"})
		}); err != nil {
			t.Fatal(err)
		}

		runCtx, cancelRun := context.WithCancelCause(rt.handle.Context())
		defer cancelRun(nil)
		run := &Run{rt: rt, ctx: runCtx, cancel: cancelRun, gate: rt.gate, acceptedRunID: runID, acceptedRequestID: reqID}
		wantErr := errors.New("multi unsettled")
		bRes := toolexec.BatchResult{
			UnsettledInvoked:   []session.RequestedCallID{calls[0], calls[2]},
			UnsettledUninvoked: []session.RequestedCallID{calls[1]},
		}
		cont, paused, err := rt.closeUnsettledToolBatch(run, bRes, wantErr)
		if cont || paused || !errors.Is(err, wantErr) || run.res.EndReason != session.RunEndedError {
			t.Fatalf("closeUnsettledToolBatch() = cont=%v paused=%v err=%v res=%+v", cont, paused, err, run.res)
		}
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		var order []session.RequestedCallID
		for r := range snap.Records() {
			if d, ok := r.ToolDisposition(); ok {
				order = append(order, d.CallID())
				switch d.CallID() {
				case calls[0], calls[2]:
					if ind, ok := d.Indeterminate(); !ok || ind.Reason() != session.ToolIndeterminateOther {
						t.Fatalf("call %v disposition = %v (%v), want Indeterminate(other)", d.CallID(), ind.Reason(), ok)
					}
				case calls[1]:
					if ni, ok := d.NotInvoked(); !ok || ni.Reason() != session.ToolNotInvokedOther {
						t.Fatalf("call %v disposition = %v (%v), want NotInvoked(other)", d.CallID(), ni.Reason(), ok)
					}
				}
			}
		}
		if len(order) != 3 || order[0] != calls[0] || order[1] != calls[1] || order[2] != calls[2] {
			t.Fatalf("disposition closeout order = %v, want %v", order, calls)
		}
	})
}

// TestCloseUnsettledToolBatchWorkAbandoned pins the defensive fallback that
// keeps toolexec.ErrWorkAbandoned from surfacing if a live run ever reaches
// closeUnsettledToolBatch with the sentinel directly.
func TestCloseUnsettledToolBatchWorkAbandoned(t *testing.T) {
	rt, runID, reqID, calls := newToolCallRuntime(t, true)
	runCtx, cancelRun := context.WithCancelCause(rt.handle.Context())
	defer cancelRun(nil)
	run := &Run{rt: rt, ctx: runCtx, cancel: cancelRun, gate: rt.gate, acceptedRunID: runID, acceptedRequestID: reqID}
	bRes := toolexec.BatchResult{UnsettledInvoked: calls[:1], UnsettledUninvoked: calls[1:]}

	cont, paused, err := rt.finishToolBatch(run, bRes, toolexec.ErrWorkAbandoned)
	if cont || paused || !errors.Is(err, context.Canceled) || errors.Is(err, toolexec.ErrWorkAbandoned) || run.res.EndReason != session.RunEndedError {
		t.Fatalf("finishToolBatch() = cont=%v paused=%v err=%v res=%+v; want context.Canceled / RunEndedError", cont, paused, err, run.res)
	}
	if run.toolBatch != nil {
		t.Fatal("batch not dropped")
	}
}

// settleNowClock is a frozen Clock whose Wait reports every deadline as
// already reached, signaling waited on each call.
type settleNowClock struct {
	frozenClock
	waited chan struct{}
}

func (c settleNowClock) Wait(context.Context, time.Time) error {
	c.waited <- struct{}{}
	return nil
}

// invokerFunc adapts a function to modelexec.Invoker.
type invokerFunc func(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error)

func (f invokerFunc) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	return f(ctx, req, emit)
}

// TestSettlementInvokerEmitFence pins that an in-flight progress emit finishes
// before the settlement deadline's abandonment is published or observed, and
// that progress emitted after abandonment is dropped.
func TestSettlementInvokerEmitFence(t *testing.T) {
	var (
		mu  sync.Mutex
		log []string
	)
	record := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, s)
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(log)
	}
	abandoned, exited := make(chan struct{}), make(chan struct{})
	clock := settleNowClock{frozenClock: frozenClock{now: time.Unix(1_000_000, 0)}, waited: make(chan struct{}, 1)}
	r := &SessionRuntime{
		cfg: Config{Clock: clock, SettlementTimeout: time.Hour, Observer: Observer{
			OnWorkAbandoned:       func(AbandonedWork) { record("abandoned"); close(abandoned) },
			OnAbandonedWorkExited: func(AbandonedWork) { close(exited) },
		}},
		sessionID:    sessionid.NewSessionID(),
		drainStop:    make(chan struct{}),
		stateChanged: make(chan struct{}),
	}

	emitEntered, emitRelease, innerRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseEmitOnce, releaseInnerOnce sync.Once
	releaseEmit := func() { releaseEmitOnce.Do(func() { close(emitRelease) }) }
	releaseInner := func() { releaseInnerOnce.Do(func() { close(innerRelease) }) }
	t.Cleanup(func() {
		releaseEmit()
		releaseInner()
	})
	progress := modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "x"}}
	inner := invokerFunc(func(ctx context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
		emit(progress) // blocks in the caller's emit until emitRelease
		<-ctx.Done()
		<-innerRelease
		emit(progress) // after abandonment: must be dropped
		return modelexec.Outcome{}, nil
	})
	var emits int
	emit := func(modelexec.Progress) {
		emits++
		if emits == 1 {
			close(emitEntered)
			<-emitRelease
		}
		record("emit-returned")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out modelexec.Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := newSettlementInvoker(r, &Run{}, inner).Invoke(ctx, modelrequest.Request{}, emit)
		done <- result{out, err}
	}()

	<-emitEntered
	cancel()
	// The settlement deadline is reached while the emit is still in flight.
	<-clock.waited
	// A correct fence can never fire here; the short real-time window only
	// gives a broken one the chance to, so it cannot make this test flaky.
	select {
	case <-abandoned:
		t.Fatal("abandonment observed while an emit was in flight")
	case <-done:
		t.Fatal("Invoke returned while an emit was in flight")
	case <-time.After(20 * time.Millisecond):
	}
	releaseEmit()
	res := <-done
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("Invoke() = %+v, %v; want context.Canceled", res.out, res.err)
	}
	if got := snapshot(); !slices.Equal(got, []string{"emit-returned", "abandoned"}) {
		t.Fatalf("order = %v, want emit before abandonment", got)
	}

	releaseInner()
	<-exited
	if emits != 1 {
		t.Fatalf("emits = %d, want late progress dropped", emits)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.abandonedCount != 0 {
		t.Fatalf("abandonedCount = %d after exit", r.abandonedCount)
	}
}

// newToolCallRuntime creates a runtime whose accepted history holds an active
// run with one normal response requesting two calls, invoking calls[0] when
// invoked.
func newToolCallRuntime(t *testing.T, invoked bool) (*SessionRuntime, session.RunID, session.ModelRequestID, []session.RequestedCallID) {
	t.Helper()
	ctx := context.Background()
	clock := frozenClock{now: time.Unix(1_000_000, 0)}
	store := mem.New(clock.Now)
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
			return store.OpenGroup(ctx, gid)
		},
		Clock:           clock,
		LeaseDuration:   10 * time.Second,
		RenewInterval:   4 * time.Second,
		AttemptTimeout:  time.Second,
		RetryInterval:   500 * time.Millisecond,
		ShutdownTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(ctx) })
	g, err := m.Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	limits := codec.Limits{MaxBytes: 4096, MaxStringBytes: 128, MaxByteStringBytes: 1024, MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 12, MaxNodes: 512, MaxCollectionElements: 128}
	cfg := Config{
		Session: session.Config{
			Policy:     session.Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 32768, SoftMaxDecodedWork: 1 << 24, MaxRetainedRecords: 128, MaxPayloadBytes: 32768, MaxDecodedWork: 1 << 24},
			InstanceID: 1,
			Now:        clock.Now,
		},
		History:           history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2},
		Clock:             clock,
		CommitTimeout:     time.Second,
		SettlementTimeout: time.Hour,
	}
	rt, sid, err := Create(ctx, g, StaticConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}

	// Author a run with one model response requesting two calls, and commit
	// ToolInvocation for call[0] only when invoked is true.
	var (
		runID session.RunID
		reqID session.ModelRequestID
		calls []session.RequestedCallID
	)
	if _, err := rt.gate.Commit(func(b *session.SessionCommit) error {
		if err := b.ReplaceModelBinding(sid, session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"}); err != nil {
			return err
		}
		started, err := b.StartRun()
		if err != nil {
			return err
		}
		runID = started
		view, err := b.View()
		if err != nil {
			return err
		}
		built, err := modelrequest.Construct(view, modelrequestformat.ParametersV1{}, cfg.Session.Policy.PayloadLimits)
		if err != nil {
			return err
		}
		reqID, err = b.AddModelRequest(runID, view, session.ModelRequest{Recipe: built.Recipe()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.gate.Commit(func(b *session.SessionCommit) error {
		if err := b.AddModelResponse(reqID, session.ModelResponse{
			Terminal: session.ResponseTerminalNormal,
			Items: []session.ResponseItem{
				{Call: &session.RequestedCall{ProviderCallID: "c1", Name: "t1", Arguments: []byte(`{}`)}},
				{Call: &session.RequestedCall{ProviderCallID: "c2", Name: "t2", Arguments: []byte(`{}`)}},
			},
		}); err != nil {
			return err
		}
		view, err := b.View()
		if err != nil {
			return err
		}
		resp, _ := view.RecordAt(view.RecordCount() - 1).ModelResponse()
		for c := range resp.Calls() {
			calls = append(calls, c.ID())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if invoked {
		if _, err := rt.gate.Commit(func(b *session.SessionCommit) error {
			return b.AddToolInvocation(calls[0], session.ToolInvocation{Name: "t1"})
		}); err != nil {
			t.Fatal(err)
		}
	}
	return rt, runID, reqID, calls
}
