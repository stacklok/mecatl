package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/modelresilience"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

const (
	lookupToolName      = "lookup_codeword"
	lookupToolSchema    = `{"type":"object","properties":{"topic":{"type":"string"}},"required":["topic"]}`
	privateToolDiagNote = "private-diag:lookup-internal-only"
)

// wallClock implements resourcegroup.Clock against real time for composition
// and live-smoke tests with deterministic timer cleanup.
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
// for credential-leak inspection and optionally enforce read-only cold loading.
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

// codewordExecutor is a harmless, deterministic in-memory tool executor shared
// by offline composition tests and the opt-in live smoke test.
type codewordExecutor struct {
	nonce    string
	maxCalls int32

	prepareCount atomic.Int32
	execCount    atomic.Int32
}

func (*codewordExecutor) Classify(in toolexec.ClassifyInput) toolexec.Concurrency {
	if in.Call.Name() == lookupToolName {
		return toolexec.ConcurrencyParallelRead
	}
	return toolexec.ConcurrencySerial
}

func (e *codewordExecutor) Prepare(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	e.prepareCount.Add(1)
	if in.Call.Name() != lookupToolName {
		return toolexec.Preparation{
			NotInvoked: &session.ToolDisposition{
				NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable},
			},
		}, nil
	}
	var args struct {
		Topic string `json:"topic"`
	}
	if err := json.Unmarshal(in.Call.Arguments().Copy(), &args); err != nil || strings.TrimSpace(args.Topic) == "" {
		return toolexec.Preparation{
			NotInvoked: &session.ToolDisposition{
				NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPreparationFailed},
			},
		}, nil
	}
	canonical := strings.ToLower(strings.TrimSpace(args.Topic))
	return toolexec.Preparation{
		Invocation: &session.ToolInvocation{
			Name: lookupToolName,
			Arguments: value.Map{
				"canonical_topic": value.String(canonical),
				"normalized":      value.Bool(true),
			},
		},
	}, nil
}

func (e *codewordExecutor) Execute(_ context.Context, _ toolexec.ExecuteInput) (toolexec.Outcome, error) {
	for {
		cur := e.execCount.Load()
		if e.maxCalls > 0 && cur >= e.maxCalls {
			return toolexec.Outcome{
				NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPolicyRejected},
			}, nil
		}
		if e.execCount.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	released := "codeword:" + e.nonce
	diag := privateToolDiagNote
	return toolexec.Outcome{
		Diagnostic: &diag,
		Returned: &session.ToolReturned{
			Status: session.ToolReturnSuccess,
			Output: session.ToolOutput{
				Capture: session.ToolCaptureComplete,
				Parts: []session.ToolOutputPart{{
					Content: &session.ContentPart{Text: &released},
				}},
			},
		},
	}, nil
}

type failInvoker struct {
	calls atomic.Int32
}

func (f *failInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	f.calls.Add(1)
	return modelexec.Outcome{}, errors.New("unexpected model invocation during cold reconstruction")
}

type failExecutor struct {
	calls atomic.Int32
}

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

func setupSession(ctx context.Context, t *testing.T, rt *sessionruntime.SessionRuntime, binding session.ModelBinding, rootInstr string, tools []session.ToolDefinition) {
	t.Helper()
	if _, err := rt.Commit(ctx, func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceModelBinding(binding); err != nil {
			return err
		}
		if rootInstr != "" {
			if err := a.ReplaceRootInstructions(session.RootInstructions{
				Blocks: []session.InstructionBlock{{
					Key:    "harness/smoke",
					Parts:  []session.ContentPart{{Text: new(rootInstr)}},
					Source: session.ContentSource{Description: "smoke instructions"},
				}},
			}); err != nil {
				return err
			}
		}
		if len(tools) > 0 {
			if err := a.ReplaceToolCatalog(session.ToolCatalog{Tools: tools}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("initial session setup Commit: %v", err)
	}
}

func assertNoSecretInBytes(t *testing.T, commits [][]byte, secret, substr, mustContain string) {
	t.Helper()
	if len(commits) == 0 {
		t.Fatal("assertNoSecretInBytes: no committed CBOR bytes captured (positive control failed)")
	}
	sawExpected := mustContain == ""
	for i, c := range commits {
		if mustContain != "" && bytes.Contains(c, []byte(mustContain)) {
			sawExpected = true
		}
		if secret != "" && bytes.Contains(c, []byte(secret)) {
			t.Fatalf("commit %d leaked full secret", i)
		}
		if substr != "" && bytes.Contains(c, []byte(substr)) {
			t.Fatalf("commit %d leaked secret substring", i)
		}
	}
	if !sawExpected {
		t.Fatalf("assertNoSecretInBytes: expected positive-control marker %q not found in %d commits", mustContain, len(commits))
	}
}

func TestCompositionModelToolModelAndColdReconstruction(t *testing.T) {
	const (
		apiKey    = "sk-sentinel-never-leak-9f8e7d"
		keySubstr = "never-leak-9f8e7d"
		nonce     = "KRNL-OFFLINE-77"
	)

	var turn atomic.Int32
	var mu sync.Mutex
	var wireRequests []map[string]any
	turn1ProgressSeen := make(chan struct{})
	turn2ProgressSeen := make(chan struct{})

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		wireRequests = append(wireRequests, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher, _ := w.(http.Flusher)
		writeFrames := func(frames []string) {
			for _, f := range frames {
				_, _ = w.Write([]byte(f))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
		switch turn.Add(1) {
		case 1:
			writeFrames([]string{
				"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_turn_1\",\"status\":\"in_progress\"}}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"output_index\":0,\"content_index\":0,\"delta\":\"Checking codeword.\"}\n\n",
				"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"sequence_number\":2,\"output_index\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"in_progress\",\"call_id\":\"call_lookup_1\",\"name\":\"lookup_codeword\",\"arguments\":\"\"}}\n\n",
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"sequence_number\":3,\"output_index\":1,\"delta\":\"{\\\"topic\\\":\\\"  Kernel-Smoke  \\\"}\"}\n\n",
			})
			// Wait for the subscriber to observe Turn 1 provisional deltas before
			// sending response.completed, so outcome commit pruning cannot race it.
			select {
			case <-turn1ProgressSeen:
			case <-r.Context().Done():
				return
			}
			writeFrames([]string{
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":4,\"response\":{\"id\":\"resp_turn_1\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"Checking codeword.\"}]},{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_lookup_1\",\"name\":\"lookup_codeword\",\"arguments\":\"{\\\"topic\\\":\\\"  Kernel-Smoke  \\\"}\"}],\"usage\":{\"input_tokens\":55,\"output_tokens\":21,\"total_tokens\":76}}}\n\n",
			})
		case 2:
			writeFrames([]string{
				"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_turn_2\",\"status\":\"in_progress\"}}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"output_index\":0,\"content_index\":0,\"delta\":\"The codeword is codeword:" + nonce + "\"}\n\n",
			})
			select {
			case <-turn2ProgressSeen:
			case <-r.Context().Done():
				return
			}
			writeFrames([]string{
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_turn_2\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_2\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"The codeword is codeword:" + nonce + "\"}]}],\"usage\":{\"input_tokens\":88,\"output_tokens\":14,\"total_tokens\":102}}}\n\n",
			})
		default:
			http.Error(w, "unexpected extra turn", http.StatusInternalServerError)
		}
	})

	ctx := context.Background()
	rec := newRecordingStore()
	mgr := newCompositionManager(t, rec)
	liveMgrShutDown := false
	defer func() {
		if !liveMgrShutDown {
			_ = mgr.Shutdown(context.Background())
		}
	}()
	gid := groupid.NewGroupID()
	group, err := mgr.Load(ctx, gid)
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}

	limits, sessPolicy, histPolicy := compositionPolicies()
	inv := mustNew(t,
		WithAPIKey(apiKey),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	exec := &codewordExecutor{nonce: nonce, maxCalls: 4}

	rtCfg := sessionruntime.Config{
		Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
		History:           histPolicy,
		Clock:             wallClock{},
		CommitTimeout:     2 * time.Second,
		SettlementTimeout: 5 * time.Second,
		Invoker:           inv,
		ToolExecutor:      exec,
	}
	rt, sid, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(rtCfg))
	if err != nil {
		t.Fatalf("sessionruntime.Create: %v", err)
	}

	setupSession(ctx, t, rt, session.ModelBinding{
		Route:     "loopback-smoke",
		APIFlavor: APIFlavor,
		Model:     "gpt-4.1-mini",
		Settings: session.ModelSettings{
			MaxOutputTokens: new(int64(256)),
		},
	}, "Always use lookup_codeword before answering.", []session.ToolDefinition{{
		Name:           lookupToolName,
		Description:    "Look up the deterministic codeword for a topic.",
		ArgumentSchema: []byte(lookupToolSchema),
	}})

	_, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{Buffer: 128})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	var subEvents []sessionruntime.Event
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		var sawTurn1Content, sawTurn1Call, closedTurn1, closedTurn2 bool
		for {
			ev, err := sub.Next(ctx)
			if err != nil {
				return
			}
			subEvents = append(subEvents, ev)
			if ev.Kind == sessionruntime.EventModelProgress && ev.ModelProgress != nil {
				if cd := ev.ModelProgress.Progress.ContentDelta; cd != nil {
					if strings.Contains(cd.Text, "Checking codeword") {
						sawTurn1Content = true
					}
					if strings.Contains(cd.Text, nonce) && !closedTurn2 {
						closedTurn2 = true
						close(turn2ProgressSeen)
					}
				}
				if ev.ModelProgress.Progress.CallDelta != nil {
					sawTurn1Call = true
				}
				if sawTurn1Content && sawTurn1Call && !closedTurn1 {
					closedTurn1 = true
					close(turn1ProgressSeen)
				}
			}
			if ev.Kind == sessionruntime.EventRunEnded {
				return
			}
		}
	}()

	run, err := rt.StartRun(sessionruntime.RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("Look up topic kernel-smoke.")}}},
		MaxTurns:  4,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatalf("run.Wait: %v", err)
	}
	<-subDone
	sub.Close()

	if res.Turns != 2 || res.ToolCalls != 1 {
		t.Fatalf("Turns=%d ToolCalls=%d, want 2 and 1", res.Turns, res.ToolCalls)
	}
	if exec.prepareCount.Load() != 1 || exec.execCount.Load() != 1 {
		t.Fatalf("prepare=%d exec=%d, want 1 and 1", exec.prepareCount.Load(), exec.execCount.Load())
	}

	// Verify Subscription observed provisional progress and committed snapshots.
	var sawContentDelta, sawCallDelta, sawCommitted, sawRunEnded bool
	for _, ev := range subEvents {
		switch ev.Kind {
		case sessionruntime.EventModelProgress:
			if ev.ModelProgress.Progress.ContentDelta != nil {
				sawContentDelta = true
			}
			if ev.ModelProgress.Progress.CallDelta != nil {
				sawCallDelta = true
			}
		case sessionruntime.EventCommitted:
			sawCommitted = true
		case sessionruntime.EventRunEnded:
			sawRunEnded = true
		}
	}
	if !sawContentDelta || !sawCallDelta || !sawCommitted || !sawRunEnded {
		t.Errorf("missing expected subscription events: content=%t call=%t committed=%t ended=%t",
			sawContentDelta, sawCallDelta, sawCommitted, sawRunEnded)
	}

	// Verify Turn 2 wire request contains stateless tool replay without private diagnostic or key.
	mu.Lock()
	if len(wireRequests) != 2 {
		mu.Unlock()
		t.Fatalf("wireRequests = %d, want 2", len(wireRequests))
	}
	turn2Bytes, _ := json.Marshal(wireRequests[1])
	turn2Body := wireRequests[1]
	mu.Unlock()

	if strings.Contains(string(turn2Bytes), privateToolDiagNote) {
		t.Fatal("private tool diagnostic leaked into Turn 2 wire request")
	}
	if strings.Contains(string(turn2Bytes), apiKey) || strings.Contains(string(turn2Bytes), keySubstr) {
		t.Fatal("API key leaked into Turn 2 wire request")
	}
	turn2Input, _ := turn2Body["input"].([]any)
	if len(turn2Input) != 4 {
		t.Fatalf("Turn 2 input len = %d, want 4 (user, assistant, function_call, function_call_output); raw=%s", len(turn2Input), string(turn2Bytes))
	}
	item0, _ := turn2Input[0].(map[string]any)
	item1, _ := turn2Input[1].(map[string]any)
	item2, _ := turn2Input[2].(map[string]any)
	fcOut, _ := turn2Input[3].(map[string]any)
	if item0["role"] != "user" || item0["content"] != "Look up topic kernel-smoke." {
		t.Errorf("Turn 2 input[0] = %v", item0)
	}
	if item1["role"] != "assistant" || item1["content"] != "Checking codeword." {
		t.Errorf("Turn 2 input[1] = %v", item1)
	}
	if item2["type"] != "function_call" || item2["call_id"] != "call_lookup_1" || item2["name"] != lookupToolName || item2["arguments"] != `{"topic":"  Kernel-Smoke  "}` {
		t.Errorf("Turn 2 input[2] (original requested call args) = %v", item2)
	}
	if fcOut["type"] != "function_call_output" || fcOut["call_id"] != "call_lookup_1" || fcOut["output"] != "codeword:"+nonce {
		t.Errorf("Turn 2 function_call_output = %v", fcOut)
	}

	// Capture expected request IDs & CIDs from live snapshot before discarding runtime.
	liveSnap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("rt.Snapshot: %v", err)
	}
	var reqIDs []session.ModelRequestID
	var expectedCIDs []string
	for i := range liveSnap.RecordCount() {
		recView := liveSnap.RecordAt(i)
		if mr, ok := recView.ModelRequest(); ok {
			reqIDs = append(reqIDs, mr.ID())
			rebuilt, err := modelrequest.Reconstruct(liveSnap, mr.ID(), limits)
			if err != nil {
				t.Fatalf("live Reconstruct(%v): %v", mr.ID(), err)
			}
			expectedCIDs = append(expectedCIDs, rebuilt.CID().String())
		}
	}
	if len(reqIDs) != 2 {
		t.Fatalf("len(reqIDs) = %d, want 2", len(reqIDs))
	}

	// Scan every raw committed CBOR record for credential non-leakage (with positive control).
	assertNoSecretInBytes(t, rec.allCommittedBytes(), apiKey, keySubstr, nonce)

	// Shut down and discard the live manager and runtime completely.
	liveMgrShutDown = true
	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("live mgr.Shutdown: %v", err)
	}

	// Cold reconstruction with read-only storage and fail-on-invoke model/tool seams.
	rec.readOnly.Store(true)
	writesBeforeCold := rec.writes.Load()
	coldInv := &failInvoker{}
	coldExec := &failExecutor{}

	// 1. Cold load via sessionruntime.Load on a fresh resourcegroup.Manager.
	coldMgr := newCompositionManager(t, rec)
	defer func() {
		if err := coldMgr.Shutdown(ctx); err != nil {
			t.Errorf("coldMgr.Shutdown: %v", err)
		}
	}()
	coldGroup, err := coldMgr.Load(ctx, gid)
	if err != nil {
		t.Fatalf("coldMgr.Load: %v", err)
	}
	coldRT, err := sessionruntime.Load(ctx, coldGroup, sid, sessionruntime.StaticConfig(sessionruntime.Config{
		Session:           session.Config{Policy: sessPolicy, InstanceID: 2},
		History:           histPolicy,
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
		t.Fatal("coldRT.ActiveRun() active after completed run")
	}

	// 2. Cold load directly via session.Load over a read-only history.Backend.
	rawGroupBackend, err := rec.resolve(ctx, gid)
	if err != nil {
		t.Fatalf("rec.resolve: %v", err)
	}
	coldHist, err := history.New(rawGroupBackend.Bind(groupstorage.Generation(0), sid.ResourceID()), histPolicy)
	if err != nil {
		t.Fatalf("history.New: %v", err)
	}
	coldSession, err := session.Load(ctx, coldHist, sid, session.Config{Policy: sessPolicy, InstanceID: 3})
	if err != nil {
		t.Fatalf("session.Load: %v", err)
	}
	directSnap := coldSession.Snapshot()
	if directSnap.RecordCount() != liveSnap.RecordCount() {
		t.Fatalf("direct session.Load RecordCount = %d, want %d", directSnap.RecordCount(), liveSnap.RecordCount())
	}

	// Inspect reconstructed records: RunEndedCompleted, distinct effective ToolInvocation
	// arguments, tool-call correlation, retained private Diagnostic, and UsageReports.
	var sawCompletedEnd, sawEffectiveArgs, sawDiag, sawUsageCount int
	var invokedCallID, disposedCallID session.RequestedCallID
	var usageInputs, usageOutputs []int64
	for i := range directSnap.RecordCount() {
		rv := directSnap.RecordAt(i)
		if end, ok := rv.RunEnded(); ok && end.Reason() == session.RunEndedCompleted {
			sawCompletedEnd++
		}
		if invView, ok := rv.ToolInvocation(); ok {
			invokedCallID = invView.CallID()
			topicView, hasTopic := invView.Arguments().Get("canonical_topic")
			normView, hasNorm := invView.Arguments().Get("normalized")
			topicStr, _ := topicView.String()
			normBool, _ := normView.Bool()
			if hasTopic && hasNorm && topicStr == "kernel-smoke" && normBool {
				sawEffectiveArgs++
			}
		}
		if dispView, ok := rv.ToolDisposition(); ok {
			disposedCallID = dispView.CallID()
			if d, has := dispView.Diagnostic(); has && d == privateToolDiagNote {
				sawDiag++
			}
		}
		if uView, ok := rv.Usage(); ok {
			sawUsageCount++
			if buckets := uView.Report().Buckets(); buckets.Len() == 1 {
				if route, ok := buckets.At(0).SelectedRoute(); !ok || route != "loopback-smoke" {
					t.Errorf("usage SelectedRoute = %q, %v; want binding route loopback-smoke", route, ok)
				}
				if in, ok := buckets.At(0).Counters().Input(); ok {
					usageInputs = append(usageInputs, in)
				}
				if out, ok := buckets.At(0).Counters().Output(); ok {
					usageOutputs = append(usageOutputs, out)
				}
			}
		}
	}
	if sawCompletedEnd != 1 || sawEffectiveArgs != 1 || sawDiag != 1 || sawUsageCount != 2 {
		t.Errorf("cold record checks: completed=%d effectiveArgs=%d diag=%d usage=%d",
			sawCompletedEnd, sawEffectiveArgs, sawDiag, sawUsageCount)
	}
	if invokedCallID == (session.RequestedCallID{}) || invokedCallID != disposedCallID {
		t.Errorf("cold tool correlation mismatch: invoked=%v disposed=%v", invokedCallID, disposedCallID)
	}
	if len(usageInputs) != 2 || usageInputs[0] != 55 || usageInputs[1] != 88 || len(usageOutputs) != 2 || usageOutputs[0] != 21 || usageOutputs[1] != 14 {
		t.Errorf("cold usage counters = inputs:%v outputs:%v, want [55 88] / [21 14]", usageInputs, usageOutputs)
	}

	// 3. Reconstruct both ModelRequests via modelrequest.Reconstruct and compare CIDs.
	for i, id := range reqIDs {
		rebuilt, err := modelrequest.Reconstruct(coldSnap, id, limits)
		if err != nil {
			t.Fatalf("cold Reconstruct(%d): %v", i, err)
		}
		if rebuilt.CID().String() != expectedCIDs[i] {
			t.Errorf("reconstructed request %d CID = %s, want %s", i, rebuilt.CID(), expectedCIDs[i])
		}
	}

	if coldInv.calls.Load() != 0 {
		t.Fatalf("cold model invocations = %d, want 0", coldInv.calls.Load())
	}
	if coldExec.calls.Load() != 0 {
		t.Fatalf("cold tool calls = %d, want 0", coldExec.calls.Load())
	}
	if rec.writes.Load() != writesBeforeCold {
		t.Fatalf("cold storage writes = %d, want 0", rec.writes.Load()-writesBeforeCold)
	}
}

func TestCompositionFailureAndIncompleteOutcomes(t *testing.T) {
	t.Run("local_validation_failure_ends_run_error", func(t *testing.T) {
		var hits atomic.Int32
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		})

		ctx := context.Background()
		rec := newRecordingStore()
		mgr := newCompositionManager(t, rec)
		defer func() { _ = mgr.Shutdown(ctx) }()
		group, err := mgr.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatalf("mgr.Load: %v", err)
		}
		_, sessPolicy, histPolicy := compositionPolicies()
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
			History:           histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           inv,
		}))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		setupSession(ctx, t, rt, session.ModelBinding{
			Route:     "wrong-api",
			APIFlavor: "anthropic-messages",
			Model:     "claude-sonnet-4-6",
		}, "", nil)

		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
		})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if _, err := run.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("HTTP hits = %d, want 0", hits.Load())
		}
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		assertLastRunOutcome(t, snap, session.RunEndedError)
	})

	t.Run("http_500_ends_run_error_without_leaking_key", func(t *testing.T) {
		const apiKey = "sk-sentinel-never-leak-9f8e7d"
		const keySubstr = "never-leak-9f8e7d"
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"boom %s"}}`, apiKey)
		})

		ctx := context.Background()
		rec := newRecordingStore()
		mgr := newCompositionManager(t, rec)
		defer func() { _ = mgr.Shutdown(ctx) }()
		group, err := mgr.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatalf("mgr.Load: %v", err)
		}
		_, sessPolicy, histPolicy := compositionPolicies()
		inv := mustNew(t,
			WithAPIKey(apiKey),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
			History:           histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           inv,
		}))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		setupSession(ctx, t, rt, session.ModelBinding{
			Route:     "err-route",
			APIFlavor: APIFlavor,
			Model:     "gpt-4.1-mini",
		}, "", nil)

		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
		})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if _, err := run.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		assertLastRunOutcome(t, snap, session.RunEndedError)
		assertNoSecretInBytes(t, rec.allCommittedBytes(), apiKey, keySubstr, "openai-responses HTTP 500")
	})

	t.Run("structured_http_failures_propagate_and_cold_reload", func(t *testing.T) {
		const (
			apiKey     = "sk-sentinel-never-leak-9f8e7d"
			keySubstr  = "never-leak-9f8e7d"
			bodyCanary = "secret-upstream-canary-7731"
		)
		fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

		cases := []struct {
			name      string
			status    int
			headers   http.Header
			body      string
			wantClass session.InvocationFailureClass
			wantMeta  modelexec.FailureMetadata
		}{
			{
				name:      "http_429_with_retry_after",
				status:    http.StatusTooManyRequests,
				headers:   http.Header{"Retry-After": []string{"12"}},
				body:      fmt.Sprintf(`{"error":{"code":"rate_limit_exceeded","message":"rate limited %s %s"}}`, apiKey, bodyCanary),
				wantClass: session.InvocationFailureRateLimit,
				wantMeta: modelexec.FailureMetadata{
					RetryDisposition:  modelexec.RetryDispositionRetryable,
					ProviderUnhealthy: true,
					RetryAfter:        12 * time.Second,
					HTTPStatus:        429,
				},
			},
			{
				name:      "http_503_with_http_date_retry_after",
				status:    http.StatusServiceUnavailable,
				headers:   http.Header{"Retry-After": []string{fixedNow.Add(30 * time.Second).Format(http.TimeFormat)}},
				body:      fmt.Sprintf(`{"error":{"code":"service_unavailable","message":"busy %s"}}`, bodyCanary),
				wantClass: session.InvocationFailureUpstream,
				wantMeta: modelexec.FailureMetadata{
					RetryDisposition:  modelexec.RetryDispositionRetryable,
					ProviderUnhealthy: true,
					RetryAfter:        30 * time.Second,
					HTTPStatus:        503,
				},
			},
			{
				name:      "http_500_context_overflow",
				status:    http.StatusInternalServerError,
				headers:   http.Header{"Retry-After": []string{"10"}},
				body:      fmt.Sprintf(`{"error":{"code":"server_error","message":"This model's maximum context length is 128000 tokens (%s %s)"}}`, apiKey, bodyCanary),
				wantClass: session.InvocationFailureContextOverflow,
				wantMeta: modelexec.FailureMetadata{
					RetryDisposition:  modelexec.RetryDispositionPermanent,
					ProviderUnhealthy: false,
					HTTPStatus:        500,
				},
			},
			{
				name:      "http_400_context_overflow",
				status:    http.StatusBadRequest,
				body:      fmt.Sprintf(`{"error":{"code":"context_length_exceeded","message":"prompt too long %s"}}`, bodyCanary),
				wantClass: session.InvocationFailureContextOverflow,
				wantMeta: modelexec.FailureMetadata{
					RetryDisposition:  modelexec.RetryDispositionPermanent,
					ProviderUnhealthy: false,
					HTTPStatus:        400,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					for k, vals := range tc.headers {
						for _, v := range vals {
							w.Header().Add(k, v)
						}
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				})

				ctx := context.Background()
				rec := newRecordingStore()
				mgr := newCompositionManager(t, rec)
				defer func() { _ = mgr.Shutdown(ctx) }()
				gid := groupid.NewGroupID()
				group, err := mgr.Load(ctx, gid)
				if err != nil {
					t.Fatalf("mgr.Load: %v", err)
				}
				_, sessPolicy, histPolicy := compositionPolicies()
				inv := mustNew(t,
					WithAPIKey(apiKey),
					WithBaseURL(srv.URL+"/v1"),
					WithHTTPClient(srv.Client()),
					WithClock(func() time.Time { return fixedNow }),
					WithRequestOption(option.WithUnsafeAllowHTTP()),
				)
				rt, sid, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
					Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
					History:           histPolicy,
					Clock:             wallClock{},
					CommitTimeout:     2 * time.Second,
					SettlementTimeout: 5 * time.Second,
					Invoker:           inv,
				}))
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				setupSession(ctx, t, rt, session.ModelBinding{
					Route:     "fail-route",
					APIFlavor: APIFlavor,
					Model:     "gpt-4.1-mini",
				}, "", nil)

				run, err := rt.StartRun(sessionruntime.RunInput{
					UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
				})
				if err != nil {
					t.Fatalf("StartRun: %v", err)
				}
				res, err := run.Wait(ctx)
				if err != nil {
					t.Fatalf("Wait: %v", err)
				}
				if res.EndReason != session.RunEndedError || res.OutcomeKind != modelexec.OutcomeFailure {
					t.Fatalf("RunResult = %+v, want RunEndedError / OutcomeFailure", res)
				}
				if res.FailureClass != tc.wantClass {
					t.Fatalf("FailureClass = %q, want %q", res.FailureClass, tc.wantClass)
				}
				if res.FailureMetadata == nil || *res.FailureMetadata != tc.wantMeta {
					t.Fatalf("FailureMetadata = %+v, want %+v", res.FailureMetadata, tc.wantMeta)
				}

				// Cold reload from durable storage with zero additional writes.
				writesBeforeCold := rec.writes.Load()
				rawGroupBackend, err := rec.resolve(ctx, gid)
				if err != nil {
					t.Fatalf("rec.resolve: %v", err)
				}
				coldHist, err := history.New(rawGroupBackend.Bind(groupstorage.Generation(0), sid.ResourceID()), histPolicy)
				if err != nil {
					t.Fatalf("history.New: %v", err)
				}
				coldSession, err := session.Load(ctx, coldHist, sid, session.Config{Policy: sessPolicy, InstanceID: 2})
				if err != nil {
					t.Fatalf("session.Load: %v", err)
				}
				coldSnap := coldSession.Snapshot()
				var sawFailure session.InvocationFailureView
				var hasFailure bool
				for i := range coldSnap.RecordCount() {
					if fv, ok := coldSnap.RecordAt(i).InvocationFailure(); ok {
						sawFailure, hasFailure = fv, true
					}
				}
				if !hasFailure || sawFailure.Class() != tc.wantClass {
					t.Fatalf("cold InvocationFailureView.Class() = %q (present=%t), want %q", sawFailure.Class(), hasFailure, tc.wantClass)
				}
				wantExpl := fmt.Sprintf("openai-responses HTTP %d", tc.status)
				if expl, ok := sawFailure.Explanation(); !ok || expl != wantExpl {
					t.Fatalf("cold Explanation = (%q, %t), want %q", expl, ok, wantExpl)
				}
				if ev, ok := sawFailure.Evidence(); ok {
					if detail, hasDetail := ev.Detail(); hasDetail {
						t.Fatalf("cold Evidence.Detail unexpectedly set: %q", detail)
					}
				}
				if rec.writes.Load() != writesBeforeCold {
					t.Fatalf("cold reload performed %d writes, want 0", rec.writes.Load()-writesBeforeCold)
				}
				assertNoSecretInBytes(t, rec.allCommittedBytes(), apiKey, keySubstr, wantExpl)
				for _, blob := range rec.allCommittedBytes() {
					s := string(blob)
					for _, forbidden := range []string{bodyCanary, "maximum context", "RetryDisposition", "ProviderUnhealthy", "RetryAfter", "TransportKind"} {
						if strings.Contains(s, forbidden) {
							t.Fatalf("forbidden text %q leaked into durable CBOR: %q", forbidden, s)
						}
					}
				}
			})
		}
	})

	t.Run("empty_call_id_rejected_before_tool_execution", func(t *testing.T) {
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_empty_cid\",\"status\":\"completed\",\"output\":[{\"id\":\"fc1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"\",\"name\":\"lookup_codeword\",\"arguments\":\"{\\\"topic\\\":\\\"smoke\\\"}\"}]}}\n\n"))
		})

		ctx := context.Background()
		rec := newRecordingStore()
		mgr := newCompositionManager(t, rec)
		defer func() { _ = mgr.Shutdown(ctx) }()
		group, err := mgr.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatalf("mgr.Load: %v", err)
		}
		_, sessPolicy, histPolicy := compositionPolicies()
		exec := &codewordExecutor{nonce: "UNUSED", maxCalls: 4}
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
			History:           histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           inv,
			ToolExecutor:      exec,
		}))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		setupSession(ctx, t, rt, session.ModelBinding{
			Route:     "empty-cid-route",
			APIFlavor: APIFlavor,
			Model:     "gpt-4.1-mini",
		}, "", []session.ToolDefinition{{
			Name:           lookupToolName,
			ArgumentSchema: []byte(lookupToolSchema),
		}})

		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
			MaxTurns:  4,
		})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if _, err := run.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if exec.prepareCount.Load() != 0 || exec.execCount.Load() != 0 {
			t.Fatalf("tool must not run on empty call_id: prepare=%d exec=%d", exec.prepareCount.Load(), exec.execCount.Load())
		}
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		assertLastRunOutcome(t, snap, session.RunEndedError)
	})

	t.Run("incomplete_response_omits_truncated_call", func(t *testing.T) {
		srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"sequence_number\":0,\"response\":{\"id\":\"resp_inc\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"truncated\"}]},{\"id\":\"fc1\",\"type\":\"function_call\",\"status\":\"incomplete\",\"call_id\":\"call_cut\",\"name\":\"lookup_codeword\",\"arguments\":\"{\\\"topic\\\":\\\"\"}],\"usage\":{\"input_tokens\":20,\"output_tokens\":256}}}\n\n"))
		})

		ctx := context.Background()
		rec := newRecordingStore()
		mgr := newCompositionManager(t, rec)
		defer func() { _ = mgr.Shutdown(ctx) }()
		group, err := mgr.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatalf("mgr.Load: %v", err)
		}
		_, sessPolicy, histPolicy := compositionPolicies()
		exec := &codewordExecutor{nonce: "UNUSED", maxCalls: 4}
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
			History:           histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           inv,
			ToolExecutor:      exec,
		}))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		setupSession(ctx, t, rt, session.ModelBinding{
			Route:     "inc-route",
			APIFlavor: APIFlavor,
			Model:     "gpt-4.1-mini",
		}, "", []session.ToolDefinition{{
			Name:           lookupToolName,
			ArgumentSchema: []byte(lookupToolSchema),
		}})

		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
			MaxTurns:  4,
		})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		res, err := run.Wait(ctx)
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if res.Turns != 1 || res.ToolCalls != 0 {
			t.Fatalf("Turns=%d ToolCalls=%d, want 1 and 0", res.Turns, res.ToolCalls)
		}
		if exec.execCount.Load() != 0 {
			t.Fatalf("truncated call was executed %d times, want 0", exec.execCount.Load())
		}
		if res.EndReason != session.RunEndedLimit || res.ResponseTerminal != session.ResponseTerminalLimit || len(res.RequestedCalls) != 0 {
			t.Fatalf("EndReason=%q ResponseTerminal=%q RequestedCalls=%d, want limit/limit/0", res.EndReason, res.ResponseTerminal, len(res.RequestedCalls))
		}
		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if end := lastRunEnded(t, snap); end.Reason() != session.RunEndedLimit || end.BulkToolCloseout() {
			t.Fatalf("RunEnded reason=%q bulk=%t, want limit and no bulk closeout", end.Reason(), end.BulkToolCloseout())
		}
		var sawLimit bool
		for i := range snap.RecordCount() {
			if mr, ok := snap.RecordAt(i).ModelResponse(); ok && mr.Terminal() == session.ResponseTerminalLimit {
				sawLimit = true
			}
		}
		if !sawLimit {
			t.Fatal("expected committed ModelResponse with ResponseTerminalLimit")
		}
	})

	t.Run("incomplete_response_retains_complete_call_without_execution", func(t *testing.T) {
		const completedArgs = `{"topic":"kept"}`
		var turn atomic.Int32
		var mu sync.Mutex
		var wireRequests []map[string]any
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			mu.Lock()
			wireRequests = append(wireRequests, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			switch turn.Add(1) {
			case 1:
				// One wire-complete call followed by a wire-truncated one.
				_, _ = w.Write([]byte("event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"sequence_number\":0,\"response\":{\"id\":\"resp_inc_calls\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"partial\"}]},{\"id\":\"fc1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_done\",\"name\":\"lookup_codeword\",\"arguments\":\"{\\\"topic\\\":\\\"kept\\\"}\"},{\"id\":\"fc2\",\"type\":\"function_call\",\"status\":\"in_progress\",\"call_id\":\"call_cut\",\"name\":\"lookup_codeword\",\"arguments\":\"{\\\"topic\\\":\\\"\"}],\"usage\":{\"input_tokens\":20,\"output_tokens\":256}}}\n\n"))
			case 2:
				_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_follow\",\"status\":\"completed\",\"output\":[{\"id\":\"m2\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}],\"usage\":{\"input_tokens\":40,\"output_tokens\":2}}}\n\n"))
			default:
				http.Error(w, "unexpected extra turn", http.StatusInternalServerError)
			}
		})

		ctx := context.Background()
		rec := newRecordingStore()
		mgr := newCompositionManager(t, rec)
		defer func() { _ = mgr.Shutdown(ctx) }()
		group, err := mgr.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatalf("mgr.Load: %v", err)
		}
		_, sessPolicy, histPolicy := compositionPolicies()
		exec := &codewordExecutor{nonce: "UNUSED", maxCalls: 4}
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
			History:           histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           inv,
			ToolExecutor:      exec,
		}))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		setupSession(ctx, t, rt, session.ModelBinding{
			Route:     "inc-calls-route",
			APIFlavor: APIFlavor,
			Model:     "gpt-4.1-mini",
		}, "", []session.ToolDefinition{{
			Name:           lookupToolName,
			ArgumentSchema: []byte(lookupToolSchema),
		}})

		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
			MaxTurns:  4,
		})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		res, err := run.Wait(ctx)
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if exec.prepareCount.Load() != 0 || exec.execCount.Load() != 0 {
			t.Fatalf("retained call must not run: prepare=%d exec=%d", exec.prepareCount.Load(), exec.execCount.Load())
		}
		if res.EndReason != session.RunEndedLimit || res.ResponseTerminal != session.ResponseTerminalLimit ||
			res.Turns != 1 || res.ToolCalls != 0 || len(res.RequestedCalls) != 1 {
			t.Fatalf("EndReason=%q ResponseTerminal=%q Turns=%d ToolCalls=%d RequestedCalls=%d, want limit/limit/1/0/1",
				res.EndReason, res.ResponseTerminal, res.Turns, res.ToolCalls, len(res.RequestedCalls))
		}

		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if end := lastRunEnded(t, snap); end.Reason() != session.RunEndedLimit || !end.BulkToolCloseout() {
			t.Fatalf("RunEnded reason=%q bulk=%t, want limit with bulk closeout", end.Reason(), end.BulkToolCloseout())
		}
		var committedCalls []string
		for i := range snap.RecordCount() {
			if mr, ok := snap.RecordAt(i).ModelResponse(); ok {
				for j := range mr.CallCount() {
					call := mr.CallAt(j)
					committedCalls = append(committedCalls, call.ProviderCallID()+" "+string(call.Arguments().Copy()))
				}
			}
		}
		if len(committedCalls) != 1 || committedCalls[0] != "call_done "+completedArgs {
			t.Fatalf("committed calls = %q, want only the wire-complete call", committedCalls)
		}

		// A follow-up run on the same session replays the retained call with a
		// not-invoked result and never replays the truncated call.
		run2, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("again")}}},
			MaxTurns:  4,
		})
		if err != nil {
			t.Fatalf("follow-up StartRun: %v", err)
		}
		res2, err := run2.Wait(ctx)
		if err != nil {
			t.Fatalf("follow-up Wait: %v", err)
		}
		if res2.EndReason != session.RunEndedCompleted || exec.execCount.Load() != 0 {
			t.Fatalf("follow-up EndReason=%q exec=%d, want completed and 0", res2.EndReason, exec.execCount.Load())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(wireRequests) != 2 {
			t.Fatalf("wireRequests = %d, want 2", len(wireRequests))
		}
		raw, _ := json.Marshal(wireRequests[1])
		if strings.Contains(string(raw), "call_cut") {
			t.Fatalf("truncated call replayed on follow-up: %s", raw)
		}
		input, _ := wireRequests[1]["input"].([]any)
		callIdx, outIdx := -1, -1
		for i, it := range input {
			m, _ := it.(map[string]any)
			switch {
			case m["type"] == "function_call" && m["call_id"] == "call_done":
				callIdx = i
				if m["name"] != lookupToolName || m["arguments"] != completedArgs {
					t.Errorf("replayed function_call = %v", m)
				}
			case m["type"] == "function_call_output" && m["call_id"] == "call_done":
				outIdx = i
				if out, _ := m["output"].(string); !strings.Contains(out, "Tool was not invoked") {
					t.Errorf("replayed function_call_output = %v, want not-invoked notice", m)
				}
			}
		}
		if callIdx < 0 || outIdx != callIdx+1 {
			t.Fatalf("function_call at %d / output at %d, want adjacent pair; raw=%s", callIdx, outIdx, raw)
		}
	})

	t.Run("mid_stream_cancel_ends_run_interrupted", func(t *testing.T) {
		started := make(chan struct{})
		released := make(chan struct{})
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":0,\"output_index\":0,\"content_index\":0,\"delta\":\"streaming...\"}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			close(started)
			<-r.Context().Done()
			close(released)
		})

		ctx := context.Background()
		rec := newRecordingStore()
		mgr := newCompositionManager(t, rec)
		defer func() { _ = mgr.Shutdown(ctx) }()
		group, err := mgr.Load(ctx, groupid.NewGroupID())
		if err != nil {
			t.Fatalf("mgr.Load: %v", err)
		}
		_, sessPolicy, histPolicy := compositionPolicies()
		inv := mustNew(t,
			WithAPIKey("sk-test"),
			WithBaseURL(srv.URL+"/v1"),
			WithHTTPClient(srv.Client()),
			WithRequestOption(option.WithUnsafeAllowHTTP()),
		)
		rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
			Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
			History:           histPolicy,
			Clock:             wallClock{},
			CommitTimeout:     2 * time.Second,
			SettlementTimeout: 5 * time.Second,
			Invoker:           inv,
		}))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		setupSession(ctx, t, rt, session.ModelBinding{
			Route:     "cancel-route",
			APIFlavor: APIFlavor,
			Model:     "gpt-4.1-mini",
		}, "", nil)

		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("stream forever")}}},
		})
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		<-started
		run.Cancel()
		if _, err := run.Wait(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait err = %v, want context.Canceled", err)
		}
		<-released

		snap, err := rt.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		assertLastRunOutcome(t, snap, session.RunEndedCancelled)
	})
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

func assertLastRunOutcome(t *testing.T, snap session.Snapshot, want session.RunEndedReason) {
	t.Helper()
	if end := lastRunEnded(t, snap); end.Reason() != want {
		t.Fatalf("RunEnded.Reason = %q, want %q", end.Reason(), want)
	}
}

// gateClock is a modelresilience.Clock whose Wait blocks until release is
// closed, so a test can observe the WaitingRetry status before the retry
// proceeds without spending wall-clock backoff time.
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

// observingInvoker records what SessionRuntime hands the Invoker stack: the
// request identity on the Invoke context and the final Outcome.
type observingInvoker struct {
	inner modelexec.Invoker

	mu      sync.Mutex
	reqIDs  []session.ModelRequestID
	outcome []modelexec.Outcome
}

func (o *observingInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	id, _ := modelexec.RequestIDFromContext(ctx)
	out, err := o.inner.Invoke(ctx, req, emit)
	o.mu.Lock()
	o.reqIDs = append(o.reqIDs, id)
	o.outcome = append(o.outcome, out)
	o.mu.Unlock()
	return out, err
}

func TestCompositionSharedInvokerFollowsBindingRoute(t *testing.T) {
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":0,\"response\":{\"id\":\"resp_r\",\"status\":\"completed\",\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"))
	})

	ctx := context.Background()
	mgr := newCompositionManager(t, newRecordingStore())
	defer func() { _ = mgr.Shutdown(ctx) }()
	group, err := mgr.Load(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	_, sessPolicy, histPolicy := compositionPolicies()
	obs := &observingInvoker{inner: mustNew(t,
		WithAPIKey("sk-test"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)}
	rt, _, err := sessionruntime.Create(ctx, group, sessionruntime.StaticConfig(sessionruntime.Config{
		Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
		History:           histPolicy,
		Clock:             wallClock{},
		CommitTimeout:     2 * time.Second,
		SettlementTimeout: 5 * time.Second,
		Invoker:           obs,
	}))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	routes := []string{"route-a", "route-b"}
	for _, route := range routes {
		setupSession(ctx, t, rt, session.ModelBinding{Route: route, APIFlavor: APIFlavor, Model: "gpt-4.1-mini"}, "", nil)
		run, err := rt.StartRun(sessionruntime.RunInput{
			UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hi")}}},
			MaxTurns:  1,
		})
		if err != nil {
			t.Fatalf("StartRun(%s): %v", route, err)
		}
		if _, err := run.Wait(ctx); err != nil {
			t.Fatalf("Wait(%s): %v", route, err)
		}
	}

	// The adapter's own Outcome leaves SelectedRoute nil (adapters stay
	// route-agnostic), while Interaction attributes each committed Usage record
	// to its active ModelBinding.Route.
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.outcome) != len(routes) {
		t.Fatalf("outcomes = %d, want %d", len(obs.outcome), len(routes))
	}
	for i, out := range obs.outcome {
		if out.Usage == nil || len(out.Usage.Buckets) != 1 {
			t.Fatalf("outcome %d Usage = %+v", i, out.Usage)
		}
		if got := out.Usage.Buckets[0].SelectedRoute; got != nil {
			t.Errorf("outcome %d SelectedRoute = %q, want nil from adapter", i, *got)
		}
	}
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var gotRoutes []string
	for i := range snap.RecordCount() {
		if uView, ok := snap.RecordAt(i).Usage(); ok {
			buckets := uView.Report().Buckets()
			if buckets.Len() != 1 {
				t.Fatalf("usage %d buckets = %d, want 1", len(gotRoutes), buckets.Len())
			}
			route, ok := buckets.At(0).SelectedRoute()
			if !ok {
				t.Fatalf("usage %d SelectedRoute unset", len(gotRoutes))
			}
			gotRoutes = append(gotRoutes, route)
		}
	}
	if len(gotRoutes) != len(routes) || gotRoutes[0] != routes[0] || gotRoutes[1] != routes[1] {
		t.Errorf("committed usage routes = %q, want %q", gotRoutes, routes)
	}
}

func TestCompositionResilientRetryStampsSessionIDAndHidesTransientFailure(t *testing.T) {
	const (
		apiKey     = "sk-sentinel-never-leak-9f8e7d"
		keySubstr  = "never-leak-9f8e7d"
		bodySecret = "body-secret-canary-4471"
		hdrSecret  = "header-secret-canary-9920"
		finalText  = "recovered after retry"
	)

	var mu sync.Mutex
	var attemptSIDs [][]string
	var attempts atomic.Int32
	retryingSeen := make(chan struct{})
	deltaSeen := make(chan struct{})
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attemptSIDs = append(attemptSIDs, r.Header.Values(providerhttp.SessionHeaderName))
		mu.Unlock()
		switch attempts.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-Upstream-Debug", hdrSecret)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `{"error":{"code":"rate_limit_exceeded","type":"requests","message":"slow down %s"}}`, bodySecret)
		case 2:
			// Hold attempt 2's frames until the subscriber drains Retrying and
			// ContentDelta so subscriber coalescing and Response-commit drop
			// cannot hide those transient events under any schedule.
			select {
			case <-retryingSeen:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			flusher, _ := w.(http.Flusher)
			for _, f := range []string{
				"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"resp_retry\",\"status\":\"in_progress\"}}\n\n",
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"output_index\":0,\"content_index\":0,\"delta\":\"" + finalText + "\"}\n\n",
			} {
				_, _ = w.Write([]byte(f))
				if flusher != nil {
					flusher.Flush()
				}
			}
			select {
			case <-deltaSeen:
			case <-r.Context().Done():
				return
			}
			completed := "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_retry\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"" + finalText + "\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":3,\"total_tokens\":13}}}\n\n"
			_, _ = w.Write([]byte(completed))
			if flusher != nil {
				flusher.Flush()
			}
		default:
			http.Error(w, "unexpected extra attempt", http.StatusInternalServerError)
		}
	})

	forgedID := testRequestID(t, "SES9999999999999999999999")
	opCtx := modelexec.WithRequestID(context.Background(), forgedID)

	rec := newRecordingStore()
	mgr := newCompositionManager(t, rec)
	defer func() { _ = mgr.Shutdown(context.Background()) }()
	group, err := mgr.Load(opCtx, groupid.NewGroupID())
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}

	_, sessPolicy, histPolicy := compositionPolicies()
	openai := mustNew(t,
		WithAPIKey(apiKey),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	innerObs := &observingInvoker{inner: openai}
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

	rt, sid, err := sessionruntime.Create(opCtx, group, sessionruntime.StaticConfig(sessionruntime.Config{
		Session:           session.Config{Policy: sessPolicy, InstanceID: 1},
		History:           histPolicy,
		Clock:             wallClock{},
		CommitTimeout:     2 * time.Second,
		SettlementTimeout: 5 * time.Second,
		Invoker:           obs,
	}))
	if err != nil {
		t.Fatalf("sessionruntime.Create: %v", err)
	}
	setupSession(opCtx, t, rt, session.ModelBinding{
		Route:     "loopback-retry",
		APIFlavor: APIFlavor,
		Model:     "gpt-4.1-mini",
	}, "", nil)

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

	run, err := rt.StartRun(sessionruntime.RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new("hello")}}},
		MaxTurns:  1,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	res, err := run.Wait(opCtx)
	if err != nil {
		t.Fatalf("run.Wait: %v", err)
	}
	<-subDone
	sub.Close()

	if res.Turns != 1 {
		t.Fatalf("Turns = %d, want 1 (retry must stay inside one ModelRequest)", res.Turns)
	}
	if attempts.Load() != 2 {
		t.Fatalf("HTTP attempts = %d, want 2", attempts.Load())
	}

	// Every attempt carries the real Session identity, never the forged one.
	wantSID := sid.String()
	if wantSID == forgedID.RunID().SessionID().String() {
		t.Fatal("forged and real session IDs must differ")
	}
	mu.Lock()
	for i, vals := range attemptSIDs {
		if len(vals) != 1 || vals[0] != wantSID {
			t.Errorf("attempt %d %s = %v, want [%s]", i+1, providerhttp.SessionHeaderName, vals, wantSID)
		}
	}
	mu.Unlock()

	obs.mu.Lock()
	if len(obs.reqIDs) != 1 || obs.reqIDs[0].RunID().SessionID() != sid || obs.reqIDs[0] == forgedID {
		t.Errorf("Invoke ctx request IDs = %v, want one ID in real session %s", obs.reqIDs, wantSID)
	}
	outBlob, _ := json.Marshal(obs.outcome)
	if len(obs.outcome) != 1 || obs.outcome[0].Failure != nil || obs.outcome[0].Response == nil {
		t.Errorf("final Outcome = %+v, want Response and no Failure", obs.outcome)
	}
	obs.mu.Unlock()

	// Subscribers see WaitingRetry -> Retrying -> content deltas.
	waitIdx, retryIdx, deltaIdx := -1, -1, -1
	var summaries []string
	for i, ev := range subEvents {
		if ev.Kind != sessionruntime.EventModelProgress || ev.ModelProgress == nil {
			continue
		}
		p := ev.ModelProgress.Progress
		if p.Status != nil {
			summaries = append(summaries, p.Status.Summary)
			switch p.Status.Phase {
			case modelexec.InvocationStatusWaitingRetry:
				if waitIdx < 0 {
					waitIdx = i
				}
			case modelexec.InvocationStatusRetrying:
				if retryIdx < 0 {
					retryIdx = i
				}
			}
		}
		if p.ContentDelta != nil && deltaIdx < 0 {
			deltaIdx = i
		}
	}
	if waitIdx < 0 || retryIdx < 0 || deltaIdx < 0 || waitIdx >= retryIdx || retryIdx >= deltaIdx {
		t.Fatalf("event order waiting=%d retrying=%d delta=%d, want strictly increasing", waitIdx, retryIdx, deltaIdx)
	}

	// Durable history holds one request and response and no transient failure.
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("rt.Snapshot: %v", err)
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

	innerObs.mu.Lock()
	innerBlob, _ := json.Marshal(innerObs.outcome)
	if len(innerObs.outcome) != 2 || innerObs.outcome[0].Failure == nil || innerObs.outcome[1].Response == nil {
		t.Errorf("inner attempt outcomes = %+v, want [Failure, Response]", innerObs.outcome)
	}
	if len(innerObs.reqIDs) != 2 || innerObs.reqIDs[0] != innerObs.reqIDs[1] || innerObs.reqIDs[0].RunID().SessionID() != sid {
		t.Errorf("inner attempt request IDs = %v, want two identical IDs in real session %s", innerObs.reqIDs, wantSID)
	}
	innerObs.mu.Unlock()

	// No planted secret reaches statuses, any attempt Outcome (including the 429 failure), or committed bytes.
	for _, s := range summaries {
		for _, secret := range []string{bodySecret, hdrSecret, apiKey, keySubstr} {
			if strings.Contains(s, secret) {
				t.Errorf("status summary %q leaked %q", s, secret)
			}
		}
	}
	for _, secret := range []string{bodySecret, hdrSecret, apiKey, keySubstr} {
		if strings.Contains(string(innerBlob), secret) {
			t.Errorf("inner attempt Outcomes leaked %q", secret)
		}
		if strings.Contains(string(outBlob), secret) {
			t.Errorf("final Outcome leaked %q", secret)
		}
	}
	commits := rec.allCommittedBytes()
	assertNoSecretInBytes(t, commits, apiKey, keySubstr, finalText)
	assertNoSecretInBytes(t, commits, bodySecret, "", finalText)
	assertNoSecretInBytes(t, commits, hdrSecret, "", finalText)
}
