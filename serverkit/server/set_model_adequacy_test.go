package server_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

// saveCountingStore counts the saves that reach the backing store.
type saveCountingStore struct {
	*memstore.Store
	saves atomic.Int32
}

func (s *saveCountingStore) Save(ctx context.Context, sess *session.Session) error {
	s.saves.Add(1)
	return s.Store.Save(ctx, sess)
}

// TestSetModelNoOpSwitchSavesNothing proves that a switch to the selector the
// session already stores returns the session unchanged, without building an
// engine or saving: a client that re-picks the current model must not churn the
// store or the per-session engine.
func TestSetModelNoOpSwitchSavesNothing(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := &saveCountingStore{Store: memstore.New()}
	svc := modelSwitchService(t, store, probe)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	_ = persistedTurn(t, svc, sess.ID, "turn one")
	saves, built := store.saves.Load(), len(probe.built())

	for name, change := range map[string]server.ModelSwitch{
		"same model":            {ModelID: strp("gpt-5")},
		"same effort":           {ReasoningEffort: strp("low")},
		"same pair and effort":  {ProviderID: strp("openai"), ModelID: strp("gpt-5"), ReasoningEffort: strp("low")},
		"same model and effort": {ModelID: strp("gpt-5"), ReasoningEffort: strp("low")},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := svc.SetModel(ctx, sess.ID, change)
			if err != nil {
				t.Fatalf("SetModel: %v", err)
			}
			if got.ID != sess.ID || got.ProviderID != "openai" || got.ModelID != "gpt-5" || got.ReasoningEffort != "low" {
				t.Fatalf("returned session = %s %s/%s/%s, want the unchanged openai/gpt-5/low", got.ID, got.ProviderID, got.ModelID, got.ReasoningEffort)
			}
		})
	}
	if n := store.saves.Load(); n != saves {
		t.Fatalf("no-op switches saved %d times, want 0", n-saves)
	}
	if n := len(probe.built()); n != built {
		t.Fatalf("no-op switches built %d engines, want 0", n-built)
	}
}

// TestSetModelEffortOnlyOnDefaultProviderSessionKeepsProviderUnpinned covers a
// session with no provider label: an effort-only switch changes the effort,
// does not pin the provider, and the next run builds for exactly that selector.
func TestSetModelEffortOnlyOnDefaultProviderSessionKeepsProviderUnpinned(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	svc := modelSwitchService(t, memstore.New(), probe)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.ProviderID != "" || sess.ModelID != "" {
		t.Fatalf("precondition: default session stores %q/%q, want no labels", sess.ProviderID, sess.ModelID)
	}
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("high")}); err != nil {
		t.Fatalf("SetModel(effort): %v", err)
	}
	got := mustLoad(t, svc, sess.ID)
	if got.ProviderID != "" || got.ModelID != "" || got.ReasoningEffort != "high" {
		t.Fatalf("stored selector = %q/%q/%q, want only the effort set (empty/empty/high)", got.ProviderID, got.ModelID, got.ReasoningEffort)
	}
	if reply := persistedTurn(t, svc, sess.ID, "go"); reply != "reply-shared-model/high" {
		t.Fatalf("reply = %q, want reply-shared-model/high", reply)
	}
	if built := probe.built(); built[len(built)-1] != (server.ProviderSelector{ReasoningEffort: "high"}) {
		t.Fatalf("last build = %+v, want an unpinned selector at high", built[len(built)-1])
	}
}

// TestSetModelPinnedDefaultProviderSessionSurvivesRestart proves that the
// provider pin a model switch writes on a default-provider session is what a
// restarted Service rebuilds from: the new process runs on the switched model
// of the pinned provider.
func TestSetModelPinnedDefaultProviderSessionSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	first := modelSwitchService(t, store, &modelSwitchProbe{})
	sess, err := first.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := first.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	probe := &modelSwitchProbe{}
	restarted := modelSwitchService(t, store, probe)
	if got := persistedTurn(t, restarted, sess.ID, "after restart"); got != "reply-gpt-5-mini/" {
		t.Fatalf("post-restart reply = %q, want reply-gpt-5-mini/", got)
	}
	if built := probe.built(); len(built) != 1 || built[0] != (server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"}) {
		t.Fatalf("rehydration built %v, want exactly the pinned openai/gpt-5-mini", built)
	}
	if req := probe.lastRequest(t); req.Model != "gpt-5-mini" {
		t.Fatalf("provider asked for %q after restart, want gpt-5-mini", req.Model)
	}
}

// TestSetModelRefusesModelWhenProviderCannotBeDetermined covers a session with
// no provider label on a server with no default provider: a model id would be
// ambiguous, so it is refused before anything is built or saved, while an
// effort-only switch (no model named) still applies.
func TestSetModelRefusesModelWhenProviderCannotBeDetermined(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := &saveCountingStore{Store: memstore.New()}
	svc := modelSwitchServiceWith(t, store, probe, func(cfg *server.Config) { cfg.DefaultResolvedModel = server.ResolvedModel{} })
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	saves, built := store.saves.Load(), len(probe.built())

	_, err = svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")})
	if !errors.Is(err, server.ErrInvalidArgument) || !strings.Contains(err.Error(), "cannot be determined") {
		t.Fatalf("SetModel = %v, want ErrInvalidArgument naming the undeterminable provider", err)
	}
	if got := mustLoad(t, svc, sess.ID); got.ProviderID != "" || got.ModelID != "" {
		t.Fatalf("a refused switch saved %q/%q", got.ProviderID, got.ModelID)
	}
	if store.saves.Load() != saves || len(probe.built()) != built {
		t.Fatalf("a refused switch saved %d times and built %d engines, want none", store.saves.Load()-saves, len(probe.built())-built)
	}
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("high")}); err != nil {
		t.Fatalf("effort-only SetModel on the same session = %v, want success (the positive control)", err)
	}
}

// ownedModelSwitchService is modelSwitchService with ownership enforced, so a
// session belongs to the principal that created it.
func ownedModelSwitchService(t *testing.T, store *saveCountingStore, probe *modelSwitchProbe) *server.Service {
	t.Helper()
	return modelSwitchServiceWith(t, store, probe, func(cfg *server.Config) { cfg.OwnershipEnforced = true })
}

// TestSetModelByNonOwnerIsNotFoundOverGRPCAndHTTP proves ownership comes first:
// a principal that does not own the session gets NOT_FOUND, as for an unknown
// id, on both transports, and the stored selector is unchanged and no engine is
// built. The owner's identical call succeeds on both.
func TestSetModelByNonOwnerIsNotFoundOverGRPCAndHTTP(t *testing.T) {
	ownerCtx := session.WithPrincipal(context.Background(), alice)
	probe := &modelSwitchProbe{}
	store := &saveCountingStore{Store: memstore.New()}
	svc := ownedModelSwitchService(t, store, probe)
	sess, err := svc.CreateSessionWithProvider(ownerCtx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	auth := server.NewAuthenticator(server.SecurityConfig{Validator: fakeValidator{ok: map[string]session.Principal{"alice-tok": *alice, "bob-tok": *bob}}})
	client, cleanup := dialGRPCSecure(t, svc, auth)
	defer cleanup()
	handler := auth.Middleware(server.NewHTTPHandler(svc))
	httpSet := func(tok string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+string(sess.ID)+"/model", strings.NewReader(`{"model_id":"gpt-5-mini"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	stored := func() *session.Session {
		t.Helper()
		got, err := store.Load(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return got
	}
	saves, built := store.saves.Load(), len(probe.built())

	_, err = client.SetModel(bearerCtx(context.Background(), "bob-tok"), &mecatlv1.SetModelRequest{SessionId: string(sess.ID), ModelId: strp("gpt-5-mini")})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("non-owner gRPC SetModel = %v, want NotFound", err)
	}
	if code := httpSet("bob-tok"); code != http.StatusNotFound {
		t.Fatalf("non-owner HTTP SetModel status = %d, want 404", code)
	}
	if got := stored(); got.ModelID != "gpt-5" || store.saves.Load() != saves || len(probe.built()) != built {
		t.Fatalf("a refused non-owner switch left model %q, %d saves, %d builds; want gpt-5, 0, 0", got.ModelID, store.saves.Load()-saves, len(probe.built())-built)
	}

	if _, err := client.SetModel(bearerCtx(context.Background(), "alice-tok"), &mecatlv1.SetModelRequest{SessionId: string(sess.ID), ModelId: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("owner gRPC SetModel: %v", err)
	}
	if got := stored(); got.ModelID != "gpt-5-mini" {
		t.Fatalf("owner gRPC switch stored %q, want gpt-5-mini", got.ModelID)
	}
	if code := httpSet("alice-tok"); code != http.StatusOK {
		t.Fatalf("owner HTTP SetModel status = %d, want 200", code)
	}
}

// askingSwitchService is a Service whose per-session engine asks before it
// writes, so a run parks on a permission ask until the test answers it. builds
// counts the engines the factory built.
func askingSwitchService(t *testing.T, store *saveCountingStore, builds *atomic.Int32) *server.Service {
	t.Helper()
	probe := &modelSwitchProbe{}
	return modelSwitchServiceWith(t, store, probe, func(cfg *server.Config) {
		cfg.SessionEngine = func(_ context.Context, sel server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
			builds.Add(1)
			catalog := tool.NewCatalog()
			catalog.MustRegister(&scriptTool{name: "Write", content: "wrote"})
			eng := agent.NewEngine(agent.Deps{
				LLM:     mockllm.New(mockllm.ToolCallTurn(call("w1", "Write", `{"path":"a.go"}`)), mockllm.TextTurn("done")),
				Catalog: catalog, Policy: permpolicy.NewPolicy([]governance.Rule{{Effect: governance.Ask}}, permstore.New()),
				Model: sel.ModelID, Store: store,
			})
			return server.SessionEngineResult{Engine: eng, ProviderID: "openai", ModelID: sel.ModelID, BuiltForMode: mode, Close: func() error { return nil }}, nil
		}
	})
}

// TestSetModelRefusedOnLiveRunParkedOnAsk proves the awaiting half of criterion
// 4 for a LIVE run: a run parked on a permission ask owns its session, so the
// switch is FAILED_PRECONDITION, builds no engine, and saves nothing. Once the
// ask is answered and the turn ends, the same switch succeeds.
func TestSetModelRefusedOnLiveRunParkedOnAsk(t *testing.T) {
	ctx := context.Background()
	var builds atomic.Int32
	store := &saveCountingStore{Store: memstore.New()}
	svc := askingSwitchService(t, store, &builds)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := svc.StartRun(ctx, sess.ID, "write it")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	var ask *session.PendingAsk
	for ev := range run.Events() {
		if ev.Type == session.EvPermissionAsk && ev.Ask != nil {
			ask = ev.Ask
			break
		}
	}
	if ask == nil {
		t.Fatal("precondition: the run ended without parking on a permission ask")
	}
	saves, built := store.saves.Load(), builds.Load()

	_, switchErr := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")})
	if !errors.Is(switchErr, server.ErrFailedPrecondition) {
		t.Fatalf("SetModel on a run parked on an ask = %v, want ErrFailedPrecondition", switchErr)
	}
	if store.saves.Load() != saves || builds.Load() != built {
		t.Fatalf("a refused switch saved %d times and built %d engines, want none", store.saves.Load()-saves, builds.Load()-built)
	}
	if got, err := store.Load(ctx, sess.ID); err != nil || got.ModelID != "gpt-5" {
		t.Fatalf("stored model = %v (%v), want gpt-5", got, err)
	}
	if rm := svc.ResolvedModel(sess.ID); rm.ModelID != "gpt-5" {
		t.Fatalf("a refused switch changed the registered engine to %q", rm.ModelID)
	}

	if err := run.Approve(ask.AskID, session.VerdictAllowOnce); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	_ = drainServerRun(run)
	svc.Persist(ctx, sess.ID)
	svc.FinishRun(sess.ID, run)
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel after the turn ended = %v, want success (the positive control)", err)
	}
}

// TestSetModelRefusedOnFinishedRunNotYetDeregistered covers the window between
// a run's last event and its FinishRun: the run has published an outcome and the
// session reads idle, but the relay has not persisted or deregistered it yet, so
// a switch is still refused as FAILED_PRECONDITION, builds nothing, and saves
// nothing. After FinishRun it succeeds.
func TestSetModelRefusedOnFinishedRunNotYetDeregistered(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := &saveCountingStore{Store: memstore.New()}
	svc := modelSwitchService(t, store, probe)
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run := mustStart(t, svc, sess.ID, "go")
	_ = drainServerRun(run)
	if run.Outcome() == agent.RunOutcomeUnknown {
		t.Fatal("precondition: the drained run has published no outcome")
	}
	saves, built := store.saves.Load(), len(probe.built())

	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); !errors.Is(err, server.ErrFailedPrecondition) {
		t.Fatalf("SetModel on a finished but registered run = %v, want ErrFailedPrecondition", err)
	}
	if store.saves.Load() != saves || len(probe.built()) != built {
		t.Fatalf("a refused switch saved %d times and built %d engines, want none", store.saves.Load()-saves, len(probe.built())-built)
	}

	svc.Persist(ctx, sess.ID)
	svc.FinishRun(sess.ID, run)
	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("SetModel after FinishRun = %v, want success", err)
	}
}

// TestSetModelLeavesIdentityBrokerSessionUntouched proves acceptance criterion
// 3 with an identity broker wired: the switch keeps the session's broker
// session (no close, no new open, no new agent registration), owner,
// incarnation, counters and usage.
func TestSetModelLeavesIdentityBrokerSessionUntouched(t *testing.T) {
	ownerCtx := aliceContext(t)
	probe := &modelSwitchProbe{}
	broker := newRecordingBroker()
	store := memstore.New()
	svc := newIdentityBrokerService(t, broker, mockllm.New(), func(cfg *server.Config) {
		cfg.Store = store
		cfg.SessionEngine = probe.factory()
		cfg.OwnershipEnforced = true
		cfg.DefaultResolvedModel = server.ResolvedModel{ProviderID: "openai", ModelID: "shared-model"}
	})
	svc.SetModels([]*mecatlv1.ModelInfo{{Id: "gpt-5", ProviderId: "openai"}, {Id: "gpt-5-mini", ProviderId: "openai"}})
	sess, err := svc.CreateSessionWithProvider(ownerCtx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := svc.StartRun(ownerCtx, sess.ID, "turn one")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	_ = drainServerRun(run)
	svc.Persist(ownerCtx, sess.ID)
	svc.FinishRun(sess.ID, run)

	before, err := svc.GetSession(ownerCtx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if before.UsageFor(session.UsageKindMain) == (session.Usage{}) {
		t.Fatal("precondition: the first turn recorded no usage, so the check below proves nothing")
	}
	brokerBefore := wantBrokerSession(t, broker, before)
	opens, closes, registers := broker.openCount(), broker.closeCount(), len(broker.registerRequests())

	if _, err := svc.SetModel(ownerCtx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini"), ReasoningEffort: strp("high")}); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	after, err := svc.GetSession(ownerCtx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession after: %v", err)
	}
	if after.ModelID != "gpt-5-mini" {
		t.Fatalf("precondition: the switch did not apply, model = %q", after.ModelID)
	}
	if after.Incarnation() != before.Incarnation() || *after.Owner != *before.Owner ||
		after.Counters != before.Counters || after.UsageFor(session.UsageKindMain) != before.UsageFor(session.UsageKindMain) {
		t.Fatalf("incarnation/owner/counters/usage changed by the switch: %s/%+v/%+v/%+v -> %s/%+v/%+v/%+v",
			before.Incarnation(), *before.Owner, before.Counters, before.UsageFor(session.UsageKindMain),
			after.Incarnation(), *after.Owner, after.Counters, after.UsageFor(session.UsageKindMain))
	}
	if got := wantBrokerSession(t, broker, after); got != brokerBefore {
		t.Fatalf("broker session = %+v, want the unchanged %+v", got, brokerBefore)
	}
	if n := broker.openCount() - opens; n != 0 {
		t.Fatalf("the switch opened %d broker sessions, want 0", n)
	}
	if n := broker.closeCount() - closes; n != 0 {
		t.Fatalf("the switch closed %d broker sessions, want 0", n)
	}
	if n := len(broker.registerRequests()) - registers; n != 0 {
		t.Fatalf("the switch registered %d agents, want 0", n)
	}
}

// leaseReplica is one replica of a lease-sharing cluster: its own Service over
// the shared store, lease and clock, with a probe that records what it built.
func leaseReplica(t *testing.T, store *memstore.Store, lease *memlease.Lease, clock *crashOwnershipClock, owner string, probe *modelSwitchProbe) *server.Service {
	t.Helper()
	return modelSwitchServiceWith(t, store, probe, func(cfg *server.Config) {
		cfg.Now = clock.Now
		cfg.SessionLease = lease
		cfg.LeaseOwner = owner
		cfg.LeaseTTL = crashOwnershipTTL
		// Renewal never fires inside the test, so a replica that stops being
		// driven is a replica that stopped renewing.
		cfg.LeaseRenewInterval = time.Hour
	})
}

// TestSetModelSurvivesLeaseTakeover proves acceptance criterion 5 with a real
// lease: replica A switches the model and then stops renewing; replica B is
// refused until the lease TTL has passed on the shared fake clock, then takes
// the lease and its next run uses the model A stored, not the one the session
// was created with.
func TestSetModelSurvivesLeaseTakeover(t *testing.T) {
	ctx := context.Background()
	clock := &crashOwnershipClock{now: time.Unix(1_700_000_000, 0)}
	lease := memlease.New(clock, crashOwnershipTTL)
	store := memstore.New()
	probeA, probeB := &modelSwitchProbe{}, &modelSwitchProbe{}
	a := leaseReplica(t, store, lease, clock, "replica-a", probeA)
	b := leaseReplica(t, store, lease, clock, "replica-b", probeB)

	sess, err := a.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	if got := persistedTurn(t, a, sess.ID, "turn one"); got != "reply-gpt-5/" {
		t.Fatalf("replica A turn-1 reply = %q, want reply-gpt-5/", got)
	}
	if _, err := a.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5-mini")}); err != nil {
		t.Fatalf("replica A SetModel: %v", err)
	}

	// Replica A holds the lease: B is refused, which makes the fixture real.
	if _, err := b.StartRun(ctx, sess.ID, "too early"); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("replica B before the TTL = %v, want ErrSessionLeasedElsewhere", err)
	}
	if _, err := b.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5")}); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("replica B SetModel before the TTL = %v, want ErrSessionLeasedElsewhere", err)
	}
	if built := probeB.built(); len(built) != 0 {
		t.Fatalf("replica B built %v before taking the lease, want nothing", built)
	}

	// A is never driven again, so it never renews; the TTL passes.
	clock.advance(2 * crashOwnershipTTL)
	if got := persistedTurn(t, b, sess.ID, "turn two"); got != "reply-gpt-5-mini/" {
		t.Fatalf("replica B reply after takeover = %q, want reply-gpt-5-mini/", got)
	}
	if req := probeB.lastRequest(t); req.Model != "gpt-5-mini" {
		t.Fatalf("replica B asked the provider for %q, want gpt-5-mini", req.Model)
	}
	if built := probeB.built(); len(built) != 1 || built[0] != (server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"}) {
		t.Fatalf("replica B built %v, want exactly the switched selector", built)
	}
}

// crashOwnershipTTL and crashOwnershipClock are copies of the crash-ownership
// scenario's (internal/serverintegration/crash_ownership_scenario_test.go).
const crashOwnershipTTL = time.Minute

type crashOwnershipClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *crashOwnershipClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *crashOwnershipClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
