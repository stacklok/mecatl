package server_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// modelSwitchProbe is a selector-honouring SessionEngineFactory: every engine it
// builds answers "reply-<model>/<effort>" and records the requests its provider
// receives, so a test sees both the selectors the server built for and the model
// the provider was actually asked for.
type modelSwitchProbe struct {
	mu        sync.Mutex
	selectors []server.ProviderSelector
	requests  []port.LLMRequest
	failModel string
}

func (p *modelSwitchProbe) factory() server.SessionEngineFactory {
	return func(_ context.Context, sel server.ProviderSelector, _ []mcp.ServerConfig, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
		p.mu.Lock()
		p.selectors = append(p.selectors, sel)
		p.mu.Unlock()
		if p.failModel != "" && sel.ModelID == p.failModel {
			return server.SessionEngineResult{}, errors.New("factory refuses " + sel.ModelID)
		}
		model := sel.ModelID
		if model == "" {
			model = "shared-model"
		}
		provider := sel.ProviderID
		if provider == "" {
			provider = "openai"
		}
		turns := make([]mockllm.Turn, 4)
		for i := range turns {
			turns[i] = mockllm.ChunksTurn(
				mockllm.TextChunk("reply-"+model+"/"+sel.ReasoningEffort),
				mockllm.UsageChunk(session.Usage{InputTokens: 11, OutputTokens: 7}),
				port.Chunk{Kind: port.ChunkDone, Stop: session.StopEndTurn},
			)
		}
		eng := agent.NewEngine(agent.Deps{
			LLM: mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
				p.mu.Lock()
				p.requests = append(p.requests, req)
				p.mu.Unlock()
			})}, turns...),
			Catalog: tool.NewCatalog(),
			Policy:  permpolicy.NewPolicy(nil, nil),
			Model:   model,
		})
		return server.SessionEngineResult{
			Engine: eng, ProviderID: provider, ModelID: model,
			ReasoningEffort: sel.ReasoningEffort, RequestedReasoningEffort: sel.ReasoningEffort,
			BuiltForMode: mode, Close: func() error { return nil },
		}, nil
	}
}

func (p *modelSwitchProbe) built() []server.ProviderSelector {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]server.ProviderSelector(nil), p.selectors...)
}

func (p *modelSwitchProbe) lastRequest(t *testing.T) port.LLMRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		t.Fatal("the provider received no request")
	}
	return p.requests[len(p.requests)-1]
}

func modelSwitchService(t *testing.T, store port.SessionStore, probe *modelSwitchProbe) *server.Service {
	t.Helper()
	return modelSwitchServiceWith(t, store, probe)
}

// modelSwitchServiceWith is modelSwitchService with tune applied to the Config
// before the Service is built, for the tests that need ownership, a lease, a
// different factory or another default model.
func modelSwitchServiceWith(t *testing.T, store port.SessionStore, probe *modelSwitchProbe, tune ...func(*server.Config)) *server.Service {
	t.Helper()
	cfg := server.Config{
		Engine:        agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("SHARED"), mockllm.TextTurn("SHARED")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "shared-model"}),
		Store:         store,
		DefaultLimits: session.Limits{MaxTurns: 5},
		Now:           func() time.Time { return time.Unix(0, 0) },
		SessionEngine: probe.factory(),
		DefaultResolvedModel: server.ResolvedModel{
			ProviderID: "openai", ModelID: "shared-model",
		},
	}
	for _, f := range tune {
		f(&cfg)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetModels([]*mecatlv1.ModelInfo{
		{Id: "gpt-5", ProviderId: "openai"},
		{Id: "gpt-5-mini", ProviderId: "openai"},
		{Id: "claude-opus", ProviderId: "anthropic"},
	})
	t.Cleanup(svc.Close)
	return svc
}

// persistedTurn drives one prompt to its result, persists the session as the
// wire relay does at run end, and deregisters the run.
func persistedTurn(t *testing.T, svc *server.Service, id session.SessionID, text string) string {
	t.Helper()
	run := mustStart(t, svc, id, text)
	got := drainServerRun(run)
	svc.Persist(context.Background(), id)
	svc.FinishRun(id, run)
	return got
}

func strp(s string) *string { return &s }

func mustLoad(t *testing.T, svc *server.Service, id session.SessionID) *session.Session {
	t.Helper()
	sess, err := svc.GetSession(context.Background(), id)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return sess
}

// TestSetModelSwitchesModelInPlace proves acceptance criterion 1 and 3: an
// idle same-provider model switch keeps the session id, incarnation, history,
// counters, usage and owner; the next prompt reaches the provider on the new
// model with the earlier history; and the resolved model reports the new one.
func TestSetModelSwitchesModelInPlace(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	svc := modelSwitchService(t, memstore.New(), probe)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	if got := persistedTurn(t, svc, sess.ID, "turn one"); got != "reply-gpt-5/" {
		t.Fatalf("turn-1 reply = %q, want reply-gpt-5/", got)
	}
	before := mustLoad(t, svc, sess.ID)
	if before.UsageFor(session.UsageKindMain) == (session.Usage{}) {
		t.Fatal("precondition: the first turn recorded no usage, so the check below proves nothing")
	}
	historyBefore := session.CloneMessages(before.Conversation.Messages)

	switched, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ProviderID: strp("openai"), ModelID: strp("gpt-5-mini")})
	if err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if switched.ID != sess.ID || switched.Incarnation() != before.Incarnation() {
		t.Fatalf("switched session = %s/%s, want the same id and incarnation %s/%s", switched.ID, switched.Incarnation(), sess.ID, before.Incarnation())
	}
	if rm := svc.ResolvedModel(sess.ID); rm.ProviderID != "openai" || rm.ModelID != "gpt-5-mini" {
		t.Fatalf("ResolvedModel = %s/%s, want openai/gpt-5-mini", rm.ProviderID, rm.ModelID)
	}

	after := mustLoad(t, svc, sess.ID)
	if after.ModelID != "gpt-5-mini" || after.ProviderID != "openai" {
		t.Fatalf("persisted selector = %s/%s, want openai/gpt-5-mini", after.ProviderID, after.ModelID)
	}
	if after.Counters != before.Counters || after.UsageFor(session.UsageKindMain) != before.UsageFor(session.UsageKindMain) {
		t.Fatalf("counters/usage changed by the switch: %+v/%+v -> %+v/%+v", before.Counters, before.UsageFor(session.UsageKindMain), after.Counters, after.UsageFor(session.UsageKindMain))
	}
	if !reflect.DeepEqual(after.Owner, before.Owner) || after.Incarnation() != before.Incarnation() || !reflect.DeepEqual(after.Conversation.Messages, historyBefore) {
		t.Fatal("owner, incarnation or history changed by the switch")
	}

	if got := persistedTurn(t, svc, sess.ID, "turn two"); got != "reply-gpt-5-mini/" {
		t.Fatalf("turn-2 reply = %q, want reply-gpt-5-mini/", got)
	}
	req := probe.lastRequest(t)
	if req.Model != "gpt-5-mini" {
		t.Fatalf("provider asked for model %q, want gpt-5-mini", req.Model)
	}
	if len(req.Messages) <= len(historyBefore) || !reflect.DeepEqual(req.Messages[:len(historyBefore)], historyBefore) {
		t.Fatalf("turn-2 request did not carry the earlier history: %d messages, history was %d", len(req.Messages), len(historyBefore))
	}
	listed, err := svc.ListSessions(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListSessions = %d rows, err %v, want exactly the one session", len(listed), err)
	}
}

// TestSetModelSwitchesEffortInPlace proves acceptance criterion 2, and that an
// effort-only switch leaves the model alone.
func TestSetModelSwitchesEffortInPlace(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	svc := modelSwitchService(t, memstore.New(), probe)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	_ = persistedTurn(t, svc, sess.ID, "turn one")
	incarnation := mustLoad(t, svc, sess.ID).Incarnation()

	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("high")}); err != nil {
		t.Fatalf("SetModel(effort): %v", err)
	}
	if rm := svc.ResolvedModel(sess.ID); rm.ModelID != "gpt-5" || rm.RequestedReasoningEffort != "high" || rm.ReasoningEffort != "high" {
		t.Fatalf("ResolvedModel = %+v, want gpt-5 at high", rm)
	}
	if got := persistedTurn(t, svc, sess.ID, "turn two"); got != "reply-gpt-5/high" {
		t.Fatalf("turn-2 reply = %q, want reply-gpt-5/high", got)
	}
	got := mustLoad(t, svc, sess.ID)
	if got.ReasoningEffort != "high" || got.ModelID != "gpt-5" || got.Incarnation() != incarnation {
		t.Fatalf("persisted = %q/%q incarnation %s", got.ModelID, got.ReasoningEffort, got.Incarnation())
	}

	// "" clears the effort back to unset.
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("")}); err != nil {
		t.Fatalf("SetModel(clear effort): %v", err)
	}
	if got := persistedTurn(t, svc, sess.ID, "turn three"); got != "reply-gpt-5/" {
		t.Fatalf("turn-3 reply = %q, want reply-gpt-5/", got)
	}
}

// TestSetModelOnDefaultProviderSession covers a session with no selector: the
// switch pins the server's default provider, so the stored pair is unambiguous,
// and a different provider is still refused.
func TestSetModelOnDefaultProviderSession(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	svc := modelSwitchService(t, memstore.New(), probe)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ProviderID: strp("anthropic"), ModelID: strp("claude-opus")}); !errors.Is(err, server.ErrInvalidArgument) {
		t.Fatalf("provider change = %v, want ErrInvalidArgument", err)
	}
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	got := mustLoad(t, svc, sess.ID)
	if got.ProviderID != "openai" || got.ModelID != "gpt-5-mini" {
		t.Fatalf("persisted = %q/%q, want openai/gpt-5-mini", got.ProviderID, got.ModelID)
	}
	if reply := persistedTurn(t, svc, sess.ID, "go"); reply != "reply-gpt-5-mini/" {
		t.Fatalf("reply = %q, want reply-gpt-5-mini/", reply)
	}
}

// TestSetModelRefusalsSaveNothing proves acceptance criterion 4 for the
// refusals reachable through the public API: a different provider, an unknown
// model, a request that names neither field, and a factory that cannot build
// the new engine. Each leaves the stored session and the registered engine as
// they were and never builds one the session keeps.
func TestSetModelRefusalsSaveNothing(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{failModel: "gpt-5-broken"}
	store := memstore.New()
	svc := modelSwitchService(t, store, probe)
	svc.SetModels([]*mecatlv1.ModelInfo{
		{Id: "gpt-5", ProviderId: "openai"}, {Id: "gpt-5-broken", ProviderId: "openai"}, {Id: "claude-opus", ProviderId: "anthropic"},
	})
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	_ = persistedTurn(t, svc, sess.ID, "turn one")
	builtBefore := len(probe.built())
	snapshotBefore := mustLoad(t, svc, sess.ID)

	for name, tc := range map[string]struct {
		change server.ModelSwitch
		want   error
	}{
		"different provider":        {server.ModelSwitch{ProviderID: strp("anthropic"), ModelID: strp("claude-opus")}, server.ErrInvalidArgument},
		"unknown model":             {server.ModelSwitch{ModelID: strp("gpt-9")}, server.ErrInvalidArgument},
		"whitespace model":          {server.ModelSwitch{ModelID: strp("   ")}, server.ErrInvalidArgument},
		"provider with reset model": {server.ModelSwitch{ProviderID: strp("openai"), ModelID: strp("")}, server.ErrInvalidArgument},
		"neither field":             {server.ModelSwitch{ProviderID: strp("openai")}, server.ErrInvalidArgument},
		"factory failure":           {server.ModelSwitch{ModelID: strp("gpt-5-broken")}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.SetModel(ctx, sess.ID, tc.change)
			if err == nil {
				t.Fatal("SetModel succeeded, want a refusal")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("SetModel = %v, want %v", err, tc.want)
			}
			got := mustLoad(t, svc, sess.ID)
			if got.ProviderID != snapshotBefore.ProviderID || got.ModelID != snapshotBefore.ModelID || got.ReasoningEffort != snapshotBefore.ReasoningEffort {
				t.Fatalf("a refused switch saved %s/%s/%s", got.ProviderID, got.ModelID, got.ReasoningEffort)
			}
			if rm := svc.ResolvedModel(sess.ID); rm.ModelID != "gpt-5" {
				t.Fatalf("a refused switch changed the registered engine to %q", rm.ModelID)
			}
		})
	}
	// Only the factory failure reached the factory; the other refusals build nothing.
	if built := probe.built(); len(built) != builtBefore+1 || built[len(built)-1].ModelID != "gpt-5-broken" {
		t.Fatalf("factory calls after refusals = %v, want exactly one more, for the broken model", built[builtBefore:])
	}
	if got := persistedTurn(t, svc, sess.ID, "still on the old model"); got != "reply-gpt-5/low" {
		t.Fatalf("reply after refusals = %q, want reply-gpt-5/low", got)
	}
}

// TestSetModelRefusedWhileRunning proves the running half of criterion 4: a
// switch during a turn is a FAILED_PRECONDITION that changes nothing.
func TestSetModelRefusedWhileRunning(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	entered := make(chan struct{})
	blocking := func(_ context.Context, sel server.ProviderSelector, _ []mcp.ServerConfig, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
		eng := agent.NewEngine(agent.Deps{
			LLM: mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(port.LLMRequest) {
				close(entered)
				<-release
			})}, mockllm.TextTurn("late")),
			Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: sel.ModelID,
		})
		return server.SessionEngineResult{Engine: eng, ModelID: sel.ModelID, ProviderID: "openai", BuiltForMode: mode, Close: func() error { return nil }}, nil
	}
	store := memstore.New()
	svc := modeServiceOverStore(t, store, blocking, nil)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := svc.StartRun(ctx, sess.ID, "go")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	<-entered
	_, switchErr := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")})
	close(release)
	_ = drainServerRun(run)
	svc.FinishRun(sess.ID, run)
	if !errors.Is(switchErr, server.ErrFailedPrecondition) {
		t.Fatalf("SetModel mid-turn = %v, want ErrFailedPrecondition", switchErr)
	}
	if got := mustLoad(t, svc, sess.ID); got.ModelID != "gpt-5" {
		t.Fatalf("a refused switch saved model %q", got.ModelID)
	}
}

// TestSetModelRefusedWhileAwaiting proves the awaiting half of criterion 4 for
// a stored session parked on an approval.
func TestSetModelRefusedWhileAwaiting(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := memstore.New()
	svc := modelSwitchService(t, store, probe)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	stored, err := store.Load(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := stored.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	if err := stored.RecordAssistant(session.NewAssistantMessage("hi", "", nil)); err != nil {
		t.Fatalf("RecordAssistant: %v", err)
	}
	if err := stored.PauseForApproval(session.PendingAsk{AskID: "a1", Tool: "Edit"}); err != nil {
		t.Fatalf("PauseForApproval: %v", err)
	}
	if err := store.Save(ctx, stored); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// A new Service has no live run for the parked session.
	other := modelSwitchService(t, store, &modelSwitchProbe{})
	if _, err := other.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); !errors.Is(err, server.ErrFailedPrecondition) {
		t.Fatalf("SetModel awaiting = %v, want ErrFailedPrecondition", err)
	}
	if got := mustLoad(t, other, sess.ID); got.ModelID != "gpt-5" {
		t.Fatalf("a refused switch saved model %q", got.ModelID)
	}
}

// TestSetModelSurvivesRestart proves acceptance criterion 5 for a restart: a
// new Service over the same store rehydrates the engine from the switched
// selector, not the one the session was created with.
func TestSetModelSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	first := modelSwitchService(t, store, &modelSwitchProbe{})
	sess, err := first.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	if _, err := first.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini"), ReasoningEffort: strp("high")}); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	probe := &modelSwitchProbe{}
	restarted := modelSwitchService(t, store, probe)
	if got := persistedTurn(t, restarted, sess.ID, "after restart"); got != "reply-gpt-5-mini/high" {
		t.Fatalf("post-restart reply = %q, want reply-gpt-5-mini/high", got)
	}
	if built := probe.built(); len(built) != 1 || built[0] != (server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"}) {
		t.Fatalf("rehydration built %v, want exactly the switched selector", built)
	}
	if req := probe.lastRequest(t); req.Model != "gpt-5-mini" {
		t.Fatalf("provider asked for %q after restart, want gpt-5-mini", req.Model)
	}
}

// TestSetModelReplicaWithStaleEngineRebuilds proves the run-entry stale check
// that criterion 5 needs after a lease takeover: a process that still holds an
// engine for the session's old selector must rebuild it when the stored
// selector has since changed, rather than run the old model.
func TestSetModelReplicaWithStaleEngineRebuilds(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	replicaProbe := &modelSwitchProbe{}
	replica := modelSwitchService(t, store, replicaProbe)
	owner := modelSwitchService(t, store, &modelSwitchProbe{})
	sess, err := replica.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	_ = persistedTurn(t, replica, sess.ID, "turn one")

	// Another process switches the model in the shared store.
	if _, err := owner.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel on the other process: %v", err)
	}

	if got := persistedTurn(t, replica, sess.ID, "turn two"); got != "reply-gpt-5-mini/" {
		t.Fatalf("stale replica replied %q, want reply-gpt-5-mini/ (rebuilt for the stored selector)", got)
	}
	if req := replicaProbe.lastRequest(t); req.Model != "gpt-5-mini" {
		t.Fatalf("stale replica asked the provider for %q, want gpt-5-mini", req.Model)
	}
}

// TestSetModelResetsToServerDefaultInPlace proves that ModelID == "" clears an
// explicit same-provider (provider_id, model_id) override back to the server's
// configured default on the same session, and that a cross-provider reset is
// refused with ErrInvalidArgument directing the caller to ForkSession.
func TestSetModelResetsToServerDefaultInPlace(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := memstore.New()
	svc := modelSwitchService(t, store, probe)

	// Same-provider session: openai/gpt-5-mini -> reset back to server default (openai/shared-model).
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	incarnation := sess.Incarnation()
	if got := persistedTurn(t, svc, sess.ID, "turn one"); got != "reply-gpt-5-mini/high" {
		t.Fatalf("turn-1 reply = %q, want reply-gpt-5-mini/high", got)
	}

	// Reset model only: clears ProviderID and ModelID to "", keeps ReasoningEffort ("high").
	switched, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("")})
	if err != nil {
		t.Fatalf("SetModel(reset model): %v", err)
	}
	if switched.ID != sess.ID || switched.Incarnation() != incarnation {
		t.Fatalf("reset changed identity: %s/%s -> %s/%s", sess.ID, incarnation, switched.ID, switched.Incarnation())
	}
	stored := mustLoad(t, svc, sess.ID)
	if stored.ProviderID != "" || stored.ModelID != "" || stored.ReasoningEffort != "high" {
		t.Fatalf("stored after model reset = %q/%q/%q, want //high", stored.ProviderID, stored.ModelID, stored.ReasoningEffort)
	}
	if got := persistedTurn(t, svc, sess.ID, "turn two"); got != "reply-shared-model/high" {
		t.Fatalf("turn-2 reply = %q, want reply-shared-model/high", got)
	}

	// Reset both model and effort together: clears effort to "" as well.
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp(""), ReasoningEffort: strp("")}); err != nil {
		t.Fatalf("SetModel(reset model+effort): %v", err)
	}
	stored = mustLoad(t, svc, sess.ID)
	if stored.ProviderID != "" || stored.ModelID != "" || stored.ReasoningEffort != "" {
		t.Fatalf("stored after full reset = %q/%q/%q, want empty", stored.ProviderID, stored.ModelID, stored.ReasoningEffort)
	}
	if got := persistedTurn(t, svc, sess.ID, "turn three"); got != "reply-shared-model/" {
		t.Fatalf("turn-3 reply = %q, want reply-shared-model/", got)
	}

	// Idempotent reset on already-default session builds nothing new.
	builtBefore := len(probe.built())
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("")}); err != nil {
		t.Fatalf("idempotent SetModel(reset): %v", err)
	}
	if len(probe.built()) != builtBefore {
		t.Fatalf("idempotent reset built %d extra engines, want 0", len(probe.built())-builtBefore)
	}

	// Cross-provider session (anthropic, while default is openai) must be refused.
	other, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "anthropic", ModelID: "claude-opus"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider(anthropic): %v", err)
	}
	if _, err := svc.SetModel(ctx, other.ID, server.ModelSwitch{ModelID: strp("")}); !errors.Is(err, server.ErrInvalidArgument) {
		t.Fatalf("cross-provider SetModel(reset) = %v, want ErrInvalidArgument", err)
	}
	still := mustLoad(t, svc, other.ID)
	if still.ProviderID != "anthropic" || still.ModelID != "claude-opus" {
		t.Fatalf("refused cross-provider reset mutated session: %q/%q", still.ProviderID, still.ModelID)
	}
}
