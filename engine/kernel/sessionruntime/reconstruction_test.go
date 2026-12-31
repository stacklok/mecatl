package sessionruntime_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// countingReadOnlyBackend wraps a lease-free Bind(0, sid) history.Backend to
// prove offline reconstruction performs zero storage appends without mutating
// the live runtime's instrumented storage map.
type countingReadOnlyBackend struct {
	history.Backend
	appends atomic.Int32
}

func (b *countingReadOnlyBackend) Append(ctx context.Context, id engineid.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	b.appends.Add(1)
	return b.Backend.Append(ctx, id, expected, c)
}

// newForbidInvoker returns a fixture invoker that fails immediately if any
// reconstruction or blocked-start path attempts a model invocation.
func newForbidInvoker() *invoker {
	return &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		return modelexec.Outcome{}, errors.New("unexpected model invocation during reconstruction")
	}}
}

// forbidToolExecutor fails immediately if any reconstruction or blocked-start
// path classifies, prepares, or executes a tool.
type forbidToolExecutor struct {
	classifies atomic.Int32
	prepares   atomic.Int32
	executes   atomic.Int32
}

func (f *forbidToolExecutor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	f.classifies.Add(1)
	return toolexec.ConcurrencySerial
}

func (f *forbidToolExecutor) Prepare(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
	f.prepares.Add(1)
	return toolexec.Preparation{}, errors.New("unexpected tool Prepare during reconstruction")
}

func (f *forbidToolExecutor) Execute(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
	f.executes.Add(1)
	return toolexec.Outcome{}, errors.New("unexpected tool Execute during reconstruction")
}

func (f *forbidToolExecutor) assertZeroCalls(t *testing.T) {
	t.Helper()
	if f.classifies.Load() != 0 || f.prepares.Load() != 0 || f.executes.Load() != 0 {
		t.Fatalf("forbidToolExecutor called: classify=%d prepare=%d execute=%d",
			f.classifies.Load(), f.prepares.Load(), f.executes.Load())
	}
}

// offlineLoadSnapshot reconstructs sid via the lease-free read-only path:
// LookupGroup -> OpenGroup -> Bind(0, sid) -> history.New -> session.LoadSnapshot.
// It verifies zero appends during load and that Bind(0, sid) rejects writes.
func offlineLoadSnapshot(t *testing.T, store *mem.Store, sid sessionid.SessionID, histPolicy history.Policy, sessPolicy session.Policy) session.Snapshot {
	t.Helper()
	ctx := context.Background()
	gid, err := store.LookupGroup(ctx, sid.ResourceID())
	if err != nil {
		t.Fatalf("LookupGroup(%v) = %v", sid, err)
	}
	gb, err := store.OpenGroup(ctx, gid)
	if err != nil {
		t.Fatalf("OpenGroup(%v) = %v", gid, err)
	}
	raw := gb.Bind(0, sid.ResourceID())
	if _, err := raw.Append(ctx, sid.ResourceID(), history.CommitRef{}, history.ByteCommit{}); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Bind(0).Append() = %v, want groupstorage.ErrInvalid", err)
	}
	wrapped := &countingReadOnlyBackend{Backend: raw}
	h, err := history.New(wrapped, histPolicy)
	if err != nil {
		t.Fatalf("history.New() = %v", err)
	}
	snap, err := session.LoadSnapshot(ctx, h, sid, sessPolicy)
	if err != nil {
		t.Fatalf("session.LoadSnapshot() = %v", err)
	}
	if wrapped.appends.Load() != 0 {
		t.Fatalf("LoadSnapshot performed %d appends, want 0", wrapped.appends.Load())
	}
	return snap
}

// coldLoadRuntime discovers sid's group through LookupGroup and loads it into a
// fresh Manager and Group without writing to storage.
func coldLoadRuntime(t *testing.T, h *host, store *storage, sid sessionid.SessionID, inv modelexec.Invoker, exec toolexec.Executor) (*resourcegroup.Manager, *resourcegroup.Group, *sessionruntime.SessionRuntime) {
	t.Helper()
	ctx := context.Background()
	gid, err := h.store.LookupGroup(ctx, sid.ResourceID())
	if err != nil {
		t.Fatalf("LookupGroup(%v) = %v", sid, err)
	}
	m := h.manager(t)
	g, err := m.Load(ctx, gid)
	if err != nil {
		t.Fatalf("fresh Manager.Load(%v) = %v", gid, err)
	}
	cfg := h.config()
	cfg.Invoker = inv
	cfg.ToolExecutor = exec
	cfg.Session.InstanceID = 99
	before := store.appends.Load()
	rt, err := sessionruntime.Load(ctx, g, sid, sessionruntime.StaticConfig(cfg))
	if err != nil {
		t.Fatalf("cold sessionruntime.Load(%v) = %v", sid, err)
	}
	if got := store.appends.Load(); got != before {
		t.Fatalf("cold sessionruntime.Load wrote %d appends, want 0", got-before)
	}
	return m, g, rt
}

// assertCleanSubscribe checks that Subscribe delivers wantSnap with no active
// run, no stale provisional tip, and zero buffered events.
func assertCleanSubscribe(t *testing.T, rt *sessionruntime.SessionRuntime, wantSnap session.Snapshot) {
	t.Helper()
	st, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe() = %v", err)
	}
	defer sub.Close()
	if !reflect.DeepEqual(st.Snapshot, wantSnap) {
		t.Fatal("Subscribe initial Snapshot differs from expected snapshot")
	}
	if st.ActiveRun != nil {
		t.Fatalf("Subscribe initial ActiveRun = %v, want nil", st.ActiveRun)
	}
	if st.Provisional != nil {
		t.Fatalf("Subscribe initial Provisional = %+v, want nil", st.Provisional)
	}
	if ev, err := sub.Next(canceledContext()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Subscribe delivered unexpected initial event: %+v, %v", ev, err)
	}
}

func usageWithCounters(input, output int64) *session.UsageReport {
	r := usageReport()
	r.Buckets[0].Counters.Input = new(input)
	r.Buckets[0].Counters.Output = new(output)
	return r
}

func TestReconstructCompletedMultiStepHistory(t *testing.T) {
	// Deterministic barriers for concurrent mid-run offline reads:
	//   1) During Turn 1 model invocation (pending ModelRequest).
	//   2) During Run 1 parallel read overlap (read_meta settled, read_file in flight,
	//      write_file & forbidden_op behind barrier).
	inv1Entered := make(chan struct{})
	inv1Release := make(chan struct{})
	var inv1Once sync.Once
	defer inv1Once.Do(func() { close(inv1Release) })

	r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
	releaseR1 := make(chan struct{})
	var r1Once sync.Once
	defer r1Once.Do(func() { close(releaseR1) })

	const (
		read1ReqArgs             = `{"path":"./raw-1","extra":1}`
		read1EffName             = "eff_read_file"
		read2ReqArgs             = `{"key":"raw-2"}`
		write3ReqArgs            = `{"path":"./out.txt","body":"raw"}`
		deny4ReqArgs             = `{"cmd":"rm"}`
		read2Out                 = "OUT_READ_2"
		write3Out                = "WROTE_OK"
		provisionalContentDelta  = "PROVISIONAL_CONTENT_DELTA"
		provisionalCallDelta     = "PROVISIONAL_CALL_DELTA"
		provisionalFinalDelta    = "PROVISIONAL_FINAL_DELTA"
		provisionalStatusSummary = "PROVISIONAL_STATUS_SUMMARY"
	)

	liveReqs := &requestLog{}
	// Use a custom Invoker so Turn 1 and Turn 2 can stream provisional deltas
	// while recording the exact live modelrequest.Request baseline.
	var turnCount atomic.Int32
	streamingInv := &streamRecordingInvoker{
		onInvoke: func(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			n := turnCount.Add(1)
			liveReqs.add(req)
			switch n {
			case 1:
				emit(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: 0, PartIndex: 0, Kind: session.ResponseContentOutput, Text: provisionalContentDelta}})
				emit(modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-read-1", Name: "read_file", Arguments: []byte(provisionalCallDelta)}})
				emit(modelexec.Progress{UsageSnapshot: usageWithCounters(90, 10)})
				emit(modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: provisionalStatusSummary}})
				close(inv1Entered)
				select {
				case <-inv1Release:
				case <-ctx.Done():
					return modelexec.Outcome{}, ctx.Err()
				}
				return modelexec.Outcome{
					Response: callsResponse(
						requested("call-read-1", "read_file", read1ReqArgs),
						requested("call-read-2", "read_meta", read2ReqArgs),
						requested("call-write-3", "write_file", write3ReqArgs),
						requested("call-deny-4", "forbidden_op", deny4ReqArgs),
					),
					Usage: usageWithCounters(100, 40),
				}, nil
			case 2:
				emit(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: 0, PartIndex: 0, Kind: session.ResponseContentOutput, Text: provisionalFinalDelta}})
				return modelexec.Outcome{
					Response: textResponse("run 1 complete"),
					Usage:    usageWithCounters(200, 60),
				}, nil
			case 3:
				return modelexec.Outcome{
					Response: textResponse("run 2 complete"),
					Usage:    usageWithCounters(50, 20),
				}, nil
			default:
				return modelexec.Outcome{}, errUnscripted
			}
		},
	}

	var execUnreleased atomic.Value
	exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
		switch in.Call.Name() {
		case "read_file", "read_meta":
			return toolexec.ConcurrencyParallelRead
		default:
			return toolexec.ConcurrencySerial
		}
	})
	exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		switch in.Call.Name() {
		case "read_file":
			return toolexec.Preparation{Invocation: &session.ToolInvocation{
				Name:      read1EffName,
				Arguments: value.Map{"path": value.String(effectivePath)},
			}}, nil
		case "read_meta":
			return toolexec.Preparation{Invocation: &session.ToolInvocation{
				Name:      "eff_read_meta",
				Arguments: value.Map{"key": value.String("normalized-2")},
			}}, nil
		case "write_file":
			return toolexec.Preparation{Invocation: &session.ToolInvocation{
				Name:      "eff_write_file",
				Arguments: value.Map{"path": value.String("/canonical/out.txt")},
			}}, nil
		case "forbidden_op":
			return toolexec.Preparation{NotInvoked: &session.ToolDisposition{
				NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPolicyRejected},
				Diagnostic: new("policy denied forbidden_op"),
			}}, nil
		default:
			return toolexec.Preparation{}, errors.New("unexpected tool in Prepare")
		}
	}
	exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		switch in.Invocation.Name() {
		case read1EffName:
			// Raw output stays private in executor state; only released output
			// and a scrubbed diagnostic leave the executor.
			execUnreleased.Store(unreleasedValue + ": raw output")
			close(r1Entered)
			<-r2Entered // proves real parallel overlap
			select {
			case <-releaseR1:
			case <-ctx.Done():
				return toolexec.Outcome{}, ctx.Err()
			}
			out := textOutcome(session.ToolReturnSuccess, releasedOutput)
			out.Diagnostic = new(scrubbedDiag)
			return out, nil
		case "eff_read_meta":
			close(r2Entered)
			<-r1Entered // proves real parallel overlap
			return textOutcome(session.ToolReturnSuccess, read2Out), nil
		case "eff_write_file":
			return textOutcome(session.ToolReturnSuccess, write3Out), nil
		default:
			return toolexec.Outcome{}, errors.New("unexpected tool in Execute")
		}
	}

	p := newToolRuntime(t, streamingInv, exec)
	cfg := p.config()
	_, liveSub, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
	if err != nil {
		t.Fatalf("live Subscribe() = %v", err)
	}
	defer liveSub.Close()

	// Start Run 1 asynchronously so we can run concurrent lease-free offline reads
	// while the live runtime holds the group lease and still has pending appends.
	run1Handle := startRun(t, p.rt, userRun("execute multi-step run 1"))
	run1Done := waitAsync(context.Background(), run1Handle)

	// Mid-run offline read #1: parked inside Turn 1 Invoke (pending ModelRequest).
	waitSignal(t, inv1Entered, "Turn 1 Invoke entered")
	midPendingSnap := offlineLoadSnapshot(t, p.h.store, p.sid, cfg.History, cfg.Session.Policy)
	if midPendingSnap.ActiveRun() == (session.RunID{}) {
		t.Fatal("mid-run pending snapshot reported idle ActiveRun")
	}
	midRun1ID := midPendingSnap.ActiveRun()
	pendingReqID, hasPending := midPendingSnap.PendingModelRequest()
	if !hasPending || pendingReqID == (session.ModelRequestID{}) {
		t.Fatalf("mid-run pending snapshot PendingModelRequest() = (%v, %t), want active request", pendingReqID, hasPending)
	}
	if rv, ok := midPendingSnap.RunByID(midRun1ID); !ok {
		t.Fatalf("mid-run pending snapshot missing RunByID(%v)", midRun1ID)
	} else if _, ended := rv.Ended(); ended {
		t.Fatal("mid-run pending snapshot reported Ended on active run")
	}
	midRecReq, err := modelrequest.Reconstruct(midPendingSnap, pendingReqID, testLimits())
	if err != nil {
		t.Fatalf("mid-run Reconstruct(%v) = %v", pendingReqID, err)
	}
	if want := liveReqs.all()[0].CID(); midRecReq.CID() != want {
		t.Fatalf("mid-run Reconstruct CID = %v, want %v", midRecReq.CID(), want)
	}
	// Drain liveSub while Turn 1 Invoke is still parked on inv1Release so the
	// ModelResponse commit cannot prune unread EventModelProgress deltas before
	// we observe them.
	subCtx, cancelSub := context.WithTimeout(context.Background(), testTimeout)
	defer cancelSub()
	var sawContent, sawCall, sawUsage, sawStatus bool
	for !sawContent || !sawCall || !sawUsage || !sawStatus {
		ev, err := liveSub.Next(subCtx)
		if err != nil {
			t.Fatalf("liveSub.Next() = %v waiting for provisional progress (content=%t call=%t usage=%t status=%t)", err, sawContent, sawCall, sawUsage, sawStatus)
		}
		if ev.Kind != sessionruntime.EventModelProgress {
			continue
		}
		switch p := ev.ModelProgress.Progress; {
		case p.ContentDelta != nil && p.ContentDelta.Text == provisionalContentDelta:
			sawContent = true
		case p.CallDelta != nil && string(p.CallDelta.Arguments) == provisionalCallDelta:
			sawCall = true
		case p.UsageSnapshot != nil:
			sawUsage = true
		case p.Status != nil && p.Status.Summary == provisionalStatusSummary:
			sawStatus = true
		}
	}
	inv1Once.Do(func() { close(inv1Release) })

	// Wait via live subscription for read_meta's ToolDisposition commit while
	// read_file remains parked in Execute.
	var r1CallID, r2CallID, w3CallID, d4CallID session.RequestedCallID
	for {
		ev, err := liveSub.Next(subCtx)
		if err != nil {
			t.Fatalf("liveSub.Next() = %v waiting for read_meta disposition", err)
		}
		if ev.Kind != sessionruntime.EventCommitted {
			continue
		}
		snap := ev.Committed.Snapshot
		if r1CallID == (session.RequestedCallID{}) {
			if rc := requestedCalls(snap); len(rc) == 1 && len(rc[0]) == 4 {
				r1CallID, r2CallID, w3CallID, d4CallID = rc[0][0], rc[0][1], rc[0][2], rc[0][3]
			}
		}
		if r2CallID != (session.RequestedCallID{}) {
			if _, ok := dispositionOf(snap, r2CallID); ok {
				break
			}
		}
	}

	// Mid-run offline read #2: partial tool progress while lease is actively held.
	midToolSnap := offlineLoadSnapshot(t, p.h.store, p.sid, cfg.History, cfg.Session.Policy)
	if midToolSnap.ActiveRun() != midRun1ID {
		t.Fatalf("mid-tool ActiveRun() = %v, want %v", midToolSnap.ActiveRun(), midRun1ID)
	}
	if got, ok := midToolSnap.PendingModelRequest(); ok {
		t.Fatalf("mid-tool PendingModelRequest() = (%v, true), want false", got)
	}
	midRunView, ok := midToolSnap.RunByID(midRun1ID)
	if !ok {
		t.Fatalf("mid-tool missing RunByID(%v)", midRun1ID)
	}
	if _, ended := midRunView.Ended(); ended {
		t.Fatal("mid-tool active run reported Ended")
	}
	midCalls := midRunView.ToolCalls()
	if c2, ok := midCalls.ByID(r2CallID); !ok {
		t.Fatal("mid-tool missing read_meta")
	} else if st, settled := c2.Settlement(); !settled || st.Category() != session.ToolSettlementReturned {
		t.Fatalf("mid-tool read_meta settlement = (%v, %t), want Returned", st.Category(), settled)
	}
	if c1, ok := midCalls.ByID(r1CallID); !ok {
		t.Fatal("mid-tool missing read_file")
	} else {
		if _, hasInv := c1.Invocation(); !hasInv {
			t.Fatal("mid-tool read_file missing accepted invocation")
		}
		if _, hasDisp := c1.Disposition(); hasDisp {
			t.Fatal("mid-tool read_file unexpectedly has disposition while blocked")
		}
		if _, settled := c1.Settlement(); settled {
			t.Fatal("mid-tool read_file unexpectedly settled while blocked")
		}
	}
	for _, laterID := range []session.RequestedCallID{w3CallID, d4CallID} {
		if c, ok := midCalls.ByID(laterID); !ok {
			t.Fatalf("mid-tool missing %v", laterID)
		} else if _, hasInv := c.Invocation(); hasInv {
			t.Fatalf("mid-tool barriered call %v unexpectedly invoked", laterID)
		}
	}
	if rec, err := modelrequest.Reconstruct(midToolSnap, pendingReqID, testLimits()); err != nil || rec.CID() != liveReqs.all()[0].CID() {
		t.Fatalf("mid-tool Reconstruct(%v) = (%v, %v)", pendingReqID, rec.CID(), err)
	}

	// Release read_file so Run 1 finishes write_file, forbidden_op, Turn 2, and RunEnded.
	r1Once.Do(func() { close(releaseR1) })
	out1 := receive(t, run1Done)
	if out1.err != nil || out1.res.EndReason != session.RunEndedCompleted {
		t.Fatalf("Run 1 = (%+v, %v), want completed", out1.res, out1.err)
	}
	run1ID := out1.res.RunID
	snapAfterRun1 := p.snapshot(t)
	usagesAfterRun1 := snapAfterRun1.Usages()
	if usagesAfterRun1.Len() != 2 {
		t.Fatalf("usages after Run 1 = %d, want 2", usagesAfterRun1.Len())
	}
	turn1UsageID := usagesAfterRun1.At(0).ID()

	// Between runs: out-of-band Commit updating ModelBinding, UserInstructions,
	// and replacing Turn 1's UsageReport.
	updatedBinding := session.ModelBinding{Route: "test-v2", APIFlavor: "test-api-v2", Model: "test-model-v2"}
	updatedUserInstructions := session.UserInstructions{Blocks: []session.InstructionBlock{{
		Key:    "test/user",
		Parts:  []session.ContentPart{{Text: new("updated user instructions")}},
		Source: session.ContentSource{Description: "test"},
	}}}
	replacedTurn1Usage := usageWithCounters(100, 42)
	if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceModelBinding(updatedBinding); err != nil {
			return err
		}
		if err := a.ReplaceUserInstructions(updatedUserInstructions); err != nil {
			return err
		}
		return a.ReplaceUsage(turn1UsageID, *replacedTurn1Usage)
	}); err != nil {
		t.Fatalf("between-runs Commit() = %v", err)
	}

	// Run 2 under updated binding and user instructions.
	out2, err := runWait(p.rt, userRun("execute run 2 under updated context"))
	if err != nil || out2.EndReason != session.RunEndedCompleted {
		t.Fatalf("Run 2 = (%+v, %v), want completed", out2, err)
	}
	run2ID := out2.RunID

	// Record live idle baseline, then shut down and discard original runtime/group/manager.
	liveSnap := p.snapshot(t)
	recordedReqs := liveReqs.all()
	if len(recordedReqs) != 3 {
		t.Fatalf("recorded live requests = %d, want 3", len(recordedReqs))
	}
	if liveSnap.ActiveRun() != (session.RunID{}) || liveSnap.RunCount() != 2 {
		t.Fatalf("live idle baseline: active=%v runs=%d", liveSnap.ActiveRun(), liveSnap.RunCount())
	}
	liveSub.Close()
	if err := p.m.Shutdown(context.Background()); err != nil {
		t.Fatalf("original Manager.Shutdown() = %v", err)
	}

	assertCompletedFidelity := func(t *testing.T, label string, snap session.Snapshot) {
		t.Helper()
		if !reflect.DeepEqual(snap, liveSnap) {
			t.Fatalf("%s: reconstructed Snapshot differs from live baseline", label)
		}
		if snap.Head() != liveSnap.Head() || !snap.Created() || snap.ActiveRun() != (session.RunID{}) {
			t.Fatalf("%s: head/created/active mismatch: head=%v created=%t active=%v", label, snap.Head(), snap.Created(), snap.ActiveRun())
		}
		if req, ok := snap.PendingModelRequest(); ok {
			t.Fatalf("%s: idle PendingModelRequest() = (%v, true)", label, req)
		}
		if snap.RunCount() != 2 {
			t.Fatalf("%s: RunCount() = %d, want 2", label, snap.RunCount())
		}

		// Verify RunByID and RunView.Ended for both runs.
		for _, rid := range []session.RunID{run1ID, run2ID} {
			rv, ok := snap.RunByID(rid)
			if !ok || rv.ID() != rid {
				t.Fatalf("%s: RunByID(%v) = (%v, %t)", label, rid, rv.ID(), ok)
			}
			ev, ended := rv.Ended()
			if !ended || ev.RunID() != rid || ev.Reason() != session.RunEndedCompleted || ev.BulkToolCloseout() {
				t.Fatalf("%s: run %v Ended() = (%+v, %t), want completed non-bulk", label, rid, ev, ended)
			}
		}

		// Verify every ToolCallView in Run 1.
		rv1, _ := snap.RunByID(run1ID)
		tcView := rv1.ToolCalls()
		if tcView.Len() != 4 {
			t.Fatalf("%s: Run 1 ToolCalls.Len() = %d, want 4", label, tcView.Len())
		}

		// Call 1: read_file (differing requested vs effective args, released output, scrubbed diagnostic, zero unreleased leakage).
		c1, ok := tcView.ByID(r1CallID)
		if !ok {
			t.Fatalf("%s: missing call 1", label)
		}
		if c1.RequestedCall().Name() != "read_file" || string(c1.RequestedCall().Arguments().Copy()) != read1ReqArgs {
			t.Fatalf("%s: call 1 requested = (%q, %q)", label, c1.RequestedCall().Name(), string(c1.RequestedCall().Arguments().Copy()))
		}
		inv1, ok := c1.Invocation()
		if !ok || inv1.Name() != read1EffName || inv1.Arguments().Len() != 1 || !inv1.MutableClone().Arguments.Equal(value.Map{"path": value.String(effectivePath)}) {
			t.Fatalf("%s: call 1 effective invocation mismatch: ok=%t name=%q", label, ok, inv1.Name())
		}
		disp1, ok := c1.Disposition()
		if !ok {
			t.Fatalf("%s: call 1 missing disposition", label)
		}
		if diag, hasDiag := disp1.Diagnostic(); !hasDiag || diag != scrubbedDiag {
			t.Fatalf("%s: call 1 diagnostic = (%q, %t), want %q", label, diag, hasDiag, scrubbedDiag)
		}
		ret1, ok := disp1.Returned()
		if !ok || ret1.Status() != session.ToolReturnSuccess || ret1.Output().Parts().Len() != 1 {
			t.Fatalf("%s: call 1 returned mismatch", label)
		}
		if part, ok := ret1.Output().Parts().At(0).Content(); !ok {
			t.Fatalf("%s: call 1 output part missing content", label)
		} else if txt, ok := part.Text(); !ok || txt != releasedOutput {
			t.Fatalf("%s: call 1 output text = (%q, %t), want %q", label, txt, ok, releasedOutput)
		}
		if st, settled := c1.Settlement(); !settled || st.Category() != session.ToolSettlementReturned {
			t.Fatalf("%s: call 1 settlement = (%v, %t)", label, st.Category(), settled)
		}

		// Call 2: read_meta.
		c2, ok := tcView.ByID(r2CallID)
		if !ok || c2.RequestedCall().Name() != "read_meta" || string(c2.RequestedCall().Arguments().Copy()) != read2ReqArgs {
			t.Fatalf("%s: call 2 requested mismatch", label)
		}
		if inv2, ok := c2.Invocation(); !ok || inv2.Name() != "eff_read_meta" {
			t.Fatalf("%s: call 2 invocation mismatch: ok=%t name=%q", label, ok, inv2.Name())
		}
		if st, settled := c2.Settlement(); !settled || st.Category() != session.ToolSettlementReturned {
			t.Fatalf("%s: call 2 settlement = (%v, %t)", label, st.Category(), settled)
		}

		// Call 3: write_file behind serial barrier (Prerequisites = [1, 2]).
		c3, ok := tcView.ByID(w3CallID)
		if !ok || c3.RequestedCall().Name() != "write_file" || string(c3.RequestedCall().Arguments().Copy()) != write3ReqArgs {
			t.Fatalf("%s: call 3 requested mismatch", label)
		}
		if prereqs, ok := invocationPrereqs(snap, w3CallID); !ok || !slices.Equal(prereqs, []uint64{1, 2}) {
			t.Fatalf("%s: call 3 prerequisites = (%v, %t), want [1 2]", label, prereqs, ok)
		}
		if st, settled := c3.Settlement(); !settled || st.Category() != session.ToolSettlementReturned {
			t.Fatalf("%s: call 3 settlement = (%v, %t)", label, st.Category(), settled)
		}

		// Call 4: forbidden_op policy-rejected NotInvoked.
		c4, ok := tcView.ByID(d4CallID)
		if !ok || c4.RequestedCall().Name() != "forbidden_op" || string(c4.RequestedCall().Arguments().Copy()) != deny4ReqArgs {
			t.Fatalf("%s: call 4 requested mismatch", label)
		}
		if _, hasInv := c4.Invocation(); hasInv {
			t.Fatalf("%s: policy-rejected call 4 unexpectedly has invocation", label)
		}
		disp4, ok := c4.Disposition()
		if !ok {
			t.Fatalf("%s: call 4 missing disposition", label)
		}
		if ni, ok := disp4.NotInvoked(); !ok || ni.Reason() != session.ToolNotInvokedPolicyRejected {
			t.Fatalf("%s: call 4 NotInvoked = (%v, %t), want PolicyRejected", label, ni.Reason(), ok)
		}
		if st, settled := c4.Settlement(); !settled || st.Category() != session.ToolSettlementNotInvoked {
			t.Fatalf("%s: call 4 settlement = (%v, %t)", label, st.Category(), settled)
		}

		// Verify Usages(): 3 definitions, with Turn 1 reflecting the out-of-band ReplaceUsage.
		usages := snap.Usages()
		if usages.Len() != 3 {
			t.Fatalf("%s: Usages().Len() = %d, want 3", label, usages.Len())
		}
		wantOutputs := []int64{42, 60, 20}
		for i, wantOut := range wantOutputs {
			entry := usages.At(i)
			gotOut, ok := entry.Report().Buckets().At(0).Counters().Output()
			if !ok || gotOut != wantOut {
				t.Fatalf("%s: usage[%d] output = (%d, %t), want %d", label, i, gotOut, ok, wantOut)
			}
		}

		// Verify latest ModelBinding and UserInstructions.
		if mb, ok := snap.ModelBinding(); !ok || !mb.MutableClone().Equal(updatedBinding) {
			t.Fatalf("%s: latest ModelBinding mismatch: ok=%t", label, ok)
		}
		if ui, ok := snap.UserInstructions(); !ok || !ui.MutableClone().Equal(updatedUserInstructions) {
			t.Fatalf("%s: latest UserInstructions mismatch: ok=%t", label, ok)
		}

		// Verify modelrequest.Reconstruct CID equality and model-visible projection
		// across every turn in both runs.
		reqIDs := modelRequestIDs(snap)
		if len(reqIDs) != len(recordedReqs) {
			t.Fatalf("%s: ModelRequest count = %d, want %d", label, len(reqIDs), len(recordedReqs))
		}
		reconstructed := make([]modelrequest.Request, len(reqIDs))
		for i, reqID := range reqIDs {
			rec, err := modelrequest.Reconstruct(snap, reqID, testLimits())
			if err != nil {
				t.Fatalf("%s: Reconstruct(%v) = %v", label, reqID, err)
			}
			if rec.CID() != recordedReqs[i].CID() {
				t.Fatalf("%s: Reconstruct(%v) CID = %v, want %v", label, reqID, rec.CID(), recordedReqs[i].CID())
			}
			reconstructed[i] = rec
		}
		// Turn 1 uses the initial model binding and has no updated user instructions yet.
		requireContains(t, label+" turn 1 request", requestBytes(t, reconstructed[0]),
			[]string{"test-model"},
			[]string{"test-model-v2", "updated user instructions"})
		// Turn 2 projects only original requested args and released output—never
		// scrubbed diagnostics, unreleased executor state, or effective intent.
		requireContains(t, label+" turn 2 request", requestBytes(t, reconstructed[1]),
			[]string{"./raw-1", releasedOutput},
			[]string{scrubbedDiag, unreleasedValue, effectivePath, read1EffName})
		// Run 2 projects the updated binding and user instructions committed between runs.
		requireContains(t, label+" turn 3 request", requestBytes(t, reconstructed[2]),
			[]string{"test-model-v2", "updated user instructions"},
			[]string{unreleasedValue})
	}

	// Prove the executor actually held private unreleased output, and that durable
	// history retains effective intent + scrubbed diagnostic while excluding both
	// unreleased private data and streamed provisional deltas.
	if got, _ := execUnreleased.Load().(string); !strings.Contains(got, unreleasedValue) {
		t.Fatalf("executor did not hold unreleased output: %q", got)
	}
	requireContains(t, "durable history", durableBytes(t, p),
		[]string{"./raw-1", read1EffName, effectivePath, releasedOutput, scrubbedDiag},
		[]string{unreleasedValue, provisionalContentDelta, provisionalCallDelta, provisionalFinalDelta, provisionalStatusSummary})

	// Path 1: Offline lease-free read-only reconstruction.
	offlineSnap := offlineLoadSnapshot(t, p.h.store, p.sid, cfg.History, cfg.Session.Policy)
	assertCompletedFidelity(t, "offline", offlineSnap)

	// Path 2a: Cold live-runtime handoff with Config.Invoker == nil.
	t.Run("cold_runtime_nil_invoker", func(t *testing.T) {
		m, _, rt := coldLoadRuntime(t, p.h, p.store, p.sid, nil, nil)
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot() = %v", err)
		}
		assertCompletedFidelity(t, "cold-nil-invoker", snap)
		if active, ok := rt.ActiveRun(); ok || active != nil {
			t.Fatalf("ActiveRun() = (%v, %t), want (nil, false)", active, ok)
		}
		assertCleanSubscribe(t, rt, liveSnap)

		before := p.store.appends.Load()
		if run, err := rt.StartRun(userRun("refused without invoker")); run != nil || !errors.Is(err, sessionruntime.ErrNoInvoker) {
			t.Fatalf("StartRun(nil Invoker) = (%v, %v), want (nil, ErrNoInvoker)", run, err)
		}
		if err := m.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		if got := p.store.appends.Load(); got != before {
			t.Fatalf("nil-Invoker runtime wrote %d appends, want 0", got-before)
		}
	})

	// Path 2b: Cold live-runtime handoff with fail-on-invocation Invoker and ToolExecutor.
	t.Run("cold_runtime_forbid_executors", func(t *testing.T) {
		forbidInv := newForbidInvoker()
		forbidExec := &forbidToolExecutor{}
		m, _, rt := coldLoadRuntime(t, p.h, p.store, p.sid, forbidInv, forbidExec)
		before := p.store.appends.Load()
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot() = %v", err)
		}
		assertCompletedFidelity(t, "cold-forbid-executors", snap)
		if active, ok := rt.ActiveRun(); ok || active != nil {
			t.Fatalf("ActiveRun() = (%v, %t), want (nil, false)", active, ok)
		}
		assertCleanSubscribe(t, rt, liveSnap)
		if err := m.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		if got := p.store.appends.Load(); got != before {
			t.Fatalf("cold runtime wrote %d appends, want 0", got-before)
		}
		if forbidInv.calls.Load() != 0 {
			t.Fatalf("forbidInvoker called %d times, want 0", forbidInv.calls.Load())
		}
		forbidExec.assertZeroCalls(t)
	})
}

// streamRecordingInvoker wraps a callback with full emit support.
type streamRecordingInvoker struct {
	onInvoke func(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error)
}

func (s *streamRecordingInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	return s.onInvoke(ctx, req, emit)
}

func TestReconstructIncompletePrefixes(t *testing.T) {
	// verifyIncomplete runs the shared offline + cold-runtime reconstruction
	// checks over a discarded live composition whose storage head holds an
	// unclosed run. When liveBaseline is non-nil, offline and cold snapshots
	// must also match that pre-lease-loss live snapshot verbatim.
	verifyIncomplete := func(t *testing.T, p *prepared, wantRun session.RunID, liveBaseline *session.Snapshot, checkPrefix func(t *testing.T, label string, snap session.Snapshot)) {
		t.Helper()
		cfg := p.config()
		// Shut down and discard the original lease-lost manager (ignoring its
		// expected lease-loss/unresolved-work error), reset fault flags, and
		// expire its lease so a fresh Manager can take over cleanly.
		_ = p.m.Shutdown(context.Background())
		p.store.setHook(nil)
		p.store.superseded.Store(false)
		p.h.clock.Advance(leaseDuration)

		// Path 1: Offline lease-free read-only reconstruction.
		offlineSnap := offlineLoadSnapshot(t, p.h.store, p.sid, cfg.History, cfg.Session.Policy)
		if liveBaseline != nil && !reflect.DeepEqual(offlineSnap, *liveBaseline) {
			t.Fatal("offline Snapshot differs from pre-lease-loss live Snapshot")
		}
		if offlineSnap.ActiveRun() != wantRun || wantRun == (session.RunID{}) {
			t.Fatalf("offline ActiveRun() = %v, want %v", offlineSnap.ActiveRun(), wantRun)
		}
		if rv, ok := offlineSnap.RunByID(wantRun); !ok {
			t.Fatalf("offline missing RunByID(%v)", wantRun)
		} else if _, ended := rv.Ended(); ended {
			t.Fatal("offline incomplete run unexpectedly reported Ended")
		}
		checkPrefix(t, "offline", offlineSnap)

		// Path 2: Cold live-runtime handoff with fail-on-invocation executors.
		forbidInv := newForbidInvoker()
		forbidExec := &forbidToolExecutor{}
		m, g, rt := coldLoadRuntime(t, p.h, p.store, p.sid, forbidInv, forbidExec)
		appendsAfterLoad := p.store.appends.Load()

		coldSnap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("cold Snapshot() = %v", err)
		}
		if !reflect.DeepEqual(coldSnap, offlineSnap) {
			t.Fatal("cold Snapshot differs from offline Snapshot")
		}
		checkPrefix(t, "cold-runtime", coldSnap)

		// Before StartRun: ActiveRun is false and Subscribe is clean.
		if active, ok := rt.ActiveRun(); ok || active != nil {
			t.Fatalf("before StartRun: ActiveRun() = (%v, %t), want (nil, false)", active, ok)
		}
		assertCleanSubscribe(t, rt, offlineSnap)

		// StartRun on a foreign active run returns a *Run whose Wait fails with
		// session.ErrTransition, with zero storage appends and zero invocations.
		blocked := startRun(t, rt, userRun("blocked by foreign active run"))
		if _, err := blocked.Wait(context.Background()); !errors.Is(err, session.ErrTransition) {
			t.Fatalf("blocked Wait() = %v, want session.ErrTransition", err)
		}
		requireRunDone(t, rt, blocked)
		if got := p.store.appends.Load(); got != appendsAfterLoad {
			t.Fatalf("blocked StartRun wrote %d appends, want 0", got-appendsAfterLoad)
		}
		if forbidInv.calls.Load() != 0 {
			t.Fatalf("forbidInvoker called %d times, want 0", forbidInv.calls.Load())
		}
		forbidExec.assertZeroCalls(t)

		// After blocked Run.Wait: ActiveRun remains false and Subscribe stays clean.
		if active, ok := rt.ActiveRun(); ok || active != nil {
			t.Fatalf("after blocked Wait: ActiveRun() = (%v, %t), want (nil, false)", active, ok)
		}
		assertCleanSubscribe(t, rt, offlineSnap)

		// Shutdown leaves the foreign active run and storage Head completely untouched.
		if err := g.Shutdown(context.Background()); err != nil {
			t.Fatalf("cold Group.Shutdown() = %v", err)
		}
		if err := m.Shutdown(context.Background()); err != nil {
			t.Fatalf("cold Manager.Shutdown() = %v", err)
		}
		if got := p.store.appends.Load(); got != appendsAfterLoad {
			t.Fatalf("cold Shutdown wrote %d appends, want 0", got-appendsAfterLoad)
		}
		if forbidInv.calls.Load() != 0 {
			t.Fatalf("after Shutdown: forbidInvoker called %d times, want 0", forbidInv.calls.Load())
		}
		forbidExec.assertZeroCalls(t)

		afterShutdownSnap := offlineLoadSnapshot(t, p.h.store, p.sid, cfg.History, cfg.Session.Policy)
		if !reflect.DeepEqual(afterShutdownSnap, offlineSnap) {
			t.Fatal("cold Shutdown modified storage head or foreign active run")
		}
	}

	t.Run("a_pending_model_request", func(t *testing.T) {
		b := newBarrier(t)
		var wantCID contentid.CID
		var mu sync.Mutex
		inv := &invoker{fn: func(ctx context.Context, req modelrequest.Request) (modelexec.Outcome, error) {
			mu.Lock()
			wantCID = req.CID()
			mu.Unlock()
			close(b.entered)
			<-ctx.Done()
			return modelexec.Outcome{}, ctx.Err()
		}}
		p := newPrepared(t, inv, nil)
		done := waitAsync(context.Background(), startRun(t, p.rt, userRun("pending request")))
		b.await(t)
		livePrefix := p.snapshot(t)
		if err := p.loseLease(); err != nil {
			t.Fatal(err)
		}
		out := receive(t, done)
		mu.Lock()
		expectedCID := wantCID
		mu.Unlock()

		verifyIncomplete(t, p, out.res.RunID, &livePrefix, func(t *testing.T, label string, snap session.Snapshot) {
			t.Helper()
			reqID, ok := snap.PendingModelRequest()
			if !ok || reqID != out.res.RequestID {
				t.Fatalf("%s: PendingModelRequest() = (%v, %t), want (%v, true)", label, reqID, ok, out.res.RequestID)
			}
			rec, err := modelrequest.Reconstruct(snap, reqID, testLimits())
			if err != nil {
				t.Fatalf("%s: Reconstruct(%v) = %v", label, reqID, err)
			}
			if rec.CID() != expectedCID {
				t.Fatalf("%s: Reconstruct CID = %v, want %v", label, rec.CID(), expectedCID)
			}
			c := countRecords(snap)
			if c.requests != 1 || c.responses != 0 || c.failures != 0 || c.ended != 0 {
				t.Fatalf("%s: unexpected fabricated records: %+v", label, c)
			}
		})
	})

	t.Run("b_response_with_uninvoked_calls", func(t *testing.T) {
		prepEntered := make(chan struct{})
		inv, _ := turns(callsResponse(
			requested("call-1", "read_a", `{"p":1}`),
			requested("call-2", "write_b", `{"p":2}`),
		))
		exec := &toolExec{
			prepare: func(ctx context.Context, _ toolexec.PrepareInput) (toolexec.Preparation, error) {
				close(prepEntered)
				<-ctx.Done()
				return toolexec.Preparation{}, ctx.Err()
			},
		}
		p := newToolRuntime(t, inv, exec)
		done := waitAsync(context.Background(), startRun(t, p.rt, userRun("response with calls")))
		waitSignal(t, prepEntered, "Prepare entered after ModelResponse commit")
		livePrefix := p.snapshot(t)
		if err := p.loseLease(); err != nil {
			t.Fatal(err)
		}
		out := receive(t, done)

		verifyIncomplete(t, p, out.res.RunID, &livePrefix, func(t *testing.T, label string, snap session.Snapshot) {
			t.Helper()
			if req, ok := snap.PendingModelRequest(); ok {
				t.Fatalf("%s: PendingModelRequest() = (%v, true), want false", label, req)
			}
			rv, _ := snap.RunByID(out.res.RunID)
			calls := rv.ToolCalls()
			if calls.Len() != 2 {
				t.Fatalf("%s: ToolCalls.Len() = %d, want 2", label, calls.Len())
			}
			for i := 0; i < calls.Len(); i++ {
				tc := calls.At(i)
				if tc.RequestedCall().Name() == "" {
					t.Fatalf("%s: call[%d] missing RequestedCall", label, i)
				}
				if _, ok := tc.Invocation(); ok {
					t.Fatalf("%s: call[%d] unexpectedly has Invocation", label, i)
				}
				if _, ok := tc.Disposition(); ok {
					t.Fatalf("%s: call[%d] unexpectedly has Disposition", label, i)
				}
				if _, ok := tc.Settlement(); ok {
					t.Fatalf("%s: call[%d] unexpectedly settled", label, i)
				}
			}
			if c := countRecords(snap); c.responses != 1 || c.ended != 0 {
				t.Fatalf("%s: records = %+v, want 1 response and 0 ended", label, c)
			}
		})
	})

	t.Run("c_partial_mixed_tool_progress", func(t *testing.T) {
		r1Entered, r2Entered := make(chan struct{}), make(chan struct{})
		releaseR1 := make(chan struct{})
		var r1Once sync.Once
		t.Cleanup(func() { r1Once.Do(func() { close(releaseR1) }) })

		inv, _ := turns(callsResponse(
			requested("call-r1", "read_slow", `{"id":1}`),
			requested("call-r2", "read_fast", `{"id":2}`),
			requested("call-s3", "write_barrier", `{"id":3}`),
		))
		exec := newClassifyingToolExec(func(in toolexec.ClassifyInput) toolexec.Concurrency {
			if in.Call.Name() == "write_barrier" {
				return toolexec.ConcurrencySerial
			}
			return toolexec.ConcurrencyParallelRead
		})
		exec.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			switch in.Invocation.Name() {
			case "read_slow":
				close(r1Entered)
				<-r2Entered
				select {
				case <-releaseR1:
				case <-ctx.Done():
				}
				return toolexec.Outcome{}, ctx.Err()
			case "read_fast":
				close(r2Entered)
				<-r1Entered
				return textOutcome(session.ToolReturnSuccess, "fast-done"), nil
			default:
				return toolexec.Outcome{}, errors.New("barriered call must not execute")
			}
		}

		p := newToolRuntime(t, inv, exec)
		_, sub, err := p.rt.Subscribe(sessionruntime.SubscribeOptions{})
		if err != nil {
			t.Fatalf("Subscribe() = %v", err)
		}
		defer sub.Close()

		done := waitAsync(context.Background(), startRun(t, p.rt, userRun("partial tool progress")))

		// Wait deterministically for read_fast's ToolDisposition commit while
		// read_slow is still blocked inside Execute (with its ToolInvocation committed).
		var r1ID, r2ID, s3ID session.RequestedCallID
		subCtx, cancelSub := context.WithTimeout(context.Background(), testTimeout)
		defer cancelSub()
		for {
			ev, err := sub.Next(subCtx)
			if err != nil {
				t.Fatalf("sub.Next() = %v waiting for read_fast disposition", err)
			}
			if ev.Kind != sessionruntime.EventCommitted {
				continue
			}
			snap := ev.Committed.Snapshot
			if r1ID == (session.RequestedCallID{}) {
				if rc := requestedCalls(snap); len(rc) == 1 && len(rc[0]) == 3 {
					r1ID, r2ID, s3ID = rc[0][0], rc[0][1], rc[0][2]
				}
			}
			if r2ID != (session.RequestedCallID{}) {
				if _, ok := dispositionOf(snap, r2ID); ok {
					break
				}
			}
		}
		sub.Close()
		livePrefix := p.snapshot(t)

		// Lose the lease before releasing read_slow so neither read_slow's
		// disposition nor RunEnded can commit.
		if err := p.loseLease(); err != nil {
			t.Fatal(err)
		}
		r1Once.Do(func() { close(releaseR1) })
		out := receive(t, done)

		verifyIncomplete(t, p, out.res.RunID, &livePrefix, func(t *testing.T, label string, snap session.Snapshot) {
			t.Helper()
			if req, ok := snap.PendingModelRequest(); ok {
				t.Fatalf("%s: PendingModelRequest() = (%v, true), want false", label, req)
			}
			rv, _ := snap.RunByID(out.res.RunID)
			calls := rv.ToolCalls()
			if calls.Len() != 3 {
				t.Fatalf("%s: ToolCalls.Len() = %d, want 3", label, calls.Len())
			}

			// Settled sibling read_fast: Invocation + Disposition + Settlement(Returned).
			c2, ok := calls.ByID(r2ID)
			if !ok {
				t.Fatalf("%s: missing read_fast", label)
			}
			if _, ok := c2.Invocation(); !ok {
				t.Fatalf("%s: read_fast missing Invocation", label)
			}
			if _, ok := c2.Disposition(); !ok {
				t.Fatalf("%s: read_fast missing Disposition", label)
			}
			if st, settled := c2.Settlement(); !settled || st.Category() != session.ToolSettlementReturned {
				t.Fatalf("%s: read_fast settlement = (%v, %t), want Returned", label, st.Category(), settled)
			}

			// In-flight read_slow: Invocation only, no Disposition, unsettled.
			c1, ok := calls.ByID(r1ID)
			if !ok {
				t.Fatalf("%s: missing read_slow", label)
			}
			if _, ok := c1.Invocation(); !ok {
				t.Fatalf("%s: read_slow missing Invocation", label)
			}
			if _, ok := c1.Disposition(); ok {
				t.Fatalf("%s: read_slow unexpectedly has Disposition", label)
			}
			if _, settled := c1.Settlement(); settled {
				t.Fatalf("%s: read_slow unexpectedly settled", label)
			}

			// Barriered write_barrier: uninvoked, no Disposition, unsettled.
			c3, ok := calls.ByID(s3ID)
			if !ok {
				t.Fatalf("%s: missing write_barrier", label)
			}
			if _, ok := c3.Invocation(); ok {
				t.Fatalf("%s: write_barrier unexpectedly has Invocation", label)
			}
			if _, ok := c3.Disposition(); ok {
				t.Fatalf("%s: write_barrier unexpectedly has Disposition", label)
			}
			if _, settled := c3.Settlement(); settled {
				t.Fatalf("%s: write_barrier unexpectedly settled", label)
			}
		})
	})

	t.Run("d_final_text_response_without_run_ended", func(t *testing.T) {
		var p *prepared
		const finalText = "accepted final text without closeout"
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			// Accept the ModelResponse commit in storage but lose its ack so the
			// runtime pauses at RunStageOutcomeCommit without committing RunEnded.
			p.store.setHook(lostAckAppend)
			return modelexec.Outcome{Response: textResponse(finalText)}, nil
		}}
		p = newPrepared(t, inv, nil)
		paused, err := runWait(p.rt, userRun("final text without RunEnded"))
		if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageOutcomeCommit {
			t.Fatalf("paused = (%+v, %v), want ErrAcceptanceUnknown at OutcomeCommit", paused, err)
		}
		if err := p.loseLease(); err != nil {
			t.Fatal(err)
		}

		verifyIncomplete(t, p, paused.RunID, nil, func(t *testing.T, label string, snap session.Snapshot) {
			t.Helper()
			if req, ok := snap.PendingModelRequest(); ok {
				t.Fatalf("%s: PendingModelRequest() = (%v, true), want false", label, req)
			}
			resp := lastResponse(t, snap)
			if resp.RequestID() != paused.RequestID {
				t.Fatalf("%s: response RequestID = %v, want %v", label, resp.RequestID(), paused.RequestID)
			}
			if resp.Items().Len() != 1 {
				t.Fatalf("%s: response items = %d, want 1", label, resp.Items().Len())
			}
			content, ok := resp.Items().At(0).Content()
			if !ok || content.Parts().Len() != 1 {
				t.Fatalf("%s: response content missing", label)
			}
			if txt, ok := content.Parts().At(0).Text(); !ok || txt != finalText {
				t.Fatalf("%s: response text = (%q, %t), want %q", label, txt, ok, finalText)
			}
			if c := countRecords(snap); c.requests != 1 || c.responses != 1 || c.ended != 0 {
				t.Fatalf("%s: records = %+v, want 1 request, 1 response, 0 ended", label, c)
			}
		})
	})
}
