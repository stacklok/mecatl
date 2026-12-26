package sessionruntime_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

var (
	errUnscripted = errors.New("unscripted model turn")
	errPrepare    = errors.New("prepare failed")
	errExecute    = errors.New("execute failed")
)

// Sentinels distinguishing what a tool cycle may retain, disclose, or neither.
const (
	rawArgs         = `{"path":"./raw","extra":1}`
	effectiveName   = "read_file"
	effectivePath   = "/canonical/normalized"
	releasedOutput  = "RELEASED_OUTPUT"
	scrubbedDiag    = "SCRUBBED_DIAG_SENTINEL"
	unreleasedValue = "UNRELEASED_SECRET"
)

// requestLog records every model request in invocation order.
type requestLog struct {
	mu   sync.Mutex
	reqs []modelrequest.Request
}

func (l *requestLog) add(req modelrequest.Request) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, req)
	return len(l.reqs)
}

func (l *requestLog) all() []modelrequest.Request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.reqs)
}

// turns returns an invoker answering the nth model turn with resps[n-1] and
// failing any unscripted turn, so a run never hangs on an extra turn.
func turns(resps ...*session.ModelResponse) (*invoker, *requestLog) {
	log := &requestLog{}
	inv := &invoker{fn: func(_ context.Context, req modelrequest.Request) (modelexec.Outcome, error) {
		n := log.add(req)
		if n > len(resps) {
			return modelexec.Outcome{}, errUnscripted
		}
		return modelexec.Outcome{Response: resps[n-1]}, nil
	}}
	return inv, log
}

// toolExec is a toolexec.Executor that counts calls and delegates to optional
// functions. By default it prepares the requested name with empty arguments
// and returns a successful text output naming the effective tool.
type toolExec struct {
	prepares, executes atomic.Int32
	prepare            func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error)
	execute            func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error)
}

func (*toolExec) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	return toolexec.ConcurrencySerial
}

func (e *toolExec) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	e.prepares.Add(1)
	if e.prepare != nil {
		return e.prepare(ctx, in)
	}
	return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
}

func (e *toolExec) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	e.executes.Add(1)
	if e.execute != nil {
		return e.execute(ctx, in)
	}
	return textOutcome(session.ToolReturnSuccess, "ok:"+in.Invocation.Name()), nil
}

// newToolRuntime is newPrepared with exec as Config.ToolExecutor.
func newToolRuntime(t *testing.T, inv modelexec.Invoker, exec toolexec.Executor) *prepared {
	t.Helper()
	return newPrepared(t, inv, func(c *sessionruntime.Config) { c.ToolExecutor = exec })
}

// requested builds one requested call.
func requested(providerID, name, args string) session.RequestedCall {
	return session.RequestedCall{ProviderCallID: providerID, Name: name, Arguments: []byte(args)}
}

// callsResponse returns a normal response with leading content and calls.
func callsResponse(calls ...session.RequestedCall) *session.ModelResponse {
	resp := &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("calling tools")}}}}},
	}
	for _, c := range calls {
		resp.Items = append(resp.Items, session.ResponseItem{Call: &c})
	}
	return resp
}

// twoCalls is a response requesting call-1 (read) then call-2 (write).
func twoCalls() *session.ModelResponse {
	return callsResponse(requested("call-1", "read", `{"path":"a"}`), requested("call-2", "write", `{"path":"b"}`))
}

// oneCall is a response requesting call-1 (read).
func oneCall() *session.ModelResponse {
	return callsResponse(requested("call-1", "read", `{"path":"a"}`))
}

func textOutput(capture session.ToolCaptureState, text string) session.ToolOutput {
	return session.ToolOutput{Capture: capture, Parts: []session.ToolOutputPart{{Content: &session.ContentPart{Text: new(text)}}}}
}

// textOutcome builds a complete one-part text return.
func textOutcome(status session.ToolReturnStatus, text string) toolexec.Outcome {
	return toolexec.Outcome{Returned: &session.ToolReturned{Status: status, Output: textOutput(session.ToolCaptureComplete, text)}}
}

// requestedCalls returns each accepted response's call identities in order.
func requestedCalls(s session.Snapshot) [][]session.RequestedCallID {
	var out [][]session.RequestedCallID
	for r := range s.Records() {
		if v, ok := r.ModelResponse(); ok {
			var ids []session.RequestedCallID
			for c := range v.Calls() {
				ids = append(ids, c.ID())
			}
			out = append(out, ids)
		}
	}
	return out
}

// requestedCallView returns call's accepted requested call.
func requestedCallView(t *testing.T, s session.Snapshot, call session.RequestedCallID) session.RequestedCallView {
	t.Helper()
	for r := range s.Records() {
		if v, ok := r.ModelResponse(); ok {
			for c := range v.Calls() {
				if c.ID() == call {
					return c
				}
			}
		}
	}
	t.Fatalf("no requested call %v", call)
	return session.RequestedCallView{}
}

// invocationOf returns call's accepted invocation, if any.
func invocationOf(s session.Snapshot, call session.RequestedCallID) (session.ToolInvocationView, bool) {
	for r := range s.Records() {
		if v, ok := r.ToolInvocation(); ok && v.CallID() == call {
			return v, true
		}
	}
	return session.ToolInvocationView{}, false
}

// dispositionOf returns call's accepted disposition, if any.
func dispositionOf(s session.Snapshot, call session.RequestedCallID) (session.ToolDispositionView, bool) {
	for r := range s.Records() {
		if v, ok := r.ToolDisposition(); ok && v.CallID() == call {
			return v, true
		}
	}
	return session.ToolDispositionView{}, false
}

// toolFacts counts accepted tool records.
func toolFacts(s session.Snapshot) (invocations, dispositions int) {
	for r := range s.Records() {
		if _, ok := r.ToolInvocation(); ok {
			invocations++
		}
		if _, ok := r.ToolDisposition(); ok {
			dispositions++
		}
	}
	return invocations, dispositions
}

// requireDisposition checks that s retains exactly want for call.
func requireDisposition(t *testing.T, s session.Snapshot, call session.RequestedCallID, want session.ToolDisposition) {
	t.Helper()
	v, ok := dispositionOf(s, call)
	if !ok {
		t.Fatalf("no accepted disposition for %v", call)
	}
	got := v.MutableClone()
	got.RunID, got.RequestID, got.CallID = 0, 0, 0
	if !got.Equal(want) {
		t.Fatalf("disposition of %v = %+v, want %+v", call, got, want)
	}
}

func notInvokedDisposition(reason session.ToolNotInvokedReason) session.ToolDisposition {
	return session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: reason}}
}

func indeterminateDisposition(reason session.ToolIndeterminateReason) session.ToolDisposition {
	return session.ToolDisposition{Indeterminate: &session.ToolIndeterminate{Reason: reason, Output: session.ToolOutput{Capture: session.ToolCaptureOmitted}}}
}

// requireUninvoked checks that call has no accepted invocation.
func requireUninvoked(t *testing.T, s session.Snapshot, call session.RequestedCallID) {
	t.Helper()
	if _, ok := invocationOf(s, call); ok {
		t.Fatalf("call %v has an accepted invocation", call)
	}
}

// settlementOf returns call's effective settlement category, zero if unsettled.
func settlementOf(t *testing.T, s session.Snapshot, call session.RequestedCallID) session.ToolSettlementCategory {
	t.Helper()
	for run := range s.Runs() {
		if run.ID() != call.RequestID().RunID() {
			continue
		}
		tc, ok := run.ToolCalls().ByID(call)
		if !ok {
			t.Fatalf("call %v not in run", call)
		}
		st, _ := tc.Settlement()
		return st.Category()
	}
	t.Fatalf("run of %v not found", call)
	return 0
}

// modelRequestIDs returns accepted ModelRequest identities in order.
func modelRequestIDs(s session.Snapshot) []session.ModelRequestID {
	var out []session.ModelRequestID
	for r := range s.Records() {
		if v, ok := r.ModelRequest(); ok {
			out = append(out, v.ID())
		}
	}
	return out
}

// toolResults returns req's tool results in conversation order.
func toolResults(req modelrequest.Request) []modelrequestformat.ToolResult {
	var out []modelrequestformat.ToolResult
	for _, item := range req.Conversation().All() {
		if r, ok := item.ToolResult(); ok {
			out = append(out, r.MutableClone())
		}
	}
	return out
}

// partsText concatenates the text of parts.
func partsText(parts []session.ContentPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Text != nil {
			b.WriteString(*p.Text)
		}
	}
	return b.String()
}

// inspectLimits admit any test-sized value for byte inspection.
func inspectLimits() codec.Limits {
	return codec.Limits{MaxBytes: 1 << 20, MaxStringBytes: 1 << 16, MaxByteStringBytes: 1 << 16, MaxArrayElements: 1 << 10, MaxMapPairs: 1 << 10, MaxDepth: 64, MaxNodes: 1 << 16, MaxCollectionElements: 1 << 16}
}

// requestBytes returns req's canonical encoding, whose text and byte strings
// appear verbatim, so it shows everything disclosed to the model.
func requestBytes(t *testing.T, req modelrequest.Request) []byte {
	t.Helper()
	b, err := codec.Encode(req.MutableClone(), inspectLimits())
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	return b
}

// durableBytes returns every stored commit of p's Session, read directly from
// the shared backend, so it shows everything retained in durable history.
func durableBytes(t *testing.T, p *prepared) []byte {
	t.Helper()
	ctx := context.Background()
	head := p.loaded(t, p.sid).Head()
	gb, err := p.h.store.OpenGroup(ctx, p.g.GroupID())
	if err != nil {
		t.Fatal(err)
	}
	backend := gb.Bind(1, p.sid.ResourceID()) // reads ignore the generation
	var out []byte
	for after := (history.CommitRef{}); after != head; {
		page, err := backend.Read(ctx, p.sid.ResourceID(), history.ByteReadRequest{
			ReadRequest: history.ReadRequest{After: after, Through: head, MaxCommits: 2},
			MaxBytes:    1 << 20, MaxCommitBytes: 1 << 20,
		})
		if err != nil || len(page) == 0 {
			t.Fatalf("Read() = %d commits, %v", len(page), err)
		}
		for _, c := range page {
			out = append(out, c.Bytes...)
			after = c.Ref
		}
	}
	return out
}

// requireContains checks which sentinels appear in b.
func requireContains(t *testing.T, what string, b []byte, present, absent []string) {
	t.Helper()
	for _, s := range present {
		if !bytes.Contains(b, []byte(s)) {
			t.Errorf("%s lacks %q", what, s)
		}
	}
	for _, s := range absent {
		if bytes.Contains(b, []byte(s)) {
			t.Errorf("%s discloses %q", what, s)
		}
	}
}

// nextOfKind reads events until one of kind arrives.
func nextOfKind(t *testing.T, sub *sessionruntime.Subscription, kind sessionruntime.EventKind) sessionruntime.Event {
	t.Helper()
	for {
		if ev := nextEvent(t, sub); ev.Kind == kind {
			return ev
		}
	}
}

// cancelActive cancels the runtime's active run from a storage hook.
func cancelActive(t *testing.T, p *prepared) func() {
	return func() {
		run, ok := p.rt.ActiveRun()
		if !ok {
			t.Error("no active run to cancel")
			return
		}
		if err := run.Cancel(); err != nil {
			t.Errorf("Cancel() = %v", err)
		}
	}
}

// Appends of a two-turn run whose first response requests one call, counted
// from the run's start.
const (
	appendRequest1 = iota + 1
	appendOutcome1
	appendInvocation
	appendDisposition
	appendRequest2
	appendOutcome2
	appendCloseout
)

// cycleExec is the happy-path executor: it rewrites call-read's name and
// arguments, retains a scrubbed diagnostic while keeping its raw output
// private, returns a tool error for call-write, and policy-rejects
// call-delete before invocation.
type cycleExec struct {
	toolExec
	// Driver-only state, read by the test after the run settles.
	requestedArgs []byte
	executed      session.ToolInvocation
	unreleased    string
}

func newCycleExec() *cycleExec {
	e := &cycleExec{}
	e.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
		switch in.Call.ProviderCallID() {
		case "call-read":
			e.requestedArgs = in.Call.Arguments().Copy()
			return toolexec.Preparation{Invocation: &session.ToolInvocation{
				Name:      effectiveName,
				Arguments: value.Map{"path": value.String(effectivePath), "injected": value.Bool(true)},
			}}, nil
		case "call-write":
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: "write", Arguments: value.Map{"path": value.String("b")}}}, nil
		}
		return toolexec.Preparation{NotInvoked: &session.ToolDisposition{
			NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPolicyRejected},
		}}, nil
	}
	e.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		if in.Invocation.Name() == effectiveName {
			e.executed = in.Invocation.MutableClone()
			// Raw output stays private; only released output and a scrubbed
			// diagnostic leave the executor.
			e.unreleased = unreleasedValue + ": raw output"
			out := textOutcome(session.ToolReturnSuccess, releasedOutput)
			out.Diagnostic = new(scrubbedDiag)
			return out, nil
		}
		return textOutcome(session.ToolReturnError, "write failed: read-only"), nil
	}
	return e
}

func TestToolCycleMultiTurnAndColdReplay(t *testing.T) {
	inv, log := turns(
		callsResponse(requested("call-read", "read", rawArgs), requested("call-write", "write", `{"path":"b"}`)),
		callsResponse(requested("call-delete", "delete", `{"path":"b"}`)),
		textResponse("all done"),
	)
	exec := newCycleExec()
	p := newToolRuntime(t, inv, exec)
	res, err := runWait(p.rt, userRun("hello"))
	if err != nil || res.EndReason != session.RunEndedCompleted || res.Stage != sessionruntime.RunStageCompleted ||
		res.ModelSteps != 3 || res.ToolCalls != 3 || len(res.RequestedCalls) != 0 || inv.calls.Load() != 3 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if exec.prepares.Load() != 3 || exec.executes.Load() != 2 {
		t.Fatalf("prepares = %d, executes = %d; want 3, 2", exec.prepares.Load(), exec.executes.Load())
	}
	if string(exec.requestedArgs) != rawArgs {
		t.Fatalf("Prepare saw arguments %q, want %q", exec.requestedArgs, rawArgs)
	}

	reqs := log.all()
	for _, s := range []session.Snapshot{p.snapshot(t), p.loaded(t, p.sid)} {
		calls := requestedCalls(s)
		if len(calls) != 3 || len(calls[0]) != 2 || len(calls[1]) != 1 || len(calls[2]) != 0 {
			t.Fatalf("requested calls = %v", calls)
		}
		read, write, del := calls[0][0], calls[0][1], calls[1][0]

		// The original requested call keeps the model's exact bytes; the
		// effective invocation is a separate fact.
		if rc := requestedCallView(t, s, read); rc.Name() != "read" || string(rc.Arguments().Copy()) != rawArgs {
			t.Fatalf("requested call = %q %q", rc.Name(), rc.Arguments().Copy())
		}
		v, ok := invocationOf(s, read)
		if !ok {
			t.Fatal("no accepted invocation for call-read")
		}
		got := v.MutableClone()
		got.RunID, got.RequestID, got.CallID = 0, 0, 0
		want := session.ToolInvocation{Name: effectiveName, Arguments: value.Map{"path": value.String(effectivePath), "injected": value.Bool(true)}}
		if !got.Equal(want) {
			t.Fatalf("invocation = %+v, want %+v", got, want)
		}
		// Execute received exactly the accepted invocation, identities
		// included, never the requested bytes.
		if !exec.executed.Equal(v.MutableClone()) {
			t.Fatalf("Execute received %+v, want accepted %+v", exec.executed, v.MutableClone())
		}
		wantDiag := textOutcome(session.ToolReturnSuccess, releasedOutput)
		wantDiag.Diagnostic = new(scrubbedDiag)
		requireDisposition(t, s, read, wantDiag)
		requireDisposition(t, s, write, textOutcome(session.ToolReturnError, "write failed: read-only"))
		requireUninvoked(t, s, del)
		requireDisposition(t, s, del, notInvokedDisposition(session.ToolNotInvokedPolicyRejected))
		if end := requireEnded(t, s, res.RunID, session.RunEndedCompleted); end.BulkToolCloseout() {
			t.Fatal("completed run used a bulk closeout")
		}

		// Durable history alone reproduces every request the model saw.
		ids := modelRequestIDs(s)
		if len(ids) != 3 || len(reqs) != 3 {
			t.Fatalf("requests = %d accepted, %d invoked", len(ids), len(reqs))
		}
		for i, id := range ids {
			rebuilt, err := modelrequest.Reconstruct(s, id, p.config().Session.Policy.PayloadLimits)
			if err != nil || rebuilt.CID() != reqs[i].CID() {
				t.Fatalf("Reconstruct(turn %d) = %v, %v; want %v", i+1, rebuilt.CID(), err, reqs[i].CID())
			}
		}
	}
	// Turn 2 receives both results in call order; Turn 3 adds the rejection.
	r2 := toolResults(reqs[1])
	if len(r2) != 2 ||
		r2[0].ProviderCallID != "call-read" || r2[0].Outcome != modelrequestformat.ToolOutcomeReturnedSuccess || partsText(r2[0].Parts) != releasedOutput ||
		r2[1].ProviderCallID != "call-write" || r2[1].Outcome != modelrequestformat.ToolOutcomeReturnedError || !strings.Contains(partsText(r2[1].Parts), "write failed") {
		t.Fatalf("turn 2 tool results = %+v", r2)
	}
	r3 := toolResults(reqs[2])
	if len(r3) != 3 || r3[2].ProviderCallID != "call-delete" || r3[2].Outcome != modelrequestformat.ToolOutcomeNotInvoked ||
		!strings.Contains(partsText(r3[2].Parts), "denied by policy") {
		t.Fatalf("turn 3 tool results = %+v", r3)
	}

	// The model sees the original call and released output only; durable
	// history also retains effective intent and the scrubbed diagnostic, and
	// neither retains the executor's unreleased output.
	if !strings.Contains(exec.unreleased, unreleasedValue) {
		t.Fatal("executor did not hold its unreleased output")
	}
	for i, req := range reqs[1:] {
		requireContains(t, fmt.Sprintf("turn %d request", i+2), requestBytes(t, req),
			[]string{"./raw", releasedOutput},
			[]string{scrubbedDiag, unreleasedValue, effectivePath, "injected", effectiveName})
	}
	requireContains(t, "durable history", durableBytes(t, p),
		[]string{"./raw", effectiveName, effectivePath, releasedOutput, scrubbedDiag},
		[]string{unreleasedValue})
}

func TestToolCycleDetachesBuffersAcrossPausedToolCommits(t *testing.T) {
	inv, log := turns(oneCall(), textResponse("done"))
	tags := []value.Value{value.String("tag")}
	prep := &session.ToolInvocation{Name: effectiveName, Arguments: value.Map{"path": value.String(effectivePath), "tags": value.Array(tags)}}
	wantInvocation := prep.Clone()
	jsonBuf := []byte(`{"released":"RELEASED_OUTPUT"}`)
	parts := []session.ToolOutputPart{{JSON: &jsonBuf}}
	diag := new(scrubbedDiag)
	outcome := toolexec.Outcome{Returned: &session.ToolReturned{Status: session.ToolReturnSuccess, Output: session.ToolOutput{Capture: session.ToolCaptureComplete, Parts: parts}}, Diagnostic: diag}
	wantOutcome := outcome.Clone()
	var executed session.ToolInvocation
	exec := &toolExec{
		prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
			return toolexec.Preparation{Invocation: prep}, nil
		},
		execute: func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			executed = in.Invocation.MutableClone()
			return outcome, nil
		},
	}
	p := newToolRuntime(t, inv, exec)
	p.store.setHook(onAppends(map[int32]appendHook{appendInvocation: failAppend, appendInvocation + 2: failAppend}))
	run := startRun(t, p.rt, userRun("hello"))

	// The invocation commit pauses before Execute.
	res, err := run.Wait(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != sessionruntime.RunStageTools ||
		res.ToolCommit.Proposal == (history.CommitRef{}) || res.ToolCommit.Accepted || exec.executes.Load() != 0 {
		t.Fatalf("paused invocation = %+v, %v (executes %d)", res, err, exec.executes.Load())
	}
	// Reusing Prepare's buffers cannot alter the frozen invocation.
	prep.Name = "MUTATED"
	prep.Arguments["path"] = value.String("MUTATED")
	prep.Arguments["extra"] = value.Bool(true)
	tags[0] = value.String("MUTATED")

	// The retried invocation executes once, then the disposition pauses
	// before the next turn.
	res, err = retryWait(t, run)
	if !errors.Is(err, session.ErrAcceptanceUnknown) || res.Stage != sessionruntime.RunStageTools ||
		res.ToolCommit.Proposal == (history.CommitRef{}) || exec.executes.Load() != 1 || inv.calls.Load() != 1 {
		t.Fatalf("paused disposition = %+v, %v (executes %d, invokes %d)", res, err, exec.executes.Load(), inv.calls.Load())
	}
	executed.RunID, executed.RequestID, executed.CallID = 0, 0, 0
	if !executed.Equal(wantInvocation) {
		t.Fatalf("Execute received %+v, want %+v", executed, wantInvocation)
	}
	// Reusing Execute's buffers cannot alter the frozen disposition.
	jsonBuf[2] = 'X'
	parts[0] = session.ToolOutputPart{Content: &session.ContentPart{Text: new("MUTATED")}}
	*diag = "MUTATED"

	res, err = retryWait(t, run)
	if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 2 || res.ToolCalls != 1 ||
		exec.prepares.Load() != 1 || exec.executes.Load() != 1 || inv.calls.Load() != 2 {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	for _, s := range []session.Snapshot{p.snapshot(t), p.loaded(t, p.sid)} {
		call := requestedCalls(s)[0][0]
		v, _ := invocationOf(s, call)
		got := v.MutableClone()
		got.RunID, got.RequestID, got.CallID = 0, 0, 0
		if !got.Equal(wantInvocation) {
			t.Fatalf("accepted invocation = %+v, want %+v", got, wantInvocation)
		}
		requireDisposition(t, s, call, wantOutcome)
		if inv, disp := toolFacts(s); inv != 1 || disp != 1 {
			t.Fatalf("tool facts = %d, %d", inv, disp)
		}
	}
	if r := toolResults(log.all()[1]); len(r) != 1 || partsText(r[0].Parts) != `{"released":"RELEASED_OUTPUT"}` {
		t.Fatalf("turn 2 tool results = %+v", r)
	}
}

func TestToolCycleRetriesEveryCommitKindWithoutReexecution(t *testing.T) {
	for name, tc := range map[string]struct {
		append                     int32
		stage                      sessionruntime.RunStage
		prepares, executes, invoke int32
	}{
		"turn 1 request":   {appendRequest1, sessionruntime.RunStageRequestCommit, 0, 0, 0},
		"turn 1 outcome":   {appendOutcome1, sessionruntime.RunStageOutcomeCommit, 0, 0, 1},
		"tool invocation":  {appendInvocation, sessionruntime.RunStageTools, 1, 0, 1},
		"tool disposition": {appendDisposition, sessionruntime.RunStageTools, 1, 1, 1},
		"turn 2 request":   {appendRequest2, sessionruntime.RunStageRequestCommit, 1, 1, 1},
		"turn 2 outcome":   {appendOutcome2, sessionruntime.RunStageOutcomeCommit, 1, 1, 2},
		"closeout":         {appendCloseout, sessionruntime.RunStageCloseout, 1, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			inv, _ := turns(oneCall(), textResponse("done"))
			exec := &toolExec{}
			p := newToolRuntime(t, inv, exec)
			_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 64})
			// The ack is lost after a real append, so the retry must resolve
			// the same proposal rather than re-author or re-execute.
			p.store.setHook(onAppends(map[int32]appendHook{tc.append: lostAckAppend}))
			run := startRun(t, p.rt, userRun("hello"))
			paused, err := run.Wait(context.Background())
			if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != tc.stage || paused.EndReason != "" {
				t.Fatalf("paused = %+v, %v", paused, err)
			}
			if exec.prepares.Load() != tc.prepares || exec.executes.Load() != tc.executes || inv.calls.Load() != tc.invoke {
				t.Fatalf("while paused: prepares %d, executes %d, invokes %d", exec.prepares.Load(), exec.executes.Load(), inv.calls.Load())
			}
			ev := nextOfKind(t, sub, sessionruntime.EventRunPaused).RunPaused
			if st := run.Status(); st.State != sessionruntime.RunStatePaused || ev.Run != run || ev.Stage != tc.stage {
				t.Fatalf("Status() = %+v, paused event = %+v", st, ev)
			}

			res, err := retryWait(t, run)
			if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 2 || res.ToolCalls != 1 ||
				exec.prepares.Load() != 1 || exec.executes.Load() != 1 || inv.calls.Load() != 2 {
				t.Fatalf("retried run = %+v, %v (prepares %d, executes %d, invokes %d)", res, err,
					exec.prepares.Load(), exec.executes.Load(), inv.calls.Load())
			}
			if tc.append != appendRequest1 {
				// Once Turn 1 is accepted, the run identity stays fixed across
				// later pauses.
				if ev.RunID != res.RunID || run.Status().Result.RunID != res.RunID {
					t.Fatalf("paused RunID = %v, want %v", ev.RunID, res.RunID)
				}
			}
			if end := nextOfKind(t, sub, sessionruntime.EventRunEnded).RunEnded; end.RunID != res.RunID || end.RunID == (session.RunID{}) {
				t.Fatalf("ended RunID = %v, want %v", end.RunID, res.RunID)
			}
			s := p.loaded(t, p.sid)
			requireEnded(t, s, res.RunID, session.RunEndedCompleted)
			c := countRecords(s)
			if invs, disps := toolFacts(s); c.requests != 2 || c.responses != 2 || c.ended != 1 || invs != 1 || disps != 1 {
				t.Fatalf("records = %+v, tool facts = %d, %d", c, invs, disps)
			}
			requireRunDone(t, p.rt, run)
		})
	}
}

func TestToolCycleNextTurnRequestCorrelation(t *testing.T) {
	inv, _ := turns(oneCall(), textResponse("done"))
	p := newToolRuntime(t, inv, &toolExec{})
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 64})
	b := newBarrier(t)
	p.store.setHook(onAppends(map[int32]appendHook{appendRequest2: func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		close(b.entered)
		<-b.release
		return failAppend(ctx, next)
	}}))
	run := startRun(t, p.rt, userRun("hello"))
	b.await(t)

	// Turn 1's accepted identities name the tool stage.
	tools := nextOfKind(t, sub, sessionruntime.EventRunStage).RunStage
	for tools.Stage != sessionruntime.RunStageTools {
		tools = nextOfKind(t, sub, sessionruntime.EventRunStage).RunStage
	}
	runID, turn1 := tools.RunID, tools.RequestID
	if runID == (session.RunID{}) || turn1 == (session.ModelRequestID{}) || turn1.RunID() != runID {
		t.Fatalf("tools stage = %+v", tools)
	}
	// Turn 2's request is not accepted yet: the run keeps its identity while
	// the request identity is zero.
	var req2 *sessionruntime.RunStageEvent
	for req2 == nil {
		if ev := nextOfKind(t, sub, sessionruntime.EventRunStage).RunStage; ev.Stage == sessionruntime.RunStageRequestCommit {
			req2 = ev
		}
	}
	if req2.RunID != runID || req2.RequestID != (session.ModelRequestID{}) {
		t.Fatalf("turn 2 request stage = %+v", req2)
	}
	st := run.Status()
	if st.State != sessionruntime.RunStateRunning || st.Result.Stage != sessionruntime.RunStageRequestCommit ||
		st.Result.RunID != runID || st.Result.RequestID != (session.ModelRequestID{}) {
		t.Fatalf("live Status() = %+v", st)
	}
	b.open()

	paused, err := run.Wait(context.Background())
	if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageRequestCommit ||
		paused.RunID != runID || paused.ModelSteps != 1 || paused.ToolCalls != 1 || inv.calls.Load() != 1 {
		t.Fatalf("paused = %+v, %v", paused, err)
	}
	if ev := nextOfKind(t, sub, sessionruntime.EventRunPaused).RunPaused; ev.RunID != runID || ev.Result.RunID != runID {
		t.Fatalf("paused event = %+v", ev)
	}
	if st := run.Status(); st.State != sessionruntime.RunStatePaused || st.Result.RunID != runID {
		t.Fatalf("paused Status() = %+v", st)
	}

	res, err := retryWait(t, run)
	if err != nil || res.EndReason != session.RunEndedCompleted || res.RunID != runID || res.ModelSteps != 2 ||
		res.RequestID == turn1 || res.RequestID.RunID() != runID || inv.calls.Load() != 2 {
		t.Fatalf("retried run = %+v, %v", res, err)
	}
	if ev := nextOfKind(t, sub, sessionruntime.EventRunEnded).RunEnded; ev.RunID != runID {
		t.Fatalf("ended event = %+v", ev)
	}
}

func TestToolCycleRefusedCommitsBlockLaterWork(t *testing.T) {
	t.Run("conflicting model response blocks tools", func(t *testing.T) {
		b := newBarrier(t)
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			close(b.entered)
			<-b.release
			return modelexec.Outcome{Response: twoCalls()}, nil
		}}
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		done := waitAsync(context.Background(), startRun(t, p.rt, userRun("hello")))
		b.await(t)
		p.commitBehind(t, p.sid)
		b.open()
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrConflict) || !out.res.ReloadRequired || out.res.OutcomeCommit.Accepted || out.res.EndReason != "" {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
		if exec.prepares.Load() != 0 || exec.executes.Load() != 0 {
			t.Fatalf("prepares = %d, executes = %d", exec.prepares.Load(), exec.executes.Load())
		}
		if c := countRecords(p.loaded(t, p.sid)); c.responses != 0 || c.ended != 0 {
			t.Fatalf("records = %+v", c)
		}
	})
	t.Run("conflicting invocation stops before execution", func(t *testing.T) {
		b := newBarrier(t)
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{}
		exec.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			close(b.entered)
			<-b.release
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
		}
		p := newToolRuntime(t, inv, exec)
		done := waitAsync(context.Background(), startRun(t, p.rt, userRun("hello")))
		b.await(t)
		p.commitBehind(t, p.sid)
		b.open()
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrConflict) || !out.res.ReloadRequired || out.res.Stage != sessionruntime.RunStageTools ||
			out.res.ToolCommit.Accepted || out.res.ToolCalls != 0 || out.res.EndReason != "" {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
		if exec.prepares.Load() != 1 || exec.executes.Load() != 0 || inv.calls.Load() != 1 {
			t.Fatalf("prepares = %d, executes = %d, invokes = %d", exec.prepares.Load(), exec.executes.Load(), inv.calls.Load())
		}
		s := p.loaded(t, p.sid)
		if invs, disps := toolFacts(s); invs != 0 || disps != 0 || countRecords(s).ended != 0 {
			t.Fatalf("tool facts = %d, %d; records = %+v", invs, disps, countRecords(s))
		}
	})
	t.Run("conflicting disposition blocks the next turn", func(t *testing.T) {
		b := newBarrier(t)
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{}
		exec.execute = func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			close(b.entered)
			<-b.release
			return textOutcome(session.ToolReturnSuccess, "ok"), nil
		}
		p := newToolRuntime(t, inv, exec)
		done := waitAsync(context.Background(), startRun(t, p.rt, userRun("hello")))
		b.await(t)
		p.commitBehind(t, p.sid)
		b.open()
		out := receive(t, done)
		if !errors.Is(out.err, session.ErrConflict) || !out.res.ReloadRequired || out.res.Stage != sessionruntime.RunStageTools ||
			out.res.ToolCommit.Accepted || out.res.ToolCalls != 0 || out.res.EndReason != "" {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
		// Neither the sibling call nor Turn 2 is dispatched.
		if exec.prepares.Load() != 1 || exec.executes.Load() != 1 || inv.calls.Load() != 1 {
			t.Fatalf("prepares = %d, executes = %d, invokes = %d", exec.prepares.Load(), exec.executes.Load(), inv.calls.Load())
		}
		s := p.loaded(t, p.sid)
		if invs, disps := toolFacts(s); invs != 1 || disps != 0 || countRecords(s).ended != 0 || countRecords(s).requests != 1 {
			t.Fatalf("tool facts = %d, %d; records = %+v", invs, disps, countRecords(s))
		}
	})
}

func TestToolCycleCancelWinningAdmissionPreventsExecute(t *testing.T) {
	inv, _ := turns(twoCalls(), textResponse("unused"))
	exec := &toolExec{}
	p := newToolRuntime(t, inv, exec)
	// Cancel after the invocation is appended, before final admission.
	p.store.setHook(onAppends(map[int32]appendHook{appendInvocation: afterAppend(cancelActive(t, p))}))
	res, err := runWait(p.rt, userRun("hello"))
	if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || res.ToolCalls != 1 || inv.calls.Load() != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if exec.prepares.Load() != 1 || exec.executes.Load() != 0 {
		t.Fatalf("prepares = %d, executes = %d", exec.prepares.Load(), exec.executes.Load())
	}
	s := p.loaded(t, p.sid)
	calls := requestedCalls(s)[0]
	if _, ok := invocationOf(s, calls[0]); !ok {
		t.Fatal("invocation not accepted")
	}
	requireDisposition(t, s, calls[0], notInvokedDisposition(session.ToolNotInvokedCancelled))
	requireUninvoked(t, s, calls[1])
	requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
	requireEnded(t, s, res.RunID, session.RunEndedCancelled)
	mustIdle(t, p.rt)
}

func TestToolCycleToolErrors(t *testing.T) {
	t.Run("prepare error", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
			return toolexec.Preparation{}, errPrepare
		}}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, errPrepare) || res.EndReason != session.RunEndedError || res.ToolCalls != 1 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if exec.prepares.Load() != 1 || exec.executes.Load() != 0 {
			t.Fatalf("prepares = %d, executes = %d", exec.prepares.Load(), exec.executes.Load())
		}
		s := p.loaded(t, p.sid)
		calls := requestedCalls(s)[0]
		requireUninvoked(t, s, calls[0])
		requireDisposition(t, s, calls[0], notInvokedDisposition(session.ToolNotInvokedInfrastructureFailed))
		requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedOther))
		requireEnded(t, s, res.RunID, session.RunEndedError)
		requireContains(t, "durable history", durableBytes(t, p), nil, []string{errPrepare.Error()})
		mustIdle(t, p.rt)
	})
	t.Run("oversized invocation settles as preparation failed and continues", func(t *testing.T) {
		inv, log := turns(oneCall(), textResponse("done"))
		big := string(bigBytes(200)) // exceeds MaxStringBytes
		exec := &toolExec{prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
			return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: "read", Arguments: value.Map{"blob": value.String(big)}}}, nil
		}}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 2 || res.ToolCalls != 1 || inv.calls.Load() != 2 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if exec.executes.Load() != 0 {
			t.Fatalf("executes = %d", exec.executes.Load())
		}
		s := p.loaded(t, p.sid)
		call := requestedCalls(s)[0][0]
		requireUninvoked(t, s, call)
		requireDisposition(t, s, call, notInvokedDisposition(session.ToolNotInvokedPreparationFailed))
		requireContains(t, "durable history", durableBytes(t, p), nil, []string{big[:64]})
		if r := toolResults(log.all()[1]); len(r) != 1 || !strings.Contains(partsText(r[0].Parts), "could not be prepared") {
			t.Fatalf("turn 2 tool results = %+v", r)
		}
	})
	t.Run("execute error", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			return textOutcome(session.ToolReturnSuccess, "IGNORED_OUTPUT"), errExecute
		}}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, errExecute) || res.EndReason != session.RunEndedError || res.ToolCalls != 1 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if exec.prepares.Load() != 1 || exec.executes.Load() != 1 {
			t.Fatalf("prepares = %d, executes = %d", exec.prepares.Load(), exec.executes.Load())
		}
		s := p.loaded(t, p.sid)
		calls := requestedCalls(s)[0]
		requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateOther))
		requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedOther))
		requireEnded(t, s, res.RunID, session.RunEndedError)
		requireContains(t, "durable history", durableBytes(t, p), nil, []string{"IGNORED_OUTPUT", errExecute.Error()})
		mustIdle(t, p.rt)
	})
}

func TestToolCycleCancellation(t *testing.T) {
	t.Run("before the first prepare", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		p.store.setHook(onAppends(map[int32]appendHook{appendOutcome1: afterAppend(cancelActive(t, p))}))
		res, err := runWait(p.rt, userRun("hello"))
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || res.ToolCalls != 0 || exec.prepares.Load() != 0 {
			t.Fatalf("run = %+v, %v (prepares %d)", res, err, exec.prepares.Load())
		}
		s := p.loaded(t, p.sid)
		requireNotInvoked(t, s, requestedCalls(s)[0], session.ToolNotInvokedCancelled)
		requireEnded(t, s, res.RunID, session.RunEndedCancelled)
	})
	t.Run("between calls", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		p.store.setHook(onAppends(map[int32]appendHook{appendDisposition: afterAppend(cancelActive(t, p))}))
		res, err := runWait(p.rt, userRun("hello"))
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || res.ToolCalls != 1 ||
			exec.prepares.Load() != 1 || exec.executes.Load() != 1 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		calls := requestedCalls(s)[0]
		requireDisposition(t, s, calls[0], textOutcome(session.ToolReturnSuccess, "ok:read"))
		requireUninvoked(t, s, calls[1])
		requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
		requireEnded(t, s, res.RunID, session.RunEndedCancelled)
	})
	t.Run("during execute", func(t *testing.T) {
		b := newBarrier(t)
		inv, _ := turns(twoCalls(), textResponse("unused"))
		var execErr atomic.Pointer[error]
		exec := &toolExec{execute: func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
			close(b.entered)
			<-ctx.Done()
			err := ctx.Err()
			execErr.Store(&err)
			// A cooperative tool that observed cancellation must not fabricate
			// a return; its outcome is ignored with the error.
			return textOutcome(session.ToolReturnSuccess, "LATE_OUTPUT"), err
		}}
		p := newToolRuntime(t, inv, exec)
		run := startRun(t, p.rt, userRun("hello"))
		done := waitAsync(context.Background(), run)
		b.await(t)
		if err := run.Cancel(); err != nil {
			t.Fatal(err)
		}
		out := receive(t, done)
		if !cancelledErr(out.err) || out.res.EndReason != session.RunEndedCancelled || out.res.ToolCalls != 1 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", out.res, out.err)
		}
		if e := execErr.Load(); e == nil || !errors.Is(*e, context.Canceled) {
			t.Fatal("Execute context was not canceled")
		}
		s := p.loaded(t, p.sid)
		calls := requestedCalls(s)[0]
		requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateCancelled))
		requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
		requireEnded(t, s, out.res.RunID, session.RunEndedCancelled)
		requireContains(t, "durable history", durableBytes(t, p), nil, []string{"LATE_OUTPUT"})
	})
	t.Run("before the next turn's request", func(t *testing.T) {
		inv, _ := turns(oneCall(), textResponse("unused"))
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		p.store.setHook(onAppends(map[int32]appendHook{appendDisposition: afterAppend(cancelActive(t, p))}))
		res, err := runWait(p.rt, userRun("hello"))
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled || res.ModelSteps != 1 ||
			res.ToolCalls != 1 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		requireDisposition(t, s, requestedCalls(s)[0][0], textOutcome(session.ToolReturnSuccess, "ok:read"))
		if c := countRecords(s); c.requests != 1 || c.responses != 1 {
			t.Fatalf("Turn 2 request committed: %+v", c)
		}
		requireEnded(t, s, res.RunID, session.RunEndedCancelled)
	})
	t.Run("while paused at tool invocation commit", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		p.store.setHook(onAppends(map[int32]appendHook{appendInvocation: failAppend}))
		run := startRun(t, p.rt, userRun("hello"))
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageTools || exec.executes.Load() != 0 {
			t.Fatalf("paused = %+v, %v", paused, err)
		}
		if err := run.Cancel(); err != nil {
			t.Fatalf("Cancel() = %v", err)
		}
		p.store.setHook(nil)
		res, err := retryWait(t, run)
		if !cancelledErr(err) || res.EndReason != session.RunEndedCancelled ||
			exec.executes.Load() != 0 || inv.calls.Load() != 1 || res.ToolCalls != 1 {
			t.Fatalf("retried run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		calls := requestedCalls(s)[0]
		requireDisposition(t, s, calls[0], notInvokedDisposition(session.ToolNotInvokedCancelled))
		requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedCancelled))
		requireEnded(t, s, res.RunID, session.RunEndedCancelled)
	})
}

func TestToolCycleGracefulShutdownDuringTools(t *testing.T) {
	b := newBarrier(t)
	inv, _ := turns(twoCalls(), textResponse("unused"))
	exec := &toolExec{execute: func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
		close(b.entered)
		<-ctx.Done()
		return toolexec.Outcome{}, ctx.Err()
	}}
	p := newToolRuntime(t, inv, exec)
	done := waitAsync(context.Background(), startRun(t, p.rt, userRun("hello")))
	b.await(t)
	shut := make(chan error, 1)
	go func() { shut <- p.g.Shutdown(context.Background()) }()
	out := receive(t, done)
	if !shutdownErr(out.err) || out.res.EndReason != session.RunEndedInterrupted || inv.calls.Load() != 1 || exec.prepares.Load() != 1 {
		t.Fatalf("run = %+v, %v", out.res, out.err)
	}
	// The closeout was recorded before the gate shut down.
	requireCleanHandoff(t, p, shut, out.res.RunID)
	s := p.loaded(t, p.sid)
	calls := requestedCalls(s)[0]
	requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateExecutorLost))
	requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedInterrupted))
}

func TestToolCycleCaptureFailures(t *testing.T) {
	t.Run("malformed preparation", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		exec := &toolExec{prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
			return toolexec.Preparation{}, nil // neither branch
		}}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, toolexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed || res.ToolCalls != 0 ||
			exec.executes.Load() != 0 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		if end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed); !end.BulkToolCloseout() {
			t.Fatal("capture failure is not a bulk tool closeout")
		}
		if invs, disps := toolFacts(s); invs != 0 || disps != 0 {
			t.Fatalf("tool facts = %d, %d", invs, disps)
		}
		for _, call := range requestedCalls(s)[0] {
			if got := settlementOf(t, s, call); got != session.ToolSettlementNotInvoked {
				t.Fatalf("settlement of %v = %v", call, got)
			}
		}
	})
	t.Run("over-limit outcome after execution", func(t *testing.T) {
		inv, _ := turns(twoCalls(), textResponse("unused"))
		big := string(bigBytes(200)) // exceeds MaxStringBytes
		exec := &toolExec{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			return textOutcome(session.ToolReturnSuccess, big), nil
		}}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if !errors.Is(err, toolexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed || res.ToolCalls != 0 ||
			exec.executes.Load() != 1 || inv.calls.Load() != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		if end := requireEnded(t, s, res.RunID, session.RunEndedCaptureFailed); !end.BulkToolCloseout() {
			t.Fatal("capture failure is not a bulk tool closeout")
		}
		// No output is silently truncated or omitted into a disposition: the
		// executed call derives indeterminate, never not invoked.
		calls := requestedCalls(s)[0]
		if invs, disps := toolFacts(s); invs != 1 || disps != 0 {
			t.Fatalf("tool facts = %d, %d", invs, disps)
		}
		if got := settlementOf(t, s, calls[0]); got != session.ToolSettlementIndeterminate {
			t.Fatalf("executed call settlement = %v", got)
		}
		if got := settlementOf(t, s, calls[1]); got != session.ToolSettlementNotInvoked {
			t.Fatalf("sibling settlement = %v", got)
		}
		requireContains(t, "durable history", durableBytes(t, p), nil, []string{big[:64]})
	})
	t.Run("explicitly truncated output continues", func(t *testing.T) {
		inv, log := turns(oneCall(), textResponse("done"))
		// The executor budgets half of the string limit, leaving room for the
		// projected truncation notice that shares the result's text part.
		exec := &toolExec{execute: func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			full := strings.Repeat("x", 500)
			return toolexec.Outcome{Returned: &session.ToolReturned{
				Status: session.ToolReturnSuccess,
				Output: textOutput(session.ToolCaptureTruncated, full[:in.Limits.MaxStringBytes/2]),
			}}, nil
		}}
		p := newToolRuntime(t, inv, exec)
		res, err := runWait(p.rt, userRun("hello"))
		if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 2 || res.ToolCalls != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		s := p.loaded(t, p.sid)
		limit := p.config().Session.Policy.PayloadLimits.MaxStringBytes / 2
		requireDisposition(t, s, requestedCalls(s)[0][0], toolexec.Outcome{Returned: &session.ToolReturned{
			Status: session.ToolReturnSuccess, Output: textOutput(session.ToolCaptureTruncated, strings.Repeat("x", limit)),
		}})
		if r := toolResults(log.all()[1]); len(r) != 1 || !strings.Contains(partsText(r[0].Parts), "Tool output is incomplete.") {
			t.Fatalf("turn 2 tool results = %+v", r)
		}
	})
}

func TestToolCycleMaxModelSteps(t *testing.T) {
	t.Run("negative is invalid", func(t *testing.T) {
		inv, _ := turns()
		p := newToolRuntime(t, inv, &toolExec{})
		appends := p.store.appends.Load()
		in := userRun("hello")
		in.MaxModelSteps = -1
		if run, err := p.rt.StartRun(in); !errors.Is(err, resourcegroup.ErrInvalid) || run != nil {
			t.Fatalf("StartRun() = %v, %v", run, err)
		}
		if p.store.appends.Load() != appends || inv.calls.Load() != 0 {
			t.Fatal("invalid run did work")
		}
		mustIdle(t, p.rt)
	})
	t.Run("limit reached when the response requests tools", func(t *testing.T) {
		inv, _ := turns(oneCall(), callsResponse(requested("call-2", "write", `{}`)), textResponse("unused"))
		exec := &toolExec{}
		p := newToolRuntime(t, inv, exec)
		in := userRun("hello")
		in.MaxModelSteps = 2
		res, err := runWait(p.rt, in)
		if err != nil || res.EndReason != session.RunEndedLimit || res.Stage != sessionruntime.RunStageCompleted ||
			res.ModelSteps != 2 || res.ToolCalls != 1 || len(res.RequestedCalls) != 1 || inv.calls.Load() != 2 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		// Turn 2's call is neither prepared nor executed.
		if exec.prepares.Load() != 1 || exec.executes.Load() != 1 {
			t.Fatalf("prepares = %d, executes = %d", exec.prepares.Load(), exec.executes.Load())
		}
		s := p.loaded(t, p.sid)
		if end := requireEnded(t, s, res.RunID, session.RunEndedLimit); !end.BulkToolCloseout() {
			t.Fatal("step limit is not a bulk tool closeout")
		}
		limited := requestedCalls(s)[1][0]
		if _, ok := dispositionOf(s, limited); ok || settlementOf(t, s, limited) != session.ToolSettlementNotInvoked {
			t.Fatal("limited call was not bulk-settled as not invoked")
		}
		requireUninvoked(t, s, limited)
	})
	t.Run("limit reached without tools completes", func(t *testing.T) {
		inv, _ := turns(textResponse("done"))
		p := newToolRuntime(t, inv, &toolExec{})
		in := userRun("hello")
		in.MaxModelSteps = 1
		res, err := runWait(p.rt, in)
		if err != nil || res.EndReason != session.RunEndedCompleted || res.ModelSteps != 1 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCompleted)
	})
}

func TestToolCycleRefusedNextTurnRequestClosesRun(t *testing.T) {
	for name, tc := range map[string]struct {
		resp    *session.ModelResponse
		execute func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error)
		reason  session.RunEndedReason
		err     error
	}{
		"unmatched private replay data fails construction": {
			resp: func() *session.ModelResponse {
				r := callsResponse(requested("call-1", "read", `{}`))
				r.Items[0].Private = &session.OpaqueProviderData{Producer: "p", Format: "f", Version: 1, Data: []byte("opaque")}
				return r
			}(),
			reason: session.RunEndedError,
			err:    modelrequest.ErrIncompatiblePrivateReplay,
		},
		"projected results exceed limits": {
			resp: oneCall(),
			execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
				// JSON output fits its byte-string limit but projects to a
				// text part beyond MaxStringBytes.
				blob := []byte(`"` + strings.Repeat("j", 300) + `"`)
				return toolexec.Outcome{Returned: &session.ToolReturned{Status: session.ToolReturnSuccess, Output: session.ToolOutput{
					Capture: session.ToolCaptureComplete, Parts: []session.ToolOutputPart{{JSON: &blob}},
				}}}, nil
			},
			reason: session.RunEndedLimit,
			err:    codec.ErrLimitExceeded,
		},
	} {
		t.Run(name, func(t *testing.T) {
			inv, _ := turns(tc.resp, textResponse("unused"))
			exec := &toolExec{execute: tc.execute}
			p := newToolRuntime(t, inv, exec)
			res, err := runWait(p.rt, userRun("hello"))
			if err == nil || errors.Is(err, session.ErrAcceptanceUnknown) || (tc.err != nil && !errors.Is(err, tc.err)) ||
				res.EndReason != tc.reason || res.Stage != sessionruntime.RunStageCompleted || res.ModelSteps != 1 ||
				res.RunID == (session.RunID{}) || res.UserInputID == (session.UserInputID{}) || inv.calls.Load() != 1 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			s := p.loaded(t, p.sid)
			requireEnded(t, s, res.RunID, tc.reason)
			if c := countRecords(s); c.requests != 1 || c.inputs != 1 {
				t.Fatalf("records = %+v", c)
			}
			// The run closed cleanly and the runtime is idle, so a later run is
			// not refused as overlapping an active run. (The retained results
			// still project the same way, so that run's own request fails
			// construction again before append, starting nothing.)
			if s.ActiveRun() != (session.RunID{}) {
				t.Fatalf("active run = %v", s.ActiveRun())
			}
			mustIdle(t, p.rt)
			next, nextErr := runWait(p.rt, userRun("next"))
			if nextErr == nil || errors.Is(nextErr, session.ErrTransition) || nextErr.Error() != err.Error() ||
				next.RequestCommit.Proposal != (history.CommitRef{}) || inv.calls.Load() != 1 {
				t.Fatalf("next run = %+v, %v", next, nextErr)
			}
			if active := p.loaded(t, p.sid).ActiveRun(); active != (session.RunID{}) {
				t.Fatalf("next run stranded %v", active)
			}
		})
	}
}

func TestToolCycleLeaseLossWritesNothing(t *testing.T) {
	b := newBarrier(t)
	inv, _ := turns(twoCalls(), textResponse("unused"))
	exec := &toolExec{execute: func(ctx context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
		close(b.entered)
		<-ctx.Done()
		return toolexec.Outcome{}, ctx.Err()
	}}
	p := newToolRuntime(t, inv, exec)
	done := waitAsync(context.Background(), startRun(t, p.rt, userRun("hello")))
	b.await(t)
	appends := p.store.appends.Load()
	if err := p.loseLease(); err != nil {
		t.Fatal(err)
	}
	out := receive(t, done)
	// Involuntary lease loss cancels ownership and concurrently shuts down the
	// gate, so the post-Execute disposition commit can observe either error.
	lostErr := errors.Is(out.err, context.Canceled) || errors.Is(out.err, resourcegroup.ErrGroupShuttingDown)
	if !lostErr || out.res.Stage != sessionruntime.RunStageTools || out.res.EndReason != "" || out.res.ToolCalls != 0 || exec.prepares.Load() != 1 || inv.calls.Load() != 1 {
		t.Fatalf("run = %+v, %v", out.res, out.err)
	}
	if p.store.appends.Load() != appends {
		t.Fatal("disposition or closeout written under lost ownership")
	}
	s := p.loaded(t, p.sid)
	if invs, disps := toolFacts(s); invs != 1 || disps != 0 || countRecords(s).ended != 0 || s.ActiveRun() != out.res.RunID {
		t.Fatalf("tool facts = %d, %d; records = %+v; active = %v", invs, disps, countRecords(s), s.ActiveRun())
	}
}

// TestToolCycleExecutorShuttingDownErrorStillClosesRun proves that an Executor
// returning resourcegroup.ErrGroupShuttingDown (for example from a concurrently
// draining sibling resource or another group) while this runtime's gate is
// still open closes out the run with RunEndedError instead of stranding it.
func TestToolCycleExecutorShuttingDownErrorStillClosesRun(t *testing.T) {
	inv, _ := turns(twoCalls(), textResponse("unused"))
	execErr := fmt.Errorf("sibling environment: %w", resourcegroup.ErrGroupShuttingDown)
	exec := &toolExec{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
		return toolexec.Outcome{}, execErr
	}}
	p := newToolRuntime(t, inv, exec)
	res, err := runWait(p.rt, userRun("hello"))
	if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || res.EndReason != session.RunEndedError ||
		res.Stage != sessionruntime.RunStageCompleted || res.ToolCalls != 1 {
		t.Fatalf("run = %+v, %v; want RunEndedError + ErrGroupShuttingDown", res, err)
	}
	s := p.loaded(t, p.sid)
	calls := requestedCalls(s)[0]
	requireDisposition(t, s, calls[0], indeterminateDisposition(session.ToolIndeterminateOther))
	requireDisposition(t, s, calls[1], notInvokedDisposition(session.ToolNotInvokedOther))
	requireEnded(t, s, res.RunID, session.RunEndedError)
	mustIdle(t, p.rt)
}

func TestToolCycleSubscriptionsObserveEveryTurn(t *testing.T) {
	sc := newScripted()
	exec := &toolExec{}
	p := newToolRuntime(t, sc, exec)
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{Buffer: 64})
	run := startRun(t, p.rt, userRun("hello"))
	evs := requireEvents(t, sub, runStart...)
	if rs := evs[0].RunStage; rs.RunID != (session.RunID{}) || rs.RequestID != (session.ModelRequestID{}) {
		t.Fatalf("turn 1 request stage = %+v", rs)
	}

	sc.emit(t, delta(1))
	p1 := requireEvents(t, sub, progress)[0].ModelProgress
	turn1, runID := p1.RequestID, p1.RunID
	if turn1 == (session.ModelRequestID{}) || turn1.RunID() != runID {
		t.Fatalf("turn 1 progress = %+v", p1)
	}
	sc.finish(t, modelexec.Outcome{Response: oneCall()}, nil)
	turnEvents := requireEvents(t, sub,
		stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageTools), committed, committed,
		stage(sessionruntime.RunStageRequestCommit), committed, stage(sessionruntime.RunStageAdmission), stage(sessionruntime.RunStageInvoke))
	if rs := turnEvents[2].RunStage; rs.RunID != runID || rs.RequestID != turn1 {
		t.Fatalf("tools stage = %+v", rs)
	}
	if rs := turnEvents[5].RunStage; rs.RunID != runID || rs.RequestID != (session.ModelRequestID{}) {
		t.Fatalf("turn 2 request stage = %+v", rs)
	}
	// Each tool fact is its own run commit.
	for i, check := range map[int]func(session.RecordView) bool{
		3: func(r session.RecordView) bool { _, ok := r.ToolInvocation(); return ok },
		4: func(r session.RecordView) bool { _, ok := r.ToolDisposition(); return ok },
	} {
		c := turnEvents[i].Committed
		recs, err := c.Snapshot.RecordsBetween(c.PrevHead, c.Snapshot.Head())
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for r := range recs {
			n++
			if !check(r) {
				t.Fatalf("event %d committed %s", i, r.Kind())
			}
		}
		if n != 1 || c.Source != sessionruntime.CommitSourceRun || c.Run != run {
			t.Fatalf("event %d = %d records, source %v", i, n, c.Source)
		}
	}
	// Turn 1's provisional response was cleared by its accepted outcome, and
	// Turn 2 has not streamed yet.
	if mid, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); mid.Provisional != nil {
		t.Fatalf("provisional before turn 2 progress = %+v", mid.Provisional)
	}

	sc.emit(t, delta(2))
	p2 := requireEvents(t, sub, progress)[0].ModelProgress
	turn2 := p2.RequestID
	if turn2 == (session.ModelRequestID{}) || turn2 == turn1 || p2.RunID != runID || turn2.RunID() != runID {
		t.Fatalf("turn 2 progress = %+v", p2)
	}
	if mid, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{}); mid.Provisional == nil ||
		mid.Provisional.RequestID != turn2 || provisionalText(mid.Provisional) != deltaText(2, 2) {
		t.Fatalf("turn 2 provisional = %+v", mid.Provisional)
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse("done")}, nil)
	tail := requireEvents(t, sub, runResolved...)
	end := tail[4].RunEnded
	if end.RunID != runID || end.Result.RequestID != turn2 || end.Result.ModelSteps != 2 || end.Result.ToolCalls != 1 || end.Err != nil {
		t.Fatalf("ended = %+v", end)
	}
	if requireChain(t, st.Snapshot.Head(), slices.Concat(evs, turnEvents, tail)) != p.snapshot(t).Head() {
		t.Fatal("committed events do not reach the head")
	}
	requireNoEvent(t, sub)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted || exec.executes.Load() != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
}
