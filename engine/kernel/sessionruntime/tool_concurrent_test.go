package sessionruntime_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// classifyingToolExec wraps toolExec with a custom Classify hook and per-call counters.
type classifyingToolExec struct {
	toolExec
	classify func(toolexec.ClassifyInput) toolexec.Concurrency

	mu          sync.Mutex
	prepareSeen map[session.RequestedCallID]int
	executeSeen map[session.RequestedCallID]int
}

func newClassifyingToolExec(classify func(toolexec.ClassifyInput) toolexec.Concurrency) *classifyingToolExec {
	return &classifyingToolExec{
		classify:    classify,
		prepareSeen: map[session.RequestedCallID]int{},
		executeSeen: map[session.RequestedCallID]int{},
	}
}

func (e *classifyingToolExec) Classify(in toolexec.ClassifyInput) toolexec.Concurrency {
	if e.classify != nil {
		return e.classify(in)
	}
	return toolexec.ConcurrencySerial
}

func (e *classifyingToolExec) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	e.mu.Lock()
	e.prepareSeen[in.Call.ID()]++
	e.mu.Unlock()
	return e.toolExec.Prepare(ctx, in)
}

func (e *classifyingToolExec) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	e.mu.Lock()
	e.executeSeen[in.Invocation.CallID()]++
	e.mu.Unlock()
	return e.toolExec.Execute(ctx, in)
}

func (e *classifyingToolExec) preparesFor(id session.RequestedCallID) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prepareSeen[id]
}

func (e *classifyingToolExec) executesFor(id session.RequestedCallID) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.executeSeen[id]
}

func invocationPrereqs(snap session.Snapshot, id session.RequestedCallID) ([]uint64, bool) {
	inv, ok := invocationOf(snap, id)
	if !ok {
		return nil, false
	}
	var out []uint64
	for _, p := range inv.Prerequisites().All() {
		out = append(out, p.RequestRelative())
	}
	return out, true
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestToolConcurrentReadOverlapIndependentPublicationAndCanonicalProjection(t *testing.T) {
	// Turn 1 requests two parallel reads with distinct arguments.
	// R1 blocks while R2 commits immediately; we observe R2's accepted
	// ToolDisposition via both Subscription (EventCommitted) and rt.Snapshot()
	// while R1 is still running and Turn 2 has not started. After R1 finishes,
	// Turn 2 must project results in original response order [R1, R2].
	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
	releaseR1 := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseR1) }) })

	var turn2Invoked atomic.Bool
	log := &requestLog{}
	resps := []*session.ModelResponse{
		callsResponse(
			requested("call-1", "read_a", `{"path":"./raw-1"}`),
			requested("call-2", "read_b", `{"path":"./raw-2"}`),
		),
		{Terminal: session.ResponseTerminalNormal, Items: []session.ResponseItem{
			{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("done")}}}},
		}},
	}
	inv := &invoker{fn: func(_ context.Context, req modelrequest.Request) (modelexec.Outcome, error) {
		n := log.add(req)
		if n == 2 {
			turn2Invoked.Store(true)
		}
		if n > len(resps) {
			return modelexec.Outcome{}, errUnscripted
		}
		return modelexec.Outcome{Response: resps[n-1]}, nil
	}}

	exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
		return toolexec.ConcurrencyParallelRead
	})
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		return toolexec.Preparation{Invocation: &session.ToolInvocation{
			Name:      "eff_" + in.Call.Name(),
			Arguments: value.Map{"effective": value.String(in.Call.Name())},
		}}, nil
	}
	exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.Name() {
		case "eff_read_a":
			close(r1Entered)
			<-r2Entered // proves real concurrent overlap
			<-releaseR1
			return textOutcome(session.ToolReturnSuccess, "OUT_R1"), nil
		case "eff_read_b":
			close(r2Entered)
			<-r1Entered // proves real concurrent overlap
			return textOutcome(session.ToolReturnSuccess, "OUT_R2"), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected tool")
		}
	}

	p := newToolRuntime(t, inv, exec)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	t.Cleanup(sub.Close)

	run, err := p.rt.StartRun(userRun("go"))
	if err != nil {
		t.Fatal(err)
	}

	// Read subscription events until we observe EventCommitted carrying R2's
	// ToolDisposition, while R1 is still blocked inside Execute.
	var r1ID, r2ID session.RequestedCallID
	var observedR2Event bool
	subCtx, cancelSub := context.WithTimeout(context.Background(), testTimeout)
	defer cancelSub()
	for !observedR2Event {
		ev, err := sub.Next(subCtx)
		if err != nil {
			t.Fatalf("sub.Next() = %v while waiting for R2 disposition", err)
		}
		if ev.Kind != sessionruntime.EventCommitted {
			continue
		}
		snap := ev.Committed.Snapshot
		if r1ID == (session.RequestedCallID{}) {
			if rc := requestedCalls(snap); len(rc) == 1 && len(rc[0]) == 2 {
				r1ID, r2ID = rc[0][0], rc[0][1]
			}
		}
		if r2ID != (session.RequestedCallID{}) {
			if _, ok := dispositionOf(snap, r2ID); ok {
				observedR2Event = true
			}
		}
	}

	// While R1 is still blocked: R2 has a committed disposition, R1 has an
	// accepted invocation and NO disposition, and Turn 2 has neither committed
	// a ModelRequest nor invoked the model.
	snap, err := p.rt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := dispositionOf(snap, r2ID); !ok {
		t.Fatal("Snapshot missing R2 disposition before R1 finished")
	}
	if _, ok := invocationOf(snap, r1ID); !ok {
		t.Fatal("Snapshot missing R1 invocation while R1 runs")
	}
	if _, ok := dispositionOf(snap, r1ID); ok {
		t.Fatal("Snapshot unexpectedly has R1 disposition while R1 is blocked")
	}
	if reqs := modelRequestIDs(snap); len(reqs) != 1 {
		t.Fatalf("ModelRequests committed before R1 settled = %d, want 1", len(reqs))
	}
	if turn2Invoked.Load() {
		t.Fatal("Turn 2 Invoker was called before R1 settled")
	}

	// Unblock R1 and wait for multi-turn completion.
	releaseOnce.Do(func() { close(releaseR1) })
	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 2 || res.ToolCalls != 2 {
		t.Fatalf("Run.Wait() = %+v, %v", res, err)
	}

	// Verify Turn 2's ModelRequest carries tool results in canonical original
	// response order [R1, R2] despite R2 committing before R1.
	reqs := log.all()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	results := toolResults(reqs[1])
	if len(results) != 2 {
		t.Fatalf("Turn 2 tool results = %d, want 2", len(results))
	}
	if results[0].ProviderCallID != "call-1" || results[0].Outcome != modelrequestformat.ToolOutcomeReturnedSuccess || partsText(results[0].Parts) != "OUT_R1" {
		t.Errorf("results[0] = %+v, want call-1 / OUT_R1", results[0])
	}
	if results[1].ProviderCallID != "call-2" || results[1].Outcome != modelrequestformat.ToolOutcomeReturnedSuccess || partsText(results[1].Parts) != "OUT_R2" {
		t.Errorf("results[1] = %+v, want call-2 / OUT_R2", results[1])
	}

	// Verify reconstruction from fresh storage-backed Session matches Turn 2 CID.
	loaded := p.loaded(t, p.sid)
	reqIDs := modelRequestIDs(loaded)
	if len(reqIDs) != 2 {
		t.Fatalf("loaded ModelRequests = %d, want 2", len(reqIDs))
	}
	rebuilt, err := modelrequest.Reconstruct(loaded, reqIDs[1], p.config().Session.Policy.PayloadLimits)
	if err != nil || rebuilt.CID() != reqs[1].CID() {
		t.Fatalf("Reconstruct(turn 2) = %v, %v; want CID %v", rebuilt.CID(), err, reqs[1].CID())
	}
}

func TestToolConcurrentMixedWavesBarriersAndArgClassification(t *testing.T) {
	// Single tool name "op" with argument-dependent classification:
	// [R1, R2, M3, R4, R5].
	w0a, w0b := make(chan struct{}), make(chan struct{})
	w2a, w2b := make(chan struct{}), make(chan struct{})
	var active atomic.Int32
	var m3SawReads atomic.Bool

	inv, log := turns(
		callsResponse(
			requested("c1", "op", `{"mode":"read","n":1}`),
			requested("c2", "op", `{"mode":"read","n":2}`),
			requested("c3", "op", `{"mode":"write","n":3}`),
			requested("c4", "op", `{"mode":"read","n":4}`),
			requested("c5", "op", `{"mode":"read","n":5}`),
		),
		&session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: []session.ResponseItem{
			{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("all done")}}}},
		}},
	)

	exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
		if bytes.Contains(in.Call.Arguments().Copy(), []byte(`"mode":"read"`)) {
			return toolexec.ConcurrencyParallelRead
		}
		return toolexec.ConcurrencySerial
	})
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		rel := in.Call.ID().RequestRelative()
		if rel == 3 {
			if active.Load() != 0 {
				t.Errorf("M3.Prepare observed %d active calls", active.Load())
			}
			rc := requestedCalls(in.Snapshot)[0]
			_, ok1 := dispositionOf(in.Snapshot, rc[0])
			_, ok2 := dispositionOf(in.Snapshot, rc[1])
			m3SawReads.Store(ok1 && ok2)
		}
		return toolexec.Preparation{Invocation: &session.ToolInvocation{
			Name:      "op",
			Arguments: value.Map{"n": value.Int64(int64(rel))},
		}}, nil
	}
	exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		rel := in.Invocation.CallID().RequestRelative()
		switch rel {
		case 1:
			close(w0a)
			<-w0b
		case 2:
			close(w0b)
			<-w0a
		case 3:
			if cur != 1 {
				t.Errorf("M3 overlapped another call (active=%d)", cur)
			}
		case 4:
			close(w2a)
			<-w2b
		case 5:
			close(w2b)
			<-w2a
		}
		return textOutcome(session.ToolReturnSuccess, "res-"+string(rune('0'+rel))), nil
	}

	p := newToolRuntime(t, inv, exec)
	run, err := p.rt.StartRun(userRun("mixed"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedCompleted || res.ToolCalls != 5 || res.ModelSteps != 2 {
		t.Fatalf("Run.Wait() = %+v, %v", res, err)
	}
	if !m3SawReads.Load() {
		t.Fatal("M3.Prepare did not see R1 and R2 settled")
	}

	// Verify persisted Prerequisites on fresh storage-backed Load.
	loaded := p.loaded(t, p.sid)
	calls := requestedCalls(loaded)[0]
	wantPrereqs := [][]uint64{nil, nil, {1, 2}, {3}, {3}}
	for i, id := range calls {
		got, ok := invocationPrereqs(loaded, id)
		if !ok || !slices.Equal(got, wantPrereqs[i]) {
			t.Errorf("call[%d] prerequisites = %v (%v), want %v", i, got, ok, wantPrereqs[i])
		}
	}

	// Turn 2 receives all 5 results in canonical response order.
	results := toolResults(log.all()[1])
	if len(results) != 5 {
		t.Fatalf("Turn 2 tool results = %d, want 5", len(results))
	}
	for i, r := range results {
		wantID := "c" + string(rune('1'+i))
		if r.ProviderCallID != wantID {
			t.Errorf("results[%d].ProviderCallID = %q, want %q", i, r.ProviderCallID, wantID)
		}
	}
}

func TestToolConcurrentErrorsCaptureFailedAndReload(t *testing.T) {
	t.Run("fatal sibling execute error", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		inv, log := turns(callsResponse(
			requested("c1", "read", `{}`),
			requested("c2", "read", `{}`),
			requested("c3", "write", `{}`),
		))
		exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
			if in.Call.Name() == "read" {
				return toolexec.ConcurrencyParallelRead
			}
			return toolexec.ConcurrencySerial
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				return toolexec.Outcome{}, errExecute
			case 2:
				close(r2Entered)
				<-r1Entered
				<-ctx.Done()
				return textOutcome(session.ToolReturnSuccess, "r2-clean"), nil
			default:
				return toolexec.Outcome{}, errors.New("M3 must not run")
			}
		}

		p := newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("err"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, errExecute) || res.EndReason != session.RunEndedError || res.ToolCalls != 2 {
			t.Fatalf("Run.Wait() = %+v, %v", res, err)
		}
		if len(log.all()) != 1 {
			t.Fatalf("model turns = %d, want 1", len(log.all()))
		}
		loaded := p.loaded(t, p.sid)
		calls := requestedCalls(loaded)[0]
		requireDisposition(t, loaded, calls[0], indeterminateDisposition(session.ToolIndeterminateOther))
		requireDisposition(t, loaded, calls[1], textOutcome(session.ToolReturnSuccess, "r2-clean"))
		requireDisposition(t, loaded, calls[2], notInvokedDisposition(session.ToolNotInvokedOther))
	})

	t.Run("capture failed bulk closeout", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		inv, _ := turns(callsResponse(
			requested("c1", "read", `{}`),
			requested("c2", "read", `{}`),
			requested("c3", "write", `{}`),
		))
		exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
			if in.Call.Name() == "read" {
				return toolexec.ConcurrencyParallelRead
			}
			return toolexec.ConcurrencySerial
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				return toolexec.Outcome{}, nil // invalid -> ErrCaptureFailed
			case 2:
				close(r2Entered)
				<-r1Entered
				<-ctx.Done()
				return textOutcome(session.ToolReturnSuccess, "r2"), nil
			default:
				return toolexec.Outcome{}, errors.New("M3 must not run")
			}
		}

		p := newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("cap"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, toolexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed {
			t.Fatalf("Run.Wait() = %+v, %v", res, err)
		}
		loaded := p.loaded(t, p.sid)
		var sawBulk bool
		for r := range loaded.Records() {
			if end, ok := r.RunEnded(); ok {
				sawBulk = end.BulkToolCloseout()
			}
		}
		if !sawBulk {
			t.Fatal("expected RunEnded with BulkToolCloseout == true")
		}
	})

	t.Run("invalid concurrency fails closed with zero tool commits", func(t *testing.T) {
		inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
		exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
			return toolexec.Concurrency(77)
		})
		p := newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("bad-class"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, toolexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed {
			t.Fatalf("Run.Wait() = %+v, %v", res, err)
		}
		invs, disps := toolFacts(p.loaded(t, p.sid))
		if invs != 0 || disps != 0 {
			t.Fatalf("toolFacts = (%d, %d), want (0, 0)", invs, disps)
		}
	})

	t.Run("reload required drains sibling admissions for immediate Reload", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
		var p *prepared
		exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
			return toolexec.ConcurrencyParallelRead
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				p.commitBehind(t, p.sid)
				return textOutcome(session.ToolReturnSuccess, "r1"), nil
			case 2:
				close(r2Entered)
				<-r1Entered
				<-ctx.Done()
				return textOutcome(session.ToolReturnSuccess, "r2"), nil
			default:
				return toolexec.Outcome{}, errors.New("unexpected")
			}
		}

		p = newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("reload"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(context.Background())
		if err == nil || !res.ReloadRequired {
			t.Fatalf("Run.Wait() = %+v, %v; want ReloadRequired", res, err)
		}
		if err := p.rt.Reload(context.Background()); err != nil {
			t.Fatalf("immediate rt.Reload() = %v; want nil (lingering Admission would return ErrBusy)", err)
		}
	})
}

func TestToolConcurrentCancelRunningAndWhilePaused(t *testing.T) {
	// A mixed wave: R1 returns cleanly, R2 is in flight, and serial M3 never
	// starts. The signal decides every reason, never mixing cancelled and
	// interrupted dispositions. R2 returns its context's cause, which under
	// Shutdown matches ErrGroupShuttingDown and must not skip the closeout.
	for _, signal := range []string{"cancel", "shutdown"} {
		t.Run(signal+" while running", func(t *testing.T) {
			r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
			var r2Cause error
			inv, log := turns(callsResponse(
				requested("c1", "read", `{}`),
				requested("c2", "read", `{}`),
				requested("c3", "write", `{}`),
			))
			exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
				if in.Call.Name() == "read" {
					return toolexec.ConcurrencyParallelRead
				}
				return toolexec.ConcurrencySerial
			})
			exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				switch in.Invocation.CallID().RequestRelative() {
				case 1:
					close(r1Entered)
					<-r2Entered
					<-ctx.Done()
					return textOutcome(session.ToolReturnSuccess, "r1-clean"), nil
				case 2:
					close(r2Entered)
					<-r1Entered
					<-ctx.Done()
					r2Cause = context.Cause(ctx)
					return toolexec.Outcome{}, r2Cause
				default:
					return toolexec.Outcome{}, errors.New("M3 must not run")
				}
			}

			p := newToolRuntime(t, inv, exec)
			run, err := p.rt.StartRun(userRun("cancel"))
			if err != nil {
				t.Fatal(err)
			}
			waitSignal(t, r1Entered, "R1 entry")
			waitSignal(t, r2Entered, "R2 entry")
			shutdown := signal == "shutdown"
			reason, indeterminate, notInvoked, wantErr := session.RunEndedCancelled, session.ToolIndeterminateCancelled, session.ToolNotInvokedCancelled, cancelledErr
			shut := make(chan error, 1)
			if shutdown {
				reason, indeterminate, notInvoked, wantErr = session.RunEndedInterrupted, session.ToolIndeterminateExecutorLost, session.ToolNotInvokedInterrupted, shutdownErr
				go func() { shut <- p.rt.Shutdown(context.Background()) }()
			} else if err := run.Cancel(); err != nil {
				t.Fatalf("run.Cancel() = %v", err)
			}
			res, err := run.Wait(context.Background())
			if !wantErr(err) || res.EndReason != reason || res.Stage != sessionruntime.RunStageCompleted || res.ToolCalls != 2 {
				t.Fatalf("Run.Wait() = %+v, %v", res, err)
			}
			requireSignalCause(t, r2Cause, shutdown)
			if len(log.all()) != 1 {
				t.Fatalf("model turns = %d, want 1", len(log.all()))
			}
			loaded := p.loaded(t, p.sid)
			calls := requestedCalls(loaded)[0]
			requireDisposition(t, loaded, calls[0], textOutcome(session.ToolReturnSuccess, "r1-clean"))
			requireDisposition(t, loaded, calls[1], indeterminateDisposition(indeterminate))
			requireDisposition(t, loaded, calls[2], notInvokedDisposition(notInvoked))
			requireEnded(t, loaded, res.RunID, reason)
			if shutdown {
				if err := receive(t, shut); err != nil {
					t.Fatalf("Shutdown() = %v", err)
				}
			}
		})
	}

	t.Run("cancel while paused immediately signals running sibling", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		r2Canceled := make(chan struct{})
		var p *prepared
		inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
		exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
			return toolexec.ConcurrencyParallelRead
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				p.store.setHook(failAppend)
				return textOutcome(session.ToolReturnSuccess, "r1"), nil
			case 2:
				close(r2Entered)
				<-r1Entered
				<-ctx.Done()
				close(r2Canceled)
				return toolexec.Outcome{}, ctx.Err()
			default:
				return toolexec.Outcome{}, errors.New("unexpected")
			}
		}

		p = newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("pause-cancel"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
		}

		// Cancel while paused MUST immediately cancel R2's Admission.Context().
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		waitSignal(t, r2Canceled, "R2 cancellation while run is paused")

		p.store.setHook(nil)
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || res.ToolCalls != 2 {
			t.Fatalf("Wait() after RetryCommit = %+v, %v", res, err)
		}
		loaded := p.loaded(t, p.sid)
		calls := requestedCalls(loaded)[0]
		requireDisposition(t, loaded, calls[0], textOutcome(session.ToolReturnSuccess, "r1"))
		requireDisposition(t, loaded, calls[1], indeterminateDisposition(session.ToolIndeterminateCancelled))
		requireEnded(t, loaded, res.RunID, session.RunEndedCancelled)
	})
}

func TestToolConcurrentPauseRetryStoppingAndShutdown(t *testing.T) {
	t.Run("pause and retry completes turn 2 without duplicate invocation", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		releaseR2, r2Exited := make(chan struct{}), make(chan struct{})
		var p *prepared
		inv, _ := turns(
			callsResponse(
				requested("c1", "read", `{}`),
				requested("c2", "read", `{}`),
				requested("c3", "write", `{}`),
			),
			&session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: []session.ResponseItem{
				{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("finished")}}}},
			}},
		)
		exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
			if in.Call.Name() == "read" {
				return toolexec.ConcurrencyParallelRead
			}
			return toolexec.ConcurrencySerial
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				p.store.setHook(lostAckAppend)
				return textOutcome(session.ToolReturnSuccess, "r1"), nil
			case 2:
				close(r2Entered)
				<-r1Entered
				defer close(r2Exited)
				<-releaseR2
				if ctx.Err() != nil {
					t.Errorf("R2 canceled while paused: %v", ctx.Err())
				}
				return textOutcome(session.ToolReturnSuccess, "r2"), nil
			default:
				return textOutcome(session.ToolReturnSuccess, "m3"), nil
			}
		}

		p = newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("pause-retry"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
		}

		// R2 completes and releases its Admission while run is paused.
		close(releaseR2)
		waitSignal(t, r2Exited, "R2 exit while paused")

		p.store.setHook(nil)
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedCompleted || res.ToolCalls != 3 || res.ModelSteps != 2 {
			t.Fatalf("Wait() after RetryCommit = %+v, %v", res, err)
		}
		loaded := p.loaded(t, p.sid)
		for _, id := range requestedCalls(loaded)[0] {
			if exec.preparesFor(id) != 1 || exec.executesFor(id) != 1 {
				t.Errorf("call %v counts prepare=%d execute=%d, want 1/1", id, exec.preparesFor(id), exec.executesFor(id))
			}
		}
	})

	t.Run("stopping state preserved across pause skips later calls", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		r1Settled := make(chan struct{})
		var p *prepared
		inv, log := turns(callsResponse(
			requested("c1", "read", `{}`),
			requested("c2", "read", `{}`),
			requested("c3", "write", `{}`),
		))
		exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
			if in.Call.Name() == "read" {
				return toolexec.ConcurrencyParallelRead
			}
			return toolexec.ConcurrencySerial
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				return toolexec.Outcome{}, errExecute
			case 2:
				close(r2Entered)
				<-r1Entered
				<-ctx.Done()
				<-r1Settled
				p.store.setHook(failAppend)
				return textOutcome(session.ToolReturnSuccess, "r2-clean"), nil
			default:
				return toolexec.Outcome{}, errors.New("M3 must not run after stop")
			}
		}

		p = newToolRuntime(t, inv, exec)
		_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
		t.Cleanup(sub.Close)
		go func() {
			var r1ID session.RequestedCallID
			for {
				ev, err := sub.Next(context.Background())
				if err != nil {
					return
				}
				if ev.Kind != sessionruntime.EventCommitted {
					continue
				}
				snap := ev.Committed.Snapshot
				if r1ID == (session.RequestedCallID{}) {
					if rc := requestedCalls(snap); len(rc) == 1 && len(rc[0]) >= 1 {
						r1ID = rc[0][0]
					}
				}
				if r1ID != (session.RequestedCallID{}) {
					if _, ok := dispositionOf(snap, r1ID); ok {
						close(r1Settled)
						return
					}
				}
			}
		}()

		run, err := p.rt.StartRun(userRun("stop-pause"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
		}

		p.store.setHook(nil)
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, errExecute) || res.EndReason != session.RunEndedError || res.ToolCalls != 2 {
			t.Fatalf("Wait() after RetryCommit = %+v, %v", res, err)
		}
		if len(log.all()) != 1 {
			t.Fatalf("model turns = %d, want 1", len(log.all()))
		}
		loaded := p.loaded(t, p.sid)
		calls := requestedCalls(loaded)[0]
		if exec.preparesFor(calls[2]) != 0 {
			t.Fatal("M3 was prepared despite stopping across pause")
		}
		requireDisposition(t, loaded, calls[2], notInvokedDisposition(session.ToolNotInvokedOther))
	})

	t.Run("shutdown drains paused sibling cleanly", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		r2Exited := make(chan struct{})
		var p *prepared
		inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
		exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
			return toolexec.ConcurrencyParallelRead
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				p.store.setHook(failAppend)
				return textOutcome(session.ToolReturnSuccess, "r1"), nil
			case 2:
				close(r2Entered)
				<-r1Entered
				defer close(r2Exited)
				<-ctx.Done()
				return toolexec.Outcome{}, ctx.Err()
			default:
				return toolexec.Outcome{}, errors.New("unexpected")
			}
		}

		p = newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("shutdown-drain"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
		}
		if err := p.rt.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown() = %v, want nil", err)
		}
		select {
		case <-r2Exited:
		default:
			t.Fatal("Shutdown returned before paused sibling R2 finished draining")
		}
	})

	t.Run("shutdown expired drain returns ErrUnresolvedWork", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		releaseR2 := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseR2) }) })

		var p *prepared
		inv, _ := turns(callsResponse(requested("c1", "read", `{}`), requested("c2", "read", `{}`)))
		exec := newClassifyingToolExec(func(toolexec.ClassifyInput) toolexec.Concurrency {
			return toolexec.ConcurrencyParallelRead
		})
		exec.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.CallID().RequestRelative() {
			case 1:
				close(r1Entered)
				<-r2Entered
				p.store.setHook(failAppend)
				return textOutcome(session.ToolReturnSuccess, "r1"), nil
			case 2:
				close(r2Entered)
				<-r1Entered
				<-releaseR2 // blocks until released after expired drain
				return textOutcome(session.ToolReturnSuccess, "r2"), nil
			default:
				return toolexec.Outcome{}, errors.New("unexpected")
			}
		}

		p = newToolRuntime(t, inv, exec)
		run, err := p.rt.StartRun(userRun("shutdown-timeout"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.Wait(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Wait() = %v, want ErrAcceptanceUnknown", err)
		}
		expired, cancel := context.WithCancel(context.Background())
		cancel()
		err = p.rt.Shutdown(expired)
		if !errors.Is(err, sessiongate.ErrUnresolvedWork) {
			t.Fatalf("Shutdown(expired) = %v, want ErrUnresolvedWork", err)
		}
		releaseOnce.Do(func() { close(releaseR2) })
	})
}
