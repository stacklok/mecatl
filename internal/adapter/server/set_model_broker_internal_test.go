package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// brokerSwitchService builds a Service over store with runtime as its MCP broker
// and a SessionEngineWithTools factory that records the selector of every build.
func brokerSwitchService(t *testing.T, store port.SessionStore, broker brokercontract.Service, built *[]ProviderSelector) *Service {
	t.Helper()
	svc, err := NewService(Config{
		Engine: brokerEngineResult().Engine, Store: store,
		PlacementProvider: brokerPlacementProvider{}, PlacementScope: "test",
		OwnershipEnforced: true, MCPBroker: broker,
		SessionEngine: func(context.Context, ProviderSelector, []mcp.ServerConfig, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
			t.Fatal("a broker session used the catalogue-less factory")
			return SessionEngineResult{}, nil
		},
		SessionEngineWithTools: func(_ context.Context, sel ProviderSelector, _ []mcp.ServerConfig, _ SessionProfile, _ string, mode session.PermissionMode, _ []tool.Tool, _ []string) (SessionEngineResult, error) {
			*built = append(*built, sel)
			turn := func() mockllm.Turn {
				return mockllm.ChunksTurn(mockllm.TextChunk("ok"), mockllm.UsageChunk(session.Usage{InputTokens: 11, OutputTokens: 7}), port.Chunk{Kind: port.ChunkDone, Stop: session.StopEndTurn})
			}
			eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(turn(), turn()), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Store: store, Model: sel.ModelID})
			return SessionEngineResult{Engine: eng, ProviderID: sel.ProviderID, ModelID: sel.ModelID, BuiltForMode: mode, Close: func() error { return nil }}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

// TestSetModelKeepsMCPBrokerBinding proves acceptance criterion 3 with the MCP
// broker wired: the switch rebuilds the engine for the new model but keeps the
// session's broker binding and the attachment the Service holds for it, as well
// as its owner, incarnation, counters and usage.
func TestSetModelKeepsMCPBrokerBinding(t *testing.T) {
	runtime := testBrokerRuntime(t)
	defer runtime.Close()
	store := memstore.New()
	var built []ProviderSelector
	svc := brokerSwitchService(t, store, runtime, &built)
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	ctx := session.WithPrincipal(context.Background(), &alice)

	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := svc.StartRun(ctx, sess.ID, "turn one")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	for range run.Events() {
	}
	svc.Persist(ctx, sess.ID)
	svc.FinishRun(sess.ID, run)
	before, err := store.Load(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if before.ExternalBinding == "" || before.UsageFor(session.UsageKindMain) == (session.Usage{}) {
		t.Fatalf("precondition: binding %q and usage %+v must both be set, or the check below proves nothing", before.ExternalBinding, before.UsageFor(session.UsageKindMain))
	}
	attachedBinding := func() session.ExternalBinding {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		if attachment := svc.brokerAttachments[sess.ID]; attachment != nil {
			return attachment.Binding()
		}
		return ""
	}
	if attachedBinding() != before.ExternalBinding {
		t.Fatalf("precondition: the Service's attachment is %q, want the stored binding %q", attachedBinding(), before.ExternalBinding)
	}

	switched, err := svc.SetModel(ctx, sess.ID, ModelSwitch{ModelID: strPtr("gpt-5-mini")})
	if err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if got := built[len(built)-1]; got != (ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"}) {
		t.Fatalf("the engine was built for %+v, want openai/gpt-5-mini", got)
	}
	after, err := store.Load(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Load after: %v", err)
	}
	if after.ModelID != "gpt-5-mini" {
		t.Fatalf("precondition: the switch did not apply, stored model = %q", after.ModelID)
	}
	if switched.ExternalBinding != before.ExternalBinding || after.ExternalBinding != before.ExternalBinding || attachedBinding() != before.ExternalBinding {
		t.Fatalf("broker binding returned/stored/attached = %q/%q/%q, want the unchanged %q", switched.ExternalBinding, after.ExternalBinding, attachedBinding(), before.ExternalBinding)
	}
	if after.Incarnation() != before.Incarnation() || *after.Owner != *before.Owner ||
		after.Counters != before.Counters || after.UsageFor(session.UsageKindMain) != before.UsageFor(session.UsageKindMain) {
		t.Fatal("incarnation, owner, counters or usage changed by the switch")
	}
}

func strPtr(s string) *string { return &s }

// TestSetModelRefusedOnAuthorizingSession proves the authorizing half of
// acceptance criterion 4: a session parked for an external authorization, whether
// stored alone or held by a run that has parked on it, is refused with
// FAILED_PRECONDITION before any engine is built or anything is saved.
//
// It also records why SetModel's last live-run gate, which lets a run whose
// outcome is RunOutcomeAuthorizationPending through, is not reachable by itself:
// the engine moves the session to StateAuthorizing before it publishes that
// outcome, so a pending-outcome run is always refused by the state check first.
func TestSetModelRefusedOnAuthorizingSession(t *testing.T) {
	f := newLifecycleFixture(t, session.AuthorizationPending, nil, time.Now, nil)
	t.Cleanup(f.svc.Close)
	id := session.SessionID("authorization-session")
	ctx := context.Background()
	assertRefusedUntouched := func(t *testing.T) {
		t.Helper()
		builds := len(*f.builtTools)
		_, err := f.svc.SetModel(ctx, id, ModelSwitch{ReasoningEffort: strPtr("high")})
		if !errors.Is(err, ErrFailedPrecondition) {
			t.Fatalf("SetModel on an authorizing session = %v, want ErrFailedPrecondition", err)
		}
		if n := len(*f.builtTools) - builds; n != 0 {
			t.Fatalf("a refused switch built %d engines, want none", n)
		}
		stored, err := f.store.Load(ctx, id)
		if err != nil || stored.ReasoningEffort != "" || stored.State != session.StateAuthorizing {
			t.Fatalf("stored session = %+v (%v), want unchanged and still authorizing", stored, err)
		}
	}

	t.Run("stored session with no live run", func(t *testing.T) {
		assertRefusedUntouched(t)
	})

	t.Run("run parked for authorization", func(t *testing.T) {
		parkingTool := &lifecycleParkingTool{lifecycleTool: &lifecycleTool{}, authorization: f.pending.Authorization}
		catalog := tool.NewCatalog()
		catalog.MustRegister(parkingTool)
		engine := agent.NewEngine(agent.Deps{
			LLM:     mockllm.New(mockllm.ToolCallTurn(session.NewToolCall("parking-call", parkingTool.Spec().Name, json.RawMessage(`{}`)))),
			Catalog: catalog, Policy: lifecycleAllowPolicy{}, Store: f.store, Model: "mock",
		})
		ref := session.EnvironmentRef{Kind: session.EnvKindMem, ID: "/repo", Revision: "in-tree-v1"}
		parked := session.New("parking-session", session.ModeDefault, ref, session.Limits{}, time.Now())
		env, err := tool.NewEnvironment(ref, memfs.NewWorkspace("/repo"), memledger.New(), nil)
		if err != nil {
			t.Fatal(err)
		}
		run := engine.Run(ctx, parked, env, agent.RunRequest{Text: "park", CanPresentAuthorization: true})
		for range run.Events() {
		}
		if run.Outcome() != agent.RunOutcomeAuthorizationPending {
			t.Fatalf("precondition: parking outcome = %q", run.Outcome())
		}
		if parked.State != session.StateAuthorizing {
			t.Fatalf("a run with outcome AuthorizationPending left its session %s, want authorizing: the state check, not the outcome carve-out, is what refuses it", parked.State)
		}
		f.svc.mu.Lock()
		f.svc.runs[id] = &runState{run: run, sess: parked, settled: make(chan struct{})}
		f.svc.mu.Unlock()
		defer func() {
			f.svc.mu.Lock()
			delete(f.svc.runs, id)
			f.svc.mu.Unlock()
		}()
		assertRefusedUntouched(t)
	})
}

// TestSetModelOnSessionRehydratedAfterBrokerRestart proves that a switch works on a
// broker session that this process holds no engine for and whose recorded broker
// binding the process's broker cannot match (the session was created before a
// restart, or on another replica). Run entry rebuilds such a session without broker
// tools instead of refusing it, so SetModel must too.
func TestSetModelOnSessionRehydratedAfterBrokerRestart(t *testing.T) {
	store := memstore.New()
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	ctx := session.WithPrincipal(context.Background(), &alice)

	runtimeBefore := testBrokerRuntime(t)
	defer runtimeBefore.Close()
	var builtBefore []ProviderSelector
	before := brokerSwitchService(t, store, runtimeBefore, &builtBefore)
	sess, err := before.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := before.StartRun(ctx, sess.ID, "turn one")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	for range run.Events() {
	}
	before.Persist(ctx, sess.ID)
	before.FinishRun(sess.ID, run)
	recorded, err := store.Load(ctx, sess.ID)
	if err != nil || recorded.ExternalBinding == "" {
		t.Fatalf("precondition: the session needs a recorded broker binding (%q, %v)", recorded.ExternalBinding, err)
	}
	before.Close()

	// A new process: the same store, a broker that never saw this session.
	runtimeAfter := testBrokerRuntime(t)
	defer runtimeAfter.Close()
	var builtAfter []ProviderSelector
	after := brokerSwitchService(t, store, runtimeAfter, &builtAfter)

	if _, err := after.SetModel(ctx, sess.ID, ModelSwitch{ModelID: strPtr("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel on a session rehydrated against a broker that cannot match its binding = %v, want success", err)
	}
	if n := len(builtAfter); n != 1 || builtAfter[0] != (ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"}) {
		t.Fatalf("builds after the restart = %+v, want exactly one, for openai/gpt-5-mini", builtAfter)
	}
	stored, err := store.Load(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if stored.ModelID != "gpt-5-mini" || stored.ExternalBinding != recorded.ExternalBinding {
		t.Fatalf("stored model %q and binding %q, want gpt-5-mini and the unchanged %q", stored.ModelID, stored.ExternalBinding, recorded.ExternalBinding)
	}
}

// restartedBrokerService builds the second process of a restart: the same store, a
// broker runtime that never saw the session, and one turn already run on it, so the
// session now holds a registered engine that was built without broker tools.
func restartedBrokerService(t *testing.T) (svc *Service, store port.SessionStore, id session.SessionID, ctx context.Context, built *[]ProviderSelector, recordedBinding session.ExternalBinding) {
	t.Helper()
	store = memstore.New()
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	ctx = session.WithPrincipal(context.Background(), &alice)

	runtimeBefore := testBrokerRuntime(t)
	t.Cleanup(func() { _ = runtimeBefore.Close() })
	var builtBefore []ProviderSelector
	before := brokerSwitchService(t, store, runtimeBefore, &builtBefore)
	sess, err := before.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := before.StartRun(ctx, sess.ID, "turn one")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	for range run.Events() {
	}
	before.Persist(ctx, sess.ID)
	before.FinishRun(sess.ID, run)
	recorded, err := store.Load(ctx, sess.ID)
	if err != nil || recorded.ExternalBinding == "" {
		t.Fatalf("precondition: the session needs a recorded broker binding (%q, %v)", recorded.ExternalBinding, err)
	}
	before.Close()

	runtimeAfter := testBrokerRuntime(t)
	t.Cleanup(func() { _ = runtimeAfter.Close() })
	built = new([]ProviderSelector)
	svc = brokerSwitchService(t, store, runtimeAfter, built)
	// One turn on the new process rehydrates the session without broker tools and
	// leaves an engine registered for it.
	run, err = svc.StartRun(ctx, sess.ID, "turn two")
	if err != nil {
		t.Fatalf("StartRun after the restart: %v", err)
	}
	for range run.Events() {
	}
	svc.Persist(ctx, sess.ID)
	svc.FinishRun(sess.ID, run)
	svc.mu.Lock()
	_, registered := svc.sessionEngines[sess.ID]
	svc.mu.Unlock()
	if !registered {
		t.Fatal("precondition: the turn after the restart must leave an engine registered for the session")
	}
	return svc, store, sess.ID, ctx, built, recorded.ExternalBinding
}

// TestSetModelWithARehydratedEngineAfterBrokerRestart is the second half of the
// restart case: a turn has already run on the new process, so an engine is
// registered and SetModel replaces it. The replacement must tolerate the binding
// that cannot match, as the first build did.
func TestSetModelWithARehydratedEngineAfterBrokerRestart(t *testing.T) {
	svc, store, id, ctx, built, binding := restartedBrokerService(t)
	before := len(*built)
	if _, err := svc.SetModel(ctx, id, ModelSwitch{ModelID: strPtr("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel with a registered engine after a broker restart = %v, want success", err)
	}
	if n := len(*built) - before; n != 1 || (*built)[len(*built)-1] != (ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"}) {
		t.Fatalf("builds for the switch = %d, last %+v, want one for openai/gpt-5-mini", n, (*built)[len(*built)-1])
	}
	stored, err := store.Load(ctx, id)
	if err != nil || stored.ModelID != "gpt-5-mini" || stored.ExternalBinding != binding {
		t.Fatalf("stored model %q binding %q (%v), want gpt-5-mini and the unchanged %q", stored.ModelID, stored.ExternalBinding, err, binding)
	}
}

// TestRunEntryRebuildsAStaleEngineAfterBrokerRestart is the same case reached from
// run entry: another replica switched the model, so this replica's registered
// engine is stale and the next run rebuilds it.
func TestRunEntryRebuildsAStaleEngineAfterBrokerRestart(t *testing.T) {
	svc, store, id, ctx, built, _ := restartedBrokerService(t)
	other, err := store.Load(ctx, id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := other.SetModelSelection("openai", "gpt-5-mini", ""); err != nil {
		t.Fatalf("SetModelSelection: %v", err)
	}
	if err := store.Save(ctx, other); err != nil {
		t.Fatalf("Save: %v", err)
	}
	run, err := svc.StartRun(ctx, id, "turn three")
	if err != nil {
		t.Fatalf("StartRun on a stale engine after a broker restart = %v, want success", err)
	}
	for range run.Events() {
	}
	svc.Persist(ctx, id)
	svc.FinishRun(id, run)
	if got := (*built)[len(*built)-1]; got != (ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"}) {
		t.Fatalf("the engine was rebuilt for %+v, want openai/gpt-5-mini", got)
	}
}

// TestGetSessionIgnoresAStaleCachedEngine proves the read side: a registered engine
// built for another selector than the stored one (another replica's switch, or a
// switch whose save failed) must not decide what GetSession reports.
func TestGetSessionIgnoresAStaleCachedEngine(t *testing.T) {
	svc, store, id, ctx, _, _ := restartedBrokerService(t)
	other, err := store.Load(ctx, id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := other.SetModelSelection("openai", "gpt-5-mini", ""); err != nil {
		t.Fatalf("SetModelSelection: %v", err)
	}
	if err := store.Save(ctx, other); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := svc.GetSession(ctx, id)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got := svc.resolvedModelFor(loaded); got.ModelID != "gpt-5-mini" {
		t.Fatalf("resolved model after another replica's switch = %q, want the stored gpt-5-mini, not the cached engine's gpt-5", got.ModelID)
	}
}
