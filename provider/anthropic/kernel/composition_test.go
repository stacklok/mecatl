package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/engine/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/engine/kernel/modelresilience"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

const (
	lookupToolName   = "lookup_codeword"
	lookupToolSchema = `{"type":"object","properties":{"topic":{"type":"string"}},"required":["topic"]}`
	lookupCallID     = "toolu_lookup_1"
	lookupArgs       = `{"topic":"  Kernel-Smoke  "}`
	privateDiagNote  = "private-diag:lookup-internal-only"

	// Opaque replay payloads use base64-style bytes so byte-exact replay is
	// distinguishable from any re-encoding.
	sigSummarized = "EqQBCkYIBRgCKkB+summarized/SIG=="
	sigOmitted    = "EpwBCkYIBRgCKkB+omitted/SIG=="
	redactedData  = "EmwKAhgBEgy+redacted/DATA=="
	thinkingText  = "Need the codeword first."
)

// wallClock implements resourcegroup.Clock and modelresilience.Clock against
// real time with deterministic timer cleanup.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

func (wallClock) Wait(ctx context.Context, until time.Time) error {
	d := time.Until(until)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// recordingStore wraps a mem.Store to capture every committed CBOR byte slice
// for leak inspection and optionally refuse writes during cold loading.
type recordingStore struct {
	store    *mem.Store
	readOnly atomic.Bool
	writes   atomic.Int32

	mu      sync.Mutex
	commits [][]byte
}

func newRecordingStore() *recordingStore {
	return &recordingStore{store: mem.New(func() time.Time { return time.Now().UTC() })}
}

func (r *recordingStore) resolve(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
	b, err := r.store.OpenGroup(ctx, gid)
	if err != nil {
		return nil, err
	}
	return &recordingGroupBackend{Backend: b, rec: r}, nil
}

func (r *recordingStore) allCommittedBytes() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]byte, len(r.commits))
	for i, c := range r.commits {
		out[i] = bytes.Clone(c)
	}
	return out
}

type recordingGroupBackend struct {
	groupstorage.Backend
	rec *recordingStore
}

func (b *recordingGroupBackend) Bind(gen groupstorage.Generation, id engineid.ID) history.Backend {
	return &recordingHistoryBackend{Backend: b.Backend.Bind(gen, id), rec: b.rec}
}

type recordingHistoryBackend struct {
	history.Backend
	rec *recordingStore
}

func (b *recordingHistoryBackend) Append(ctx context.Context, id engineid.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	b.rec.writes.Add(1)
	if b.rec.readOnly.Load() {
		return history.Observation{}, errors.New("read-only backend: append forbidden during cold reconstruction")
	}
	obs, err := b.Backend.Append(ctx, id, expected, c)
	if err == nil && obs.Commit == c.Ref {
		b.rec.mu.Lock()
		b.rec.commits = append(b.rec.commits, bytes.Clone(c.Bytes))
		b.rec.mu.Unlock()
	}
	return obs, err
}

// codewordExecutor is a harmless, deterministic in-memory tool executor. A
// non-empty status overrides the default success return.
type codewordExecutor struct {
	nonce  string
	status session.ToolReturnStatus

	prepareCount atomic.Int32
	execCount    atomic.Int32
}

func (*codewordExecutor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	return toolexec.ConcurrencyParallelRead
}

func (e *codewordExecutor) Prepare(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	e.prepareCount.Add(1)
	var args struct {
		Topic string `json:"topic"`
	}
	if in.Call.Name() != lookupToolName || json.Unmarshal(in.Call.Arguments().Copy(), &args) != nil || strings.TrimSpace(args.Topic) == "" {
		return toolexec.Preparation{NotInvoked: &session.ToolDisposition{
			NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPreparationFailed},
		}}, nil
	}
	return toolexec.Preparation{Invocation: &session.ToolInvocation{
		Name:      lookupToolName,
		Arguments: value.Map{"canonical_topic": value.String(strings.ToLower(strings.TrimSpace(args.Topic)))},
	}}, nil
}

func (e *codewordExecutor) Execute(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
	e.execCount.Add(1)
	status, out := session.ToolReturnSuccess, "codeword:"+e.nonce
	if e.status != "" {
		status, out = e.status, "lookup failed for "+e.nonce
	}
	diag := privateDiagNote
	return toolexec.Outcome{
		Diagnostic: &diag,
		Returned: &session.ToolReturned{
			Status: status,
			Output: session.ToolOutput{
				Capture: session.ToolCaptureComplete,
				Parts:   []session.ToolOutputPart{{Content: &session.ContentPart{Text: &out}}},
			},
		},
	}, nil
}

type failInvoker struct{ calls atomic.Int32 }

func (f *failInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	f.calls.Add(1)
	return modelexec.Outcome{}, errors.New("unexpected model invocation during cold reconstruction")
}

type failExecutor struct{ calls atomic.Int32 }

func (f *failExecutor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	f.calls.Add(1)
	return toolexec.ConcurrencySerial
}

func (f *failExecutor) Prepare(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
	f.calls.Add(1)
	return toolexec.Preparation{}, errors.New("unexpected tool prepare during cold reconstruction")
}

func (f *failExecutor) Execute(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
	f.calls.Add(1)
	return toolexec.Outcome{}, errors.New("unexpected tool execute during cold reconstruction")
}

// observingInvoker records what the layer above hands the Invoker stack: the
// logical request, the request identity on the context, and the final Outcome.
type observingInvoker struct {
	inner modelexec.Invoker

	mu      sync.Mutex
	reqs    []modelrequest.Request
	reqIDs  []session.ModelRequestID
	outcome []modelexec.Outcome
}

func (o *observingInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	id, _ := modelexec.RequestIDFromContext(ctx)
	out, err := o.inner.Invoke(ctx, req, emit)
	o.mu.Lock()
	o.reqs = append(o.reqs, req)
	o.reqIDs = append(o.reqIDs, id)
	o.outcome = append(o.outcome, out)
	o.mu.Unlock()
	return out, err
}

// gateClock is a modelresilience.Clock whose Wait blocks until release is
// closed, so a test observes WaitingRetry before the retry proceeds.
type gateClock struct{ release chan struct{} }

func (gateClock) Now() time.Time { return time.Now().UTC() }

func (c gateClock) Wait(ctx context.Context, _ time.Time) error {
	select {
	case <-c.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return errors.New("gateClock: WaitingRetry status was never observed")
	}
}

// wireLog captures every HTTP request the loopback server receives.
type wireLog struct {
	mu      sync.Mutex
	bodies  []map[string]any
	raw     [][]byte
	headers []http.Header
}

func (l *wireLog) record(r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	l.mu.Lock()
	l.bodies = append(l.bodies, body)
	l.raw = append(l.raw, raw)
	l.headers = append(l.headers, r.Header.Clone())
	l.mu.Unlock()
}

func (l *wireLog) snapshot() ([]map[string]any, [][]byte, []http.Header) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]map[string]any(nil), l.bodies...), append([][]byte(nil), l.raw...), append([]http.Header(nil), l.headers...)
}

// writeSSE writes and flushes frames, setting the SSE content type first.
func writeSSE(w http.ResponseWriter, frames ...string) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	}
	flusher, _ := w.(http.Flusher)
	for _, f := range frames {
		_, _ = io.WriteString(w, f)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// awaitGate blocks the handler until gate closes or the request is canceled.
func awaitGate(r *http.Request, gate <-chan struct{}) bool {
	select {
	case <-gate:
		return true
	case <-r.Context().Done():
		return false
	}
}

func compositionPolicies() (codec.Limits, session.Policy, history.Policy) {
	limits := codec.Limits{
		MaxBytes:              64 * 1024,
		MaxStringBytes:        16 * 1024,
		MaxByteStringBytes:    16 * 1024,
		MaxArrayElements:      128,
		MaxMapPairs:           128,
		MaxDepth:              12,
		MaxNodes:              8192,
		MaxCollectionElements: 2048,
	}
	sessPolicy := session.Policy{
		CommitLimits:           limits,
		PayloadLimits:          limits,
		MaxRecordsPerCommit:    32,
		SoftMaxRetainedRecords: 256,
		MaxRetainedRecords:     256,
		SoftMaxPayloadBytes:    512 * 1024,
		MaxPayloadBytes:        512 * 1024,
		SoftMaxDecodedWork:     1 << 24,
		MaxDecodedWork:         1 << 24,
	}
	histPolicy := history.Policy{
		CommitLimits:   limits,
		RetryWindow:    16,
		MaxPageBytes:   limits.MaxBytes,
		MaxPageCommits: 16,
	}
	return limits, sessPolicy, histPolicy
}

func newCompositionManager(t *testing.T, rec *recordingStore) *resourcegroup.Manager {
	t.Helper()
	mgr, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage:  rec.resolve,
		Clock:           wallClock{},
		LeaseDuration:   5 * time.Second,
		RenewInterval:   1 * time.Second,
		AttemptTimeout:  2 * time.Second,
		RetryInterval:   25 * time.Millisecond,
		ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return mgr
}

// compositionEnv is one live resource group over a recording store.
type compositionEnv struct {
	rec        *recordingStore
	mgr        *resourcegroup.Manager
	gid        groupid.GroupID
	group      *resourcegroup.Group
	limits     codec.Limits
	sessPolicy session.Policy
	histPolicy history.Policy
}

func newCompositionEnv(ctx context.Context, t *testing.T) *compositionEnv {
	t.Helper()
	env := &compositionEnv{rec: newRecordingStore(), gid: groupid.NewGroupID()}
	env.mgr = newCompositionManager(t, env.rec)
	t.Cleanup(func() { _ = env.mgr.Shutdown(context.Background()) })
	group, err := env.mgr.Load(ctx, env.gid)
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	env.group = group
	env.limits, env.sessPolicy, env.histPolicy = compositionPolicies()
	return env
}

// newRuntime creates a Session in env with binding, tools, and root
// instructions authored before any run.
func (env *compositionEnv) newRuntime(ctx context.Context, t *testing.T, inv modelexec.Invoker, exec toolexec.Executor, binding session.ModelBinding, tools []session.ToolDefinition) (*sessionruntime.SessionRuntime, sessionid.SessionID) {
	t.Helper()
	rt, sid, err := sessionruntime.Create(ctx, env.group, sessionruntime.StaticConfig(sessionruntime.Config{
		Session:           session.Config{Policy: env.sessPolicy, InstanceID: 1},
		History:           env.histPolicy,
		Clock:             wallClock{},
		CommitTimeout:     2 * time.Second,
		SettlementTimeout: 5 * time.Second,
		Invoker:           inv,
		ToolExecutor:      exec,
	}))
	if err != nil {
		t.Fatalf("sessionruntime.Create: %v", err)
	}
	if _, err := rt.Commit(ctx, func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceModelBinding(binding); err != nil {
			return err
		}
		if err := a.ReplaceRootInstructions(session.RootInstructions{Blocks: []session.InstructionBlock{{
			Key:    "harness/composition",
			Parts:  []session.ContentPart{{Text: new("Always use lookup_codeword before answering.")}},
			Source: session.ContentSource{Description: "composition instructions"},
		}}}); err != nil {
			return err
		}
		if len(tools) > 0 {
			return a.ReplaceToolCatalog(session.ToolCatalog{Tools: tools})
		}
		return nil
	}); err != nil {
		t.Fatalf("initial session setup Commit: %v", err)
	}
	return rt, sid
}

func lookupTools() []session.ToolDefinition {
	return []session.ToolDefinition{{
		Name:           lookupToolName,
		Description:    "Look up the deterministic codeword for a topic.",
		ArgumentSchema: []byte(lookupToolSchema),
	}}
}

// thinkingBinding authors an adaptive, summarized-thinking binding through the
// typed ModelOptions surface.
func thinkingBinding(t *testing.T, route, model string) session.ModelBinding {
	t.Helper()
	return session.ModelBinding{
		Route:     route,
		APIFlavor: APIFlavor,
		Model:     model,
		Settings: modelOptionsSettings(t,
			ModelOptions{ThinkingMode: ThinkingModeAdaptive, ThinkingDisplay: ThinkingDisplaySummarized},
			new("high"), new(int64(2048))),
	}
}

// privateReplayParams selects this adapter's thinking and redacted_thinking
// envelopes produced under binding.
func privateReplayParams(binding session.ModelBinding) modelrequestformat.ParametersV1 {
	var p modelrequestformat.ParametersV1
	for _, kind := range []string{PrivateKindThinking, PrivateKindRedactedThinking} {
		p.PrivateReplay = append(p.PrivateReplay, modelrequestformat.PrivateReplaySelector{
			SourceRoute:     binding.Route,
			SourceAPIFlavor: binding.APIFlavor,
			SourceModel:     binding.Model,
			Adapter:         Adapter,
			Kind:            kind,
			Version:         PrivateVersion,
		})
	}
	return p
}

func userRun(text string, params modelrequestformat.ParametersV1, maxTurns int) sessionruntime.RunInput {
	return sessionruntime.RunInput{
		UserInput:  &session.UserInput{Parts: []session.ContentPart{{Text: new(text)}}},
		Parameters: params,
		MaxTurns:   maxTurns,
	}
}

func runToEnd(ctx context.Context, t *testing.T, rt *sessionruntime.SessionRuntime, in sessionruntime.RunInput) (sessionruntime.RunResult, error) {
	t.Helper()
	run, err := rt.StartRun(in)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	return run.Wait(ctx)
}

// turn1Head streams the private reasoning blocks, visible text, and the
// still-open tool_use block; turn1Tail closes the turn.
func turn1Head() []string {
	return []string{
		msgStart("msg_turn_1", `{"input_tokens":40,"cache_read_input_tokens":0,"cache_creation_input_tokens":12,"output_tokens":1}`),
		blockStart(0, `{"type":"thinking","thinking":"","signature":""}`),
		blockDelta(0, `{"type":"thinking_delta","thinking":`+jsonString(thinkingText)+`}`),
		blockDelta(0, `{"type":"signature_delta","signature":"`+sigSummarized+`"}`),
		blockStop(0),
		blockStart(1, `{"type":"thinking","thinking":"","signature":""}`),
		blockDelta(1, `{"type":"signature_delta","signature":"`+sigOmitted+`"}`),
		blockStop(1),
		blockStart(2, `{"type":"redacted_thinking","data":"`+redactedData+`"}`),
		blockStop(2),
		textBlock(3, "Checking codeword."),
		blockStart(4, `{"type":"tool_use","id":"`+lookupCallID+`","name":"`+lookupToolName+`","input":{}}`),
		blockDelta(4, `{"type":"input_json_delta","partial_json":`+jsonString(lookupArgs)+`}`),
	}
}

func turn1Tail() []string {
	return []string{
		blockStop(4),
		msgDelta(`"tool_use"`, `{"output_tokens":21,"output_tokens_details":{"thinking_tokens":9}}`),
		msgStopFrame,
	}
}

func finalTextTurn(id, text string, inputTokens int) []string {
	return []string{
		msgStart(id, fmt.Sprintf(`{"input_tokens":%d}`, inputTokens)),
		textBlock(0, text),
		msgDelta(`"end_turn"`, `{"output_tokens":14}`),
		msgStopFrame,
	}
}

// findSecrets returns the first needle present in any blob.
func findSecrets(blobs [][]byte, needles ...string) (int, string, bool) {
	for i, b := range blobs {
		for _, n := range needles {
			if n != "" && bytes.Contains(b, []byte(n)) {
				return i, n, true
			}
		}
	}
	return 0, "", false
}

// assertNoSecrets scans blobs for needles after proving, with a planted copy,
// that the scanner detects each needle.
func assertNoSecrets(t *testing.T, what string, blobs [][]byte, needles ...string) {
	t.Helper()
	if len(blobs) == 0 {
		t.Fatalf("%s: nothing to scan", what)
	}
	for _, n := range needles {
		planted := append(append([][]byte(nil), blobs...), []byte("prefix\x00"+n+"\x00suffix"))
		if _, got, ok := findSecrets(planted, n); !ok || got != n {
			t.Fatalf("%s: positive control failed to detect planted %q", what, n)
		}
	}
	if i, n, ok := findSecrets(blobs, needles...); ok {
		t.Fatalf("%s: blob %d leaked %q", what, i, n)
	}
}

func lastRunEnded(t *testing.T, snap session.Snapshot) session.RunEndedView {
	t.Helper()
	for i := snap.RecordCount() - 1; i >= 0; i-- {
		if end, ok := snap.RecordAt(i).RunEnded(); ok {
			return end
		}
	}
	t.Fatal("no RunEnded record found in snapshot")
	return session.RunEndedView{}
}

func committedResponses(snap session.Snapshot) []session.ModelResponse {
	var out []session.ModelResponse
	for i := range snap.RecordCount() {
		if mr, ok := snap.RecordAt(i).ModelResponse(); ok {
			out = append(out, mr.MutableClone())
		}
	}
	return out
}

func committedUsage(snap session.Snapshot) []session.UsageBucket {
	var out []session.UsageBucket
	for i := range snap.RecordCount() {
		if u, ok := snap.RecordAt(i).Usage(); ok {
			if b := u.Report().Buckets(); b.Len() == 1 {
				out = append(out, b.At(0).MutableClone())
			}
		}
	}
	return out
}

func lastFailure(t *testing.T, snap session.Snapshot) session.InvocationFailure {
	t.Helper()
	for i := snap.RecordCount() - 1; i >= 0; i-- {
		if f, ok := snap.RecordAt(i).InvocationFailure(); ok {
			return f.MutableClone()
		}
	}
	t.Fatal("no InvocationFailure record found in snapshot")
	return session.InvocationFailure{}
}

func TestCompositionPrivateReplayModelToolModel(t *testing.T) {
	const (
		apiKey    = "sk-ant-composition-never-leak-5c2e"
		keySubstr = "composition-never-leak-5c2e"
		nonce     = "ANTH-KRNL-OFFLINE-42"
		route     = "loopback-anthropic"
	)

	t.Run("replays_private_reasoning_and_cold_reconstructs", func(t *testing.T) {
		var turn atomic.Int32
		var wire wireLog
		turn1Seen := make(chan struct{})
		turn2Seen := make(chan struct{})
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			wire.record(r)
			switch turn.Add(1) {
			case 1:
				writeSSE(w, turn1Head()...)
				// Hold the turn open until the subscriber observes its
				// provisional progress, so outcome-commit pruning cannot race it.
				if awaitGate(r, turn1Seen) {
					writeSSE(w, turn1Tail()...)
				}
			case 2:
				frames := finalTextTurn("msg_turn_2", "The codeword is codeword:"+nonce, 88)
				writeSSE(w, frames[:2]...)
				if awaitGate(r, turn2Seen) {
					writeSSE(w, frames[2:]...)
				}
			default:
				http.Error(w, "unexpected extra turn", http.StatusInternalServerError)
			}
		})

		ctx := context.Background()
		env := newCompositionEnv(ctx, t)
		obs := &observingInvoker{inner: mustNew(t, WithAPIKey(apiKey), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))}
		exec := &codewordExecutor{nonce: nonce}
		binding := thinkingBinding(t, route, testModel)
		rt, sid := env.newRuntime(ctx, t, obs, exec, binding, lookupTools())

		_, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{Buffer: 128})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		var progress []modelexec.Progress
		var summaries []string
		subDone := make(chan struct{})
		go func() {
			defer close(subDone)
			var reasoning strings.Builder
			var sawOutput, sawCall, sawUsage, closed1, closed2 bool
			for {
				ev, err := sub.Next(ctx)
				if err != nil {
					return
				}
				summaries = append(summaries, ev.Summary())
				if ev.Kind == sessionruntime.EventModelProgress && ev.ModelProgress != nil {
					p := ev.ModelProgress.Progress
					progress = append(progress, p)
					if cd := p.ContentDelta; cd != nil {
						switch cd.Kind {
						case session.ResponseContentReasoning:
							reasoning.WriteString(cd.Text)
						case session.ResponseContentOutput:
							sawOutput = sawOutput || strings.Contains(cd.Text, "Checking")
							if strings.Contains(cd.Text, nonce) && !closed2 {
								closed2 = true
								close(turn2Seen)
							}
						}
					}
					sawCall = sawCall || p.CallDelta != nil
					sawUsage = sawUsage || p.UsageSnapshot != nil
					if !closed1 && sawOutput && sawCall && sawUsage && strings.Contains(reasoning.String(), thinkingText) {
						closed1 = true
						close(turn1Seen)
					}
				}
				if ev.Kind == sessionruntime.EventRunEnded {
					return
				}
			}
		}()

		res, err := runToEnd(ctx, t, rt, userRun("Look up topic kernel-smoke.", privateReplayParams(binding), 4))
		<-subDone
		sub.Close()
		if err != nil {
			t.Fatalf("run.Wait: %v", err)
		}
		if res.EndReason != session.RunEndedCompleted || res.Turns != 2 || res.ToolCalls != 1 {
			t.Fatalf("EndReason=%q Turns=%d ToolCalls=%d, want completed/2/1", res.EndReason, res.Turns, res.ToolCalls)
		}
		if exec.prepareCount.Load() != 1 || exec.execCount.Load() != 1 {
			t.Fatalf("prepare=%d exec=%d, want 1 and 1", exec.prepareCount.Load(), exec.execCount.Load())
		}

		// Live Subscription progress: reasoning/output/call/usage deltas with
		// item indices matching wire blocks; signatures and redacted data never
		// appear in progress.
		var reasoningText, outputText strings.Builder
		var sawCallID, sawUsage bool
		for _, p := range progress {
			if cd := p.ContentDelta; cd != nil {
				switch cd.Kind {
				case session.ResponseContentReasoning:
					if cd.ItemIndex != 0 {
						t.Errorf("reasoning delta ItemIndex = %d, want 0", cd.ItemIndex)
					}
					reasoningText.WriteString(cd.Text)
				case session.ResponseContentOutput:
					outputText.WriteString(cd.Text)
				}
			}
			if cd := p.CallDelta; cd != nil && cd.ProviderCallID == lookupCallID && cd.ItemIndex == 4 {
				sawCallID = true
			}
			sawUsage = sawUsage || p.UsageSnapshot != nil
		}
		if reasoningText.String() != thinkingText || !strings.Contains(outputText.String(), "Checking codeword.") || !sawCallID || !sawUsage {
			t.Errorf("progress: reasoning=%q output=%q call=%t usage=%t", reasoningText.String(), outputText.String(), sawCallID, sawUsage)
		}
		progressBlobs := [][]byte{[]byte(strings.Join(summaries, "\n"))}
		for _, p := range progress {
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatalf("Marshal progress: %v", err)
			}
			progressBlobs = append(progressBlobs, raw)
		}
		assertNoSecrets(t, "subscription progress", progressBlobs, apiKey, keySubstr, sigSummarized, sigOmitted, redactedData)

		// Turn 2 wire request replays the private reasoning byte-for-byte in
		// original block order, then the coalesced tool_result.
		bodies, raws, headers := wire.snapshot()
		if len(bodies) != 2 {
			t.Fatalf("wire requests = %d, want 2", len(bodies))
		}
		for i, h := range headers {
			if v := h.Values("X-Api-Key"); len(v) != 1 || v[0] != apiKey {
				t.Errorf("request %d X-Api-Key mismatch (%d values)", i, len(v))
			}
			if v := h.Values("anthropic-version"); len(v) != 1 || v[0] != "2023-06-01" {
				t.Errorf("request %d anthropic-version = %q", i, v)
			}
			if v := h.Values(providerhttp.SessionHeaderName); len(v) != 1 || v[0] != sid.String() {
				t.Errorf("request %d %s = %q, want [%s]", i, providerhttp.SessionHeaderName, v, sid)
			}
			if h.Get("Authorization") != "" {
				t.Errorf("request %d sent Authorization header", i)
			}
		}
		turn2 := bodies[1]
		if turn2["model"] != testModel || turn2["max_tokens"] != float64(2048) {
			t.Errorf("turn 2 model/max_tokens = %v/%v", turn2["model"], turn2["max_tokens"])
		}
		assertJSON(t, turn2["thinking"], `{"type":"adaptive","display":"summarized"}`)
		assertJSON(t, turn2["output_config"], `{"effort":"high"}`)
		const cc = `{"type":"ephemeral","ttl":"1h"}`
		assertJSON(t, turn2["cache_control"], cc)
		if sys, _ := turn2["system"].([]any); len(sys) == 0 {
			t.Errorf("turn 2 system = %v", turn2["system"])
		} else {
			assertJSON(t, sys[len(sys)-1].(map[string]any)["cache_control"], cc)
		}
		if tools, _ := turn2["tools"].([]any); len(tools) != 1 {
			t.Errorf("turn 2 tools = %v", turn2["tools"])
		} else {
			assertJSON(t, tools[0].(map[string]any)["cache_control"], cc)
		}
		msgs, _ := turn2["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("turn 2 messages = %d, want 3 (user, assistant, user): %s", len(msgs), raws[1])
		}
		assertJSON(t, msgs[0], `{"role":"user","content":[{"type":"text","text":"Look up topic kernel-smoke."}]}`)
		assertJSON(t, msgs[1], `{"role":"assistant","content":[
			{"type":"thinking","thinking":`+jsonString(thinkingText)+`,"signature":"`+sigSummarized+`"},
			{"type":"thinking","thinking":"","signature":"`+sigOmitted+`"},
			{"type":"redacted_thinking","data":"`+redactedData+`"},
			{"type":"text","text":"Checking codeword."},
			{"type":"tool_use","id":"`+lookupCallID+`","name":"`+lookupToolName+`","input":{"topic":"  Kernel-Smoke  "}}
		]}`)
		for _, opaque := range []string{sigSummarized, sigOmitted, redactedData} {
			if !bytes.Contains(raws[1], []byte(`"`+opaque+`"`)) {
				t.Errorf("turn 2 raw body lacks byte-exact %q", opaque)
			}
		}
		user2, _ := msgs[2].(map[string]any)
		content, _ := user2["content"].([]any)
		if user2["role"] != "user" || len(content) != 1 {
			t.Fatalf("turn 2 messages[2] = %s", mustJSON(t, user2))
		}
		result, _ := content[0].(map[string]any)
		if result["type"] != "tool_result" || result["tool_use_id"] != lookupCallID || !strings.Contains(mustJSON(t, result["content"]), "codeword:"+nonce) {
			t.Errorf("turn 2 tool_result = %s", mustJSON(t, result))
		}
		if _, has := result["is_error"]; has {
			t.Errorf("successful tool_result carries is_error: %s", mustJSON(t, result))
		}
		if bytes.Contains(raws[1], []byte(privateDiagNote)) || bytes.Contains(raws[1], []byte(apiKey)) {
			t.Fatal("turn 2 wire body leaked the private tool diagnostic or API key")
		}

		// Live requests handed to the Invoker, for cold CID comparison.
		obs.mu.Lock()
		liveReqs := append([]modelrequest.Request(nil), obs.reqs...)
		liveIDs := append([]session.ModelRequestID(nil), obs.reqIDs...)
		obs.mu.Unlock()
		if len(liveReqs) != 2 || res.Request.CID() != liveReqs[1].CID() {
			t.Fatalf("live requests = %d, RunResult.Request CID mismatch", len(liveReqs))
		}
		liveSnap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("rt.Snapshot: %v", err)
		}

		// Raw committed CBOR keeps the private replay data (it is durable by
		// design) but never the credential.
		commits := env.rec.allCommittedBytes()
		if _, _, ok := findSecrets(commits, sigSummarized); !ok {
			t.Fatal("persisted CBOR lacks the summarized signature; scan coverage is broken")
		}
		assertNoSecrets(t, "committed CBOR", commits, apiKey, keySubstr)

		if err := env.mgr.Shutdown(ctx); err != nil {
			t.Fatalf("live mgr.Shutdown: %v", err)
		}

		// Cold reconstruction over read-only storage with fail-on-call seams.
		env.rec.readOnly.Store(true)
		writesBefore := env.rec.writes.Load()
		coldInv, coldExec := &failInvoker{}, &failExecutor{}
		coldMgr := newCompositionManager(t, env.rec)
		defer func() {
			if err := coldMgr.Shutdown(ctx); err != nil {
				t.Errorf("coldMgr.Shutdown: %v", err)
			}
		}()
		coldGroup, err := coldMgr.Load(ctx, env.gid)
		if err != nil {
			t.Fatalf("coldMgr.Load: %v", err)
		}
		coldRT, err := sessionruntime.Load(ctx, coldGroup, sid, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: env.sessPolicy, InstanceID: 2},
			History:           env.histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           coldInv,
			ToolExecutor:      coldExec,
		}))
		if err != nil {
			t.Fatalf("sessionruntime.Load: %v", err)
		}
		coldSnap, err := coldRT.Snapshot()
		if err != nil {
			t.Fatalf("coldRT.Snapshot: %v", err)
		}
		if coldSnap.RecordCount() != liveSnap.RecordCount() {
			t.Fatalf("cold RecordCount = %d, want %d", coldSnap.RecordCount(), liveSnap.RecordCount())
		}
		if _, active := coldRT.ActiveRun(); active {
			t.Fatal("cold runtime reports an active run")
		}

		rawGroup, err := env.rec.resolve(ctx, env.gid)
		if err != nil {
			t.Fatalf("rec.resolve: %v", err)
		}
		coldHist, err := history.New(rawGroup.Bind(groupstorage.Generation(0), sid.ResourceID()), env.histPolicy)
		if err != nil {
			t.Fatalf("history.New: %v", err)
		}
		coldSession, err := session.Load(ctx, coldHist, sid, session.Config{Policy: env.sessPolicy, InstanceID: 3})
		if err != nil {
			t.Fatalf("session.Load: %v", err)
		}
		directSnap := coldSession.Snapshot()
		if directSnap.RecordCount() != liveSnap.RecordCount() {
			t.Fatalf("direct session.Load RecordCount = %d, want %d", directSnap.RecordCount(), liveSnap.RecordCount())
		}

		// Reloaded Turn 1 response carries per-item private envelopes in order.
		responses := committedResponses(directSnap)
		if len(responses) != 2 || len(responses[0].Items) != 5 {
			t.Fatalf("cold responses = %+v", responses)
		}
		for i, want := range []struct{ kind, data string }{
			{PrivateKindThinking, sigSummarized}, {PrivateKindThinking, sigOmitted}, {PrivateKindRedactedThinking, redactedData},
		} {
			assertPrivate(t, responses[0].Items[i], want.kind, want.data)
		}
		if ev := responses[0].Evidence; ev == nil || deref(ev.Correlation) != "msg_turn_1" {
			t.Errorf("turn 1 Evidence = %+v, want correlation msg_turn_1", ev)
		}
		usage := committedUsage(directSnap)
		if len(usage) != 2 {
			t.Fatalf("cold usage records = %d, want 2", len(usage))
		}
		if deref(usage[0].SelectedRoute) != route || deref(usage[0].SelectedModel) != testModel {
			t.Errorf("usage attribution = %s/%s", deref(usage[0].SelectedRoute), deref(usage[0].SelectedModel))
		}
		assertCounter(t, "turn1 Input", usage[0].Counters.Input, n(52))
		assertCounter(t, "turn1 CacheRead", usage[0].Counters.CacheRead, n(0))
		assertCounter(t, "turn1 CacheWrite", usage[0].Counters.CacheWrite, n(12))
		assertCounter(t, "turn1 Output", usage[0].Counters.Output, n(21))
		assertCounter(t, "turn1 Reasoning", usage[0].Counters.Reasoning, n(9))
		assertCounter(t, "turn2 Input", usage[1].Counters.Input, n(88))
		assertCounter(t, "turn2 Output", usage[1].Counters.Output, n(14))

		// Reconstruct each request from cold state: CIDs equal the live
		// requests, and the reconstructed Turn 2 builds the identical wire
		// conversation.
		for i, id := range liveIDs {
			for name, snap := range map[string]session.Snapshot{"runtime": coldSnap, "direct": directSnap} {
				rebuilt, err := modelrequest.Reconstruct(snap, id, env.limits)
				if err != nil {
					t.Fatalf("%s Reconstruct(%d): %v", name, i, err)
				}
				if rebuilt.CID() != liveReqs[i].CID() {
					t.Errorf("%s reconstructed request %d CID = %s, want %s", name, i, rebuilt.CID(), liveReqs[i].CID())
				}
				if i == 1 {
					built, fail := buildParams(rebuilt, wirePolicy{promptCacheEnabled: true, promptCacheTTL: PromptCacheTTL1h})
					if fail != nil {
						t.Fatalf("buildParams(reconstructed): %s", deref(fail.Explanation))
					}
					assertJSON(t, toMap(t, built.params)["messages"], mustJSON(t, turn2["messages"]))
				}
			}
		}

		if coldInv.calls.Load() != 0 || coldExec.calls.Load() != 0 {
			t.Fatalf("cold model/tool calls = %d/%d, want 0/0", coldInv.calls.Load(), coldExec.calls.Load())
		}
		if got := env.rec.writes.Load(); got != writesBefore {
			t.Fatalf("cold storage writes = %d, want 0", got-writesBefore)
		}
	})

	t.Run("missing_private_replay_selectors_fails_closed", func(t *testing.T) {
		var hits atomic.Int32
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			if hits.Add(1) == 1 {
				writeSSE(w, append(turn1Head(), turn1Tail()...)...)
				return
			}
			http.Error(w, "unexpected extra turn", http.StatusInternalServerError)
		})
		ctx := context.Background()
		env := newCompositionEnv(ctx, t)
		exec := &codewordExecutor{nonce: nonce}
		rt, _ := env.newRuntime(ctx, t, mustNew(t, WithAPIKey(apiKey), WithBaseURL(srv.URL), WithHTTPClient(srv.Client())),
			exec, thinkingBinding(t, route, testModel), lookupTools())

		res, err := runToEnd(ctx, t, rt, userRun("Look up topic kernel-smoke.", modelrequestformat.ParametersV1{}, 4))
		if !errors.Is(err, modelrequest.ErrIncompatiblePrivateReplay) {
			t.Fatalf("run.Wait err = %v, want ErrIncompatiblePrivateReplay", err)
		}
		if res.EndReason != session.RunEndedError || res.Turns != 1 || hits.Load() != 1 || exec.execCount.Load() != 1 {
			t.Fatalf("EndReason=%q Turns=%d hits=%d exec=%d, want error/1/1/1", res.EndReason, res.Turns, hits.Load(), exec.execCount.Load())
		}
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if end := lastRunEnded(t, snap); end.Reason() != session.RunEndedError {
			t.Fatalf("RunEnded = %q, want error", end.Reason())
		}
	})
}

func TestCompositionToolResultWireShapes(t *testing.T) {
	t.Run("returned_error_sets_is_error", func(t *testing.T) {
		var turn atomic.Int32
		var wire wireLog
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			wire.record(r)
			if turn.Add(1) == 1 {
				writeSSE(w, append(turn1Head(), turn1Tail()...)...)
				return
			}
			writeSSE(w, finalTextTurn("msg_after_error", "Lookup failed.", 30)...)
		})
		ctx := context.Background()
		env := newCompositionEnv(ctx, t)
		binding := thinkingBinding(t, "err-route", testModel)
		exec := &codewordExecutor{nonce: "ERR", status: session.ToolReturnError}
		rt, _ := env.newRuntime(ctx, t, mustNew(t, WithAPIKey("sk-test"), WithBaseURL(srv.URL), WithHTTPClient(srv.Client())), exec, binding, lookupTools())

		res, err := runToEnd(ctx, t, rt, userRun("Look it up.", privateReplayParams(binding), 4))
		if err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 2 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		bodies, _, _ := wire.snapshot()
		msgs, _ := bodies[1]["messages"].([]any)
		last, _ := msgs[len(msgs)-1].(map[string]any)
		content, _ := last["content"].([]any)
		if last["role"] != "user" || len(content) != 1 {
			t.Fatalf("turn 2 last message = %s", mustJSON(t, last))
		}
		blk, _ := content[0].(map[string]any)
		if blk["type"] != "tool_result" || blk["tool_use_id"] != lookupCallID || blk["is_error"] != true ||
			!strings.Contains(mustJSON(t, blk["content"]), "lookup failed for ERR") {
			t.Errorf("tool_result = %s, want is_error true with error output", mustJSON(t, blk))
		}
	})

	t.Run("tool_result_precedes_follow_up_user_text", func(t *testing.T) {
		var turn atomic.Int32
		var wire wireLog
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			wire.record(r)
			if turn.Add(1) == 1 {
				writeSSE(w,
					msgStart("msg_limit_calls", `{"input_tokens":5}`),
					textBlock(0, "Calling."),
					blockStart(1, `{"type":"tool_use","id":"`+lookupCallID+`","name":"`+lookupToolName+`","input":{}}`),
					blockDelta(1, `{"type":"input_json_delta","partial_json":`+jsonString(lookupArgs)+`}`),
					blockStop(1),
					msgDelta(`"tool_use"`, `{"output_tokens":7}`),
					msgStopFrame,
				)
				return
			}
			writeSSE(w, finalTextTurn("msg_follow", "Continuing.", 20)...)
		})
		ctx := context.Background()
		env := newCompositionEnv(ctx, t)
		exec := &codewordExecutor{nonce: "UNUSED"}
		binding := session.ModelBinding{Route: "follow-route", APIFlavor: APIFlavor, Model: testModel, Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}
		rt, _ := env.newRuntime(ctx, t, mustNew(t, WithAPIKey("sk-test"), WithBaseURL(srv.URL), WithHTTPClient(srv.Client())), exec, binding, lookupTools())

		// MaxTurns 1 closes the requested call without invoking it.
		res, err := runToEnd(ctx, t, rt, userRun("First.", modelrequestformat.ParametersV1{}, 1))
		if err != nil || res.EndReason != session.RunEndedLimit || exec.execCount.Load() != 0 {
			t.Fatalf("first run = %+v, %v (exec=%d)", res, err, exec.execCount.Load())
		}
		res, err = runToEnd(ctx, t, rt, userRun("Continue please.", modelrequestformat.ParametersV1{}, 1))
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("follow-up run = %+v, %v", res, err)
		}

		bodies, _, _ := wire.snapshot()
		if len(bodies) != 2 {
			t.Fatalf("wire requests = %d, want 2", len(bodies))
		}
		msgs, _ := bodies[1]["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("follow-up messages = %s, want user, assistant, user", mustJSON(t, msgs))
		}
		last, _ := msgs[2].(map[string]any)
		content, _ := last["content"].([]any)
		if last["role"] != "user" || len(content) != 2 {
			t.Fatalf("follow-up last message = %s, want tool_result then text", mustJSON(t, last))
		}
		result, _ := content[0].(map[string]any)
		if result["type"] != "tool_result" || result["tool_use_id"] != lookupCallID {
			t.Errorf("content[0] = %s, want tool_result first", mustJSON(t, result))
		}
		if _, has := result["is_error"]; has {
			t.Errorf("not-invoked tool_result carries is_error: %s", mustJSON(t, result))
		}
		assertJSON(t, content[1], `{"type":"text","text":"Continue please."}`)
	})
}

func TestCompositionTerminalAndFailureOutcomes(t *testing.T) {
	newRT := func(t *testing.T, srvURL string, client *http.Client, opts ...Option) (*compositionEnv, *sessionruntime.SessionRuntime) {
		t.Helper()
		ctx := context.Background()
		env := newCompositionEnv(ctx, t)
		inv := mustNew(t, append([]Option{WithAPIKey(testAPIKey), WithBaseURL(srvURL), WithHTTPClient(client)}, opts...)...)
		rt, _ := env.newRuntime(ctx, t, inv, &codewordExecutor{nonce: "UNUSED"}, thinkingBinding(t, "outcome-route", testModel), lookupTools())
		return env, rt
	}
	snapshot := func(t *testing.T, rt *sessionruntime.SessionRuntime) session.Snapshot {
		t.Helper()
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		return snap
	}

	t.Run("limit_drops_unclosed_blocks_and_keeps_usage", func(t *testing.T) {
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) { writeSSE(w, loadFixture(t, "limit_truncation.sse")) })
		_, rt := newRT(t, srv.URL, srv.Client())
		res, err := runToEnd(context.Background(), t, rt, userRun("hi", modelrequestformat.ParametersV1{}, 4))
		if err != nil || res.EndReason != session.RunEndedLimit || res.ResponseTerminal != session.ResponseTerminalLimit || len(res.RequestedCalls) != 0 {
			t.Fatalf("run = %+v, %v", res, err)
		}
		snap := snapshot(t, rt)
		resp := committedResponses(snap)
		if len(resp) != 1 || len(resp[0].Items) != 3 {
			t.Fatalf("committed responses = %+v, want one with signed thinking + text + display-only thinking", resp)
		}
		assertPrivate(t, resp[0].Items[0], PrivateKindThinking, "SIG-COMPLETE")
		if partText(t, resp[0].Items[1]) != "kept" || deref(resp[0].ProviderStopReason) != "max_tokens" {
			t.Errorf("item 1 = %q stop=%q", partText(t, resp[0].Items[1]), deref(resp[0].ProviderStopReason))
		}
		assertDisplayOnlyReasoning(t, resp[0].Items[2], "unsigned")
		usage := committedUsage(snap)
		if len(usage) != 1 {
			t.Fatalf("usage records = %d, want 1", len(usage))
		}
		assertCounter(t, "Input", usage[0].Counters.Input, n(7))
		assertCounter(t, "Output", usage[0].Counters.Output, n(64))
	})

	t.Run("unsigned_thinking_kept_in_history_not_replayed", func(t *testing.T) {
		var turn atomic.Int32
		var wire wireLog
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			wire.record(r)
			if turn.Add(1) == 1 {
				writeSSE(w, loadFixture(t, "limit_truncation.sse"))
				return
			}
			writeSSE(w, finalTextTurn("msg_after_limit", "Done.", 30)...)
		})
		_, rt := newRT(t, srv.URL, srv.Client())
		ctx := context.Background()
		params := privateReplayParams(thinkingBinding(t, "outcome-route", testModel))
		if res, err := runToEnd(ctx, t, rt, userRun("first", params, 4)); err != nil || res.EndReason != session.RunEndedLimit {
			t.Fatalf("first run = %+v, %v", res, err)
		}
		if res, err := runToEnd(ctx, t, rt, userRun("second", params, 4)); err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("second run = %+v, %v", res, err)
		}

		resp := committedResponses(snapshot(t, rt))
		if len(resp) != 2 || len(resp[0].Items) != 3 {
			t.Fatalf("committed responses = %+v, want limit response with 3 items then final", resp)
		}
		assertDisplayOnlyReasoning(t, resp[0].Items[2], "unsigned")

		bodies, raws, _ := wire.snapshot()
		if len(bodies) != 2 {
			t.Fatalf("wire requests = %d, want 2", len(bodies))
		}
		msgs, _ := bodies[1]["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("second request messages = %s, want user, assistant, user", mustJSON(t, msgs))
		}
		assertJSON(t, msgs[1], `{"role":"assistant","content":[
			{"type":"thinking","thinking":"done ","signature":"SIG-COMPLETE"},
			{"type":"text","text":"kept"}
		]}`)
		if bytes.Contains(raws[1], []byte("unsigned")) {
			t.Errorf("second request replayed display-only thinking: %s", raws[1])
		}
	})

	t.Run("bare_refusal", func(t *testing.T) {
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			writeSSE(w, msgStart("msg_refuse", `{"input_tokens":4}`), msgDelta(`"refusal"`, `{"output_tokens":0}`), msgStopFrame)
		})
		_, rt := newRT(t, srv.URL, srv.Client())
		res, err := runToEnd(context.Background(), t, rt, userRun("hi", modelrequestformat.ParametersV1{}, 4))
		if err != nil || res.EndReason != session.RunEndedRefusal || res.ResponseTerminal != session.ResponseTerminalRefusal {
			t.Fatalf("run = %+v, %v", res, err)
		}
		resp := committedResponses(snapshot(t, rt))
		if len(resp) != 1 || len(resp[0].Items) != 0 || deref(resp[0].ProviderStopReason) != "refusal" {
			t.Fatalf("committed responses = %+v", resp)
		}
	})

	t.Run("mid_stream_error_keeps_partial_usage", func(t *testing.T) {
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) { writeSSE(w, loadFixture(t, "midstream_error.sse")) })
		env, rt := newRT(t, srv.URL, srv.Client())
		res, err := runToEnd(context.Background(), t, rt, userRun("hi", modelrequestformat.ParametersV1{}, 4))
		if err != nil || res.EndReason != session.RunEndedError || res.FailureClass != session.InvocationFailureUpstream {
			t.Fatalf("run = %+v, %v", res, err)
		}
		wantMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}
		if res.FailureMetadata == nil || *res.FailureMetadata != wantMeta {
			t.Errorf("FailureMetadata = %+v, want %+v (no HTTP status for an in-stream error)", res.FailureMetadata, wantMeta)
		}
		if res.UsageID == (session.UsageID{}) || res.UsageErr != nil {
			t.Errorf("UsageID = %v UsageErr = %v, want captured partial usage", res.UsageID, res.UsageErr)
		}
		snap := snapshot(t, rt)
		fail := lastFailure(t, snap)
		if deref(fail.Explanation) != "anthropic-messages stream error (type: overloaded_error)" {
			t.Errorf("Explanation = %q", deref(fail.Explanation))
		}
		if fail.Evidence == nil || deref(fail.Evidence.Correlation) != "msg_01MidError" {
			t.Errorf("Evidence = %+v, want message correlation", fail.Evidence)
		}
		usage := committedUsage(snap)
		if len(usage) != 1 {
			t.Fatalf("usage records = %d, want 1 partial", len(usage))
		}
		assertCounter(t, "Input", usage[0].Counters.Input, n(23))
		assertCounter(t, "CacheRead", usage[0].Counters.CacheRead, n(3))
		assertCounter(t, "Output", usage[0].Counters.Output, n(2))
		assertNoSecrets(t, "committed CBOR", env.rec.allCommittedBytes(), "SECRET-UPSTREAM-PROSE", "Overloaded", testAPIKey)
	})

	t.Run("prefix_mismatch_400", func(t *testing.T) {
		const prose = "SECRET-PREFIX-PROSE"
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("request-id", "req_prefix_1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: The block is bound to a different conversation `+prose+`"}}`)
		})
		env, rt := newRT(t, srv.URL, srv.Client())
		res, err := runToEnd(context.Background(), t, rt, userRun("hi", modelrequestformat.ParametersV1{}, 4))
		if err != nil || res.EndReason != session.RunEndedError || res.FailureClass != session.InvocationFailureInvalidRequest {
			t.Fatalf("run = %+v, %v", res, err)
		}
		wantMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 400}
		if res.FailureMetadata == nil || *res.FailureMetadata != wantMeta {
			t.Errorf("FailureMetadata = %+v, want %+v", res.FailureMetadata, wantMeta)
		}
		fail := lastFailure(t, snapshot(t, rt))
		if deref(fail.Explanation) != "anthropic-messages thinking block prefix mismatch" {
			t.Errorf("Explanation = %q", deref(fail.Explanation))
		}
		if fail.Evidence == nil || deref(fail.Evidence.Correlation) != "req_prefix_1" {
			t.Errorf("Evidence = %+v, want request-id correlation", fail.Evidence)
		}
		assertNoSecrets(t, "committed CBOR", env.rec.allCommittedBytes(), prose, "bound to a different conversation", testAPIKey)
	})

	t.Run("input_transformations_evidence_with_drop_block", func(t *testing.T) {
		var wire wireLog
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			wire.record(r)
			writeSSE(w,
				msgStartExtra("msg_transformed", `{"input_tokens":6}`,
					`"input_transformations":[{"type":"thinking_dropped","path":"messages.1.content.0","reason":"SECRET-TRANSFORM-PROSE"},{"type":"thinking_dropped"},{"type":"future_kind"}]`),
				textBlock(0, "ok"),
				endTurn(),
			)
		})
		env, rt := newRT(t, srv.URL, srv.Client(), WithThinkingPrefixMismatch(ThinkingPrefixMismatchDropBlock))
		res, err := runToEnd(context.Background(), t, rt, userRun("hi", modelrequestformat.ParametersV1{}, 4))
		if err != nil || res.EndReason != session.RunEndedCompleted {
			t.Fatalf("run = %+v, %v", res, err)
		}
		bodies, _, headers := wire.snapshot()
		if len(bodies) != 1 {
			t.Fatalf("wire requests = %d", len(bodies))
		}
		if beta := headers[0].Values("anthropic-beta"); len(beta) != 1 || beta[0] != sdk.AnthropicBetaThinkingBindingControls2026_08_01 {
			t.Errorf("anthropic-beta = %q", beta)
		}
		assertJSON(t, bodies[0]["thinking"], `{"type":"adaptive","display":"summarized","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`)
		resp := committedResponses(snapshot(t, rt))
		if len(resp) != 1 || resp[0].Evidence == nil ||
			deref(resp[0].Evidence.Detail) != "anthropic-messages input_transformations: thinking_dropped=2, other=1" {
			t.Fatalf("committed Evidence = %+v", resp)
		}
		assertNoSecrets(t, "committed CBOR", env.rec.allCommittedBytes(), "SECRET-TRANSFORM-PROSE", "messages.1.content.0", testAPIKey)
	})
}

func TestCompositionSharedResilientInvokerFollowsBinding(t *testing.T) {
	var wire wireLog
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		wire.record(r)
		writeSSE(w, finalTextTurn("msg_shared", "ok", 5)...)
	})
	ctx := context.Background()
	env := newCompositionEnv(ctx, t)
	inner := &observingInvoker{inner: mustNew(t, WithAPIKey("sk-test"), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))}
	shared, err := modelresilience.Wrap(inner, modelresilience.Config{
		Clock:          wallClock{},
		MaxAttempts:    3,
		RecoveryBudget: 30 * time.Second,
		BaseBackoff:    10 * time.Millisecond,
		MaxBackoff:     time.Second,
		Rand:           func() float64 { return 0 },
	})
	if err != nil {
		t.Fatalf("modelresilience.Wrap: %v", err)
	}

	type target struct{ route, model string }
	targets := []target{{"route-a", "claude-model-a"}, {"route-b", "claude-model-b"}}
	var sids []string
	var runtimes []*sessionruntime.SessionRuntime
	for _, tg := range targets {
		rt, sid := env.newRuntime(ctx, t, shared, nil, session.ModelBinding{
			Route: tg.route, APIFlavor: APIFlavor, Model: tg.model,
			Settings: session.ModelSettings{MaxOutputTokens: new(int64(128))},
		}, nil)
		runtimes = append(runtimes, rt)
		sids = append(sids, sid.String())
	}
	// Interleave sessions over the one shared Invoker.
	for range 2 {
		for i, rt := range runtimes {
			if res, err := runToEnd(ctx, t, rt, userRun("hi", modelrequestformat.ParametersV1{}, 1)); err != nil || res.EndReason != session.RunEndedCompleted {
				t.Fatalf("session %d run = %+v, %v", i, res, err)
			}
		}
	}

	bodies, _, headers := wire.snapshot()
	if len(bodies) != 4 {
		t.Fatalf("wire requests = %d, want 4", len(bodies))
	}
	for i, body := range bodies {
		tg, sid := targets[i%2], sids[i%2]
		if body["model"] != tg.model {
			t.Errorf("request %d model = %v, want %s", i, body["model"], tg.model)
		}
		if got := headers[i].Get(providerhttp.SessionHeaderName); got != sid {
			t.Errorf("request %d %s = %q, want %s", i, providerhttp.SessionHeaderName, got, sid)
		}
	}
	// The adapter leaves SelectedRoute nil; Interaction attributes committed
	// usage to each Session's active binding.
	inner.mu.Lock()
	for i, out := range inner.outcome {
		if out.Usage == nil || len(out.Usage.Buckets) != 1 || out.Usage.Buckets[0].SelectedRoute != nil {
			t.Errorf("adapter outcome %d Usage = %+v, want one bucket without route", i, out.Usage)
		}
	}
	inner.mu.Unlock()
	for i, rt := range runtimes {
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		usage := committedUsage(snap)
		if len(usage) != 2 {
			t.Fatalf("session %d usage records = %d, want 2", i, len(usage))
		}
		for _, u := range usage {
			if deref(u.SelectedRoute) != targets[i].route || deref(u.SelectedModel) != targets[i].model {
				t.Errorf("session %d usage attribution = %s/%s, want %s/%s", i, deref(u.SelectedRoute), deref(u.SelectedModel), targets[i].route, targets[i].model)
			}
		}
	}
}

func TestCompositionResilientRetryStampsSessionIDAndHidesTransientFailure(t *testing.T) {
	const (
		bodySecret = "body-secret-canary-4471"
		hdrSecret  = "header-secret-canary-9920"
		finalText  = "recovered after retry"
	)
	var attempts atomic.Int32
	var wire wireLog
	retryingSeen := make(chan struct{})
	deltaSeen := make(chan struct{})
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		wire.record(r)
		switch attempts.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-Upstream-Debug", hdrSecret)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded `+bodySecret+`"}}`)
		case 2:
			// Hold attempt 2 until the subscriber drains Retrying and the
			// content delta so coalescing and commit pruning cannot hide them.
			if !awaitGate(r, retryingSeen) {
				return
			}
			frames := finalTextTurn("msg_retry", finalText, 10)
			writeSSE(w, frames[:2]...)
			if awaitGate(r, deltaSeen) {
				writeSSE(w, frames[2:]...)
			}
		default:
			http.Error(w, "unexpected extra attempt", http.StatusInternalServerError)
		}
	})

	forgedID := testRequestID(t, "SES9999999999999999999999")
	opCtx := modelexec.WithRequestID(context.Background(), forgedID)
	env := newCompositionEnv(opCtx, t)
	innerObs := &observingInvoker{inner: mustNew(t, WithAPIKey(testAPIKey), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))}
	releaseRetry := make(chan struct{})
	resilient, err := modelresilience.Wrap(innerObs, modelresilience.Config{
		Clock:          gateClock{release: releaseRetry},
		MaxAttempts:    3,
		RecoveryBudget: 30 * time.Second,
		BaseBackoff:    10 * time.Millisecond,
		MaxBackoff:     2 * time.Second,
		Rand:           func() float64 { return 0 },
	})
	if err != nil {
		t.Fatalf("modelresilience.Wrap: %v", err)
	}
	obs := &observingInvoker{inner: resilient}
	rt, sid := env.newRuntime(opCtx, t, obs, nil, session.ModelBinding{
		Route: "loopback-retry", APIFlavor: APIFlavor, Model: testModel,
		Settings: session.ModelSettings{MaxOutputTokens: new(int64(128))},
	}, nil)

	_, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{Buffer: 128})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	var subEvents []sessionruntime.Event
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		released, sawRetrying, sawDelta := false, false, false
		for {
			ev, err := sub.Next(opCtx)
			if err != nil {
				return
			}
			subEvents = append(subEvents, ev)
			if ev.Kind == sessionruntime.EventModelProgress && ev.ModelProgress != nil {
				if st := ev.ModelProgress.Progress.Status; st != nil {
					if st.Phase == modelexec.InvocationStatusWaitingRetry && !released {
						released = true
						close(releaseRetry)
					}
					if st.Phase == modelexec.InvocationStatusRetrying && !sawRetrying {
						sawRetrying = true
						close(retryingSeen)
					}
				}
				if ev.ModelProgress.Progress.ContentDelta != nil && !sawDelta {
					sawDelta = true
					close(deltaSeen)
				}
			}
			if ev.Kind == sessionruntime.EventRunEnded {
				return
			}
		}
	}()

	res, err := runToEnd(opCtx, t, rt, userRun("hello", modelrequestformat.ParametersV1{}, 1))
	<-subDone
	sub.Close()
	if err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if res.Turns != 1 || attempts.Load() != 2 {
		t.Fatalf("Turns = %d attempts = %d, want 1 and 2 (retry stays inside one ModelRequest)", res.Turns, attempts.Load())
	}

	// Every attempt carries the real Session identity, never the forged one.
	wantSID := sid.String()
	if wantSID == forgedID.RunID().SessionID().String() {
		t.Fatal("forged and real session IDs must differ")
	}
	_, _, headers := wire.snapshot()
	for i, h := range headers {
		if vals := h.Values(providerhttp.SessionHeaderName); len(vals) != 1 || vals[0] != wantSID {
			t.Errorf("attempt %d %s = %v, want [%s]", i+1, providerhttp.SessionHeaderName, vals, wantSID)
		}
	}

	obs.mu.Lock()
	outBlob, _ := json.Marshal(obs.outcome)
	if len(obs.reqIDs) != 1 || obs.reqIDs[0].RunID().SessionID() != sid {
		t.Errorf("Invoke ctx request IDs = %v, want one in session %s", obs.reqIDs, wantSID)
	}
	if len(obs.outcome) != 1 || obs.outcome[0].Failure != nil || obs.outcome[0].Response == nil {
		t.Errorf("final Outcome = %+v, want Response and no Failure", obs.outcome)
	}
	obs.mu.Unlock()

	innerObs.mu.Lock()
	innerBlob, _ := json.Marshal(innerObs.outcome)
	if len(innerObs.outcome) != 2 || innerObs.outcome[0].Failure == nil || innerObs.outcome[1].Response == nil {
		t.Fatalf("inner attempt outcomes = %+v, want [Failure, Response]", innerObs.outcome)
	}
	first := innerObs.outcome[0]
	if first.Failure.Class != session.InvocationFailureUpstream || first.FailureMetadata == nil ||
		first.FailureMetadata.HTTPStatus != 529 || first.FailureMetadata.RetryDisposition != modelexec.RetryDispositionRetryable ||
		first.FailureMetadata.RetryAfter != time.Second {
		t.Errorf("attempt 1 = %+v / %+v, want retryable upstream 529 with Retry-After 1s", first.Failure, first.FailureMetadata)
	}
	if innerObs.reqIDs[0] != innerObs.reqIDs[1] || innerObs.reqIDs[0].RunID().SessionID() != sid {
		t.Errorf("inner attempt request IDs = %v, want two identical IDs in session %s", innerObs.reqIDs, wantSID)
	}
	innerObs.mu.Unlock()

	// Subscribers see WaitingRetry -> Retrying -> content delta.
	waitIdx, retryIdx, deltaIdx := -1, -1, -1
	var statusBlobs [][]byte
	for i, ev := range subEvents {
		if ev.Kind != sessionruntime.EventModelProgress || ev.ModelProgress == nil {
			continue
		}
		p := ev.ModelProgress.Progress
		raw, _ := json.Marshal(p)
		statusBlobs = append(statusBlobs, raw, []byte(ev.Summary()))
		if p.Status != nil {
			switch {
			case p.Status.Phase == modelexec.InvocationStatusWaitingRetry && waitIdx < 0:
				waitIdx = i
			case p.Status.Phase == modelexec.InvocationStatusRetrying && retryIdx < 0:
				retryIdx = i
			}
		}
		if p.ContentDelta != nil && deltaIdx < 0 {
			deltaIdx = i
		}
	}
	if waitIdx < 0 || retryIdx <= waitIdx || deltaIdx <= retryIdx {
		t.Fatalf("event order waiting=%d retrying=%d delta=%d, want strictly increasing", waitIdx, retryIdx, deltaIdx)
	}

	// Durable history holds one request and response and no transient failure.
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var requests, responses, failures int
	for i := range snap.RecordCount() {
		rv := snap.RecordAt(i)
		if _, ok := rv.ModelRequest(); ok {
			requests++
		}
		if _, ok := rv.ModelResponse(); ok {
			responses++
		}
		if _, ok := rv.InvocationFailure(); ok {
			failures++
		}
	}
	if requests != 1 || responses != 1 || failures != 0 {
		t.Errorf("durable records requests=%d responses=%d failures=%d, want 1/1/0", requests, responses, failures)
	}

	secrets := []string{bodySecret, hdrSecret, testAPIKey}
	assertNoSecrets(t, "progress and statuses", statusBlobs, secrets...)
	assertNoSecrets(t, "attempt outcomes", [][]byte{innerBlob, outBlob}, secrets...)
	commits := env.rec.allCommittedBytes()
	if _, _, ok := findSecrets(commits, finalText); !ok {
		t.Fatal("committed CBOR lacks the final text; scan coverage is broken")
	}
	assertNoSecrets(t, "committed CBOR", commits, secrets...)
}
