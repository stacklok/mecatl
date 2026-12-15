package app

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

const switchableGatewayListing = `{"object":"list","data":[` +
	`{"id":"gw-reasoner","reasoning":{"supported_efforts":["low","medium","high"]}},` +
	`{"id":"gw-reasoner-2","reasoning":{"supported_efforts":["low","medium","high"]}}]}`

// switchedTurn runs one persisted turn on id and returns the model and effort
// the upstream provider's latest generation request carried.
func switchedTurn(t *testing.T, built *Built, upstream *effortUpstream, id session.SessionID) effortCall {
	t.Helper()
	before := len(upstream.calls())
	run, err := built.Service.StartRun(context.Background(), id, "hi")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if got := drainRun(run); got != "ok" {
		t.Fatalf("turn answered %q, want ok", got)
	}
	built.Service.Persist(context.Background(), id)
	built.Service.FinishRun(id, run)
	calls := upstream.calls()
	if len(calls) != before+1 {
		t.Fatalf("generation requests = %d, want one more than %d", len(calls), before)
	}
	return calls[len(calls)-1]
}

// TestSetModelRealFactoryCarriesNewModelAndEffort drives the REAL composition
// (Build's session-engine factory, the real provider adapters, a fake HTTP
// upstream) and proves a mid-session SetModel on the same provider changes what
// the next provider request carries: first the model id alone, then the
// reasoning effort alone, on the same session id and incarnation.
func TestSetModelRealFactoryCarriesNewModelAndEffort(t *testing.T) {
	built, upstream := effortGatewayBuild(t, "openai-responses", "gw-reasoner", switchableGatewayListing, nil)
	svc := built.Service
	ctx := context.Background()
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "gateway", ModelID: "gw-reasoner", ReasoningEffort: "low"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	incarnation := sess.Incarnation()
	if got := switchedTurn(t, built, upstream, sess.ID); got != (effortCall{model: "gw-reasoner", effort: "low"}) {
		t.Fatalf("turn 1 request = %+v, want gw-reasoner at low", got)
	}

	// Model only: the next request names the new model and keeps the effort.
	switched, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gw-reasoner-2")})
	if err != nil {
		t.Fatalf("SetModel(model): %v", err)
	}
	if switched.ID != sess.ID || switched.Incarnation() != incarnation {
		t.Fatalf("model switch changed identity: %s/%s -> %s/%s", sess.ID, incarnation, switched.ID, switched.Incarnation())
	}
	if got := switchedTurn(t, built, upstream, sess.ID); got != (effortCall{model: "gw-reasoner-2", effort: "low"}) {
		t.Fatalf("turn 2 request = %+v, want gw-reasoner-2 at low", got)
	}

	// Effort only: the next request carries the new effort on the same model.
	switched, err = svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("high")})
	if err != nil {
		t.Fatalf("SetModel(effort): %v", err)
	}
	if switched.ID != sess.ID || switched.Incarnation() != incarnation {
		t.Fatalf("effort switch changed identity: %s/%s -> %s/%s", sess.ID, incarnation, switched.ID, switched.Incarnation())
	}
	if got := switchedTurn(t, built, upstream, sess.ID); got != (effortCall{model: "gw-reasoner-2", effort: "high"}) {
		t.Fatalf("turn 3 request = %+v, want gw-reasoner-2 at high", got)
	}
	if rm := svc.ResolvedModel(sess.ID); rm.ModelID != "gw-reasoner-2" || rm.ReasoningEffort != "high" {
		t.Fatalf("ResolvedModel = %s at %s, want gw-reasoner-2 at high", rm.ModelID, rm.ReasoningEffort)
	}
}

// TestSetModelDefaultProviderSessionPinsAndSurvivesRestart drives a session
// created with no selector (so no provider label) through the REAL composition:
// a model switch pins the configured default provider, the next request carries
// the new model, and a second Build over the same store dir, which has never seen
// the switch, rebuilds the engine from the stored pair and sends the same model.
func TestSetModelDefaultProviderSessionPinsAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	storeDir, workspace := t.TempDir(), t.TempDir()
	sharedStore := func(cfg *Config) { cfg.StoreDir, cfg.Workspace = storeDir, workspace }
	built, upstream := effortGatewayBuild(t, "openai-responses", "gw-reasoner", switchableGatewayListing, sharedStore)
	sess, err := built.Service.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.ProviderID != "" || sess.ModelID != "" {
		t.Fatalf("precondition: a default session stores %q/%q, want no labels", sess.ProviderID, sess.ModelID)
	}
	if got := switchedTurn(t, built, upstream, sess.ID); got.model != "gw-reasoner" {
		t.Fatalf("turn 1 request = %+v, want the default gw-reasoner", got)
	}

	if _, err := built.Service.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gw-reasoner-2")}); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	stored, err := built.Service.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if stored.ProviderID != "gateway" || stored.ModelID != "gw-reasoner-2" {
		t.Fatalf("stored pair = %s/%s, want the pinned gateway/gw-reasoner-2", stored.ProviderID, stored.ModelID)
	}
	if got := switchedTurn(t, built, upstream, sess.ID); got.model != "gw-reasoner-2" {
		t.Fatalf("turn 2 request = %+v, want gw-reasoner-2", got)
	}

	built.Close()
	restarted, upstream2 := effortGatewayBuild(t, "openai-responses", "gw-reasoner", switchableGatewayListing, sharedStore)
	if got := switchedTurn(t, restarted, upstream2, sess.ID); got.model != "gw-reasoner-2" {
		t.Fatalf("post-restart request = %+v, want gw-reasoner-2", got)
	}
}

// TestSetModelResetRestoresDefaultAndPlanAliasEffort proves both #3208 impacts
// through the real composition:
//  1. Clearing an explicit (provider_id, model_id) pick via SetModel{ModelID: ""}
//     restores models.default's alias effort — even when the explicit pick named
//     the same model as models.default — and survives restart.
//  2. Clearing a pinned "auto" effort via SetModel{ReasoningEffort: ""} restores
//     models.slots.plan's alias effort in plan mode.
func TestSetModelResetRestoresDefaultAndPlanAliasEffort(t *testing.T) {
	ctx := context.Background()
	storeDir, workspace := t.TempDir(), t.TempDir()
	tune := func(cfg *Config) {
		cfg.StoreDir, cfg.Workspace = storeDir, workspace
		cfg.DefaultModel = "main"
		cfg.ModelAliasTargets = ModelAliases{
			"main": {ProviderID: "gateway", Model: "gw-reasoner", Effort: "medium"},
			"plan": {ProviderID: "gateway", Model: "gw-reasoner-2", Effort: "high"},
		}
		cfg.ModelSlots = map[string]string{slotPlan: "plan"}
	}
	built, upstream := effortGatewayBuild(t, "openai-responses", "gw-reasoner", switchableGatewayListing, tune)

	// (1) Explicit pick naming the same model as models.default drops default alias effort.
	sess, err := built.Service.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "gateway", ModelID: "gw-reasoner"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	if got := switchedTurn(t, built, upstream, sess.ID); got != (effortCall{model: "gw-reasoner", effort: ""}) {
		t.Fatalf("explicit pick turn = %+v, want gw-reasoner at Auto (no alias effort)", got)
	}

	// Reset model to server default in place: models.default's medium effort returns.
	if _, err := built.Service.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("")}); err != nil {
		t.Fatalf("SetModel(reset model): %v", err)
	}
	if rm := built.Service.ResolvedModel(sess.ID); rm.ModelID != "gw-reasoner" || rm.ReasoningEffort != "medium" {
		t.Fatalf("ResolvedModel after model reset = %+v, want gw-reasoner at medium", rm)
	}
	if got := switchedTurn(t, built, upstream, sess.ID); got != (effortCall{model: "gw-reasoner", effort: "medium"}) {
		t.Fatalf("post-reset turn = %+v, want gw-reasoner at medium (models.default alias effort)", got)
	}

	// (2) In plan mode, pinning "auto" overrides models.slots.plan's high effort,
	// and clearing effort to "" restores plan's high effort.
	planSess, err := built.Service.CreateSession(ctx, session.ModePlan, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession(plan): %v", err)
	}
	if got := switchedTurn(t, built, upstream, planSess.ID); got != (effortCall{model: "gw-reasoner-2", effort: "high"}) {
		t.Fatalf("plan default turn = %+v, want gw-reasoner-2 at high", got)
	}
	if _, err := built.Service.SetModel(ctx, planSess.ID, server.ModelSwitch{ReasoningEffort: strp("auto")}); err != nil {
		t.Fatalf("SetModel(auto): %v", err)
	}
	if got := switchedTurn(t, built, upstream, planSess.ID); got != (effortCall{model: "gw-reasoner-2", effort: ""}) {
		t.Fatalf("plan pinned-auto turn = %+v, want gw-reasoner-2 at Auto", got)
	}
	if _, err := built.Service.SetModel(ctx, planSess.ID, server.ModelSwitch{ReasoningEffort: strp("")}); err != nil {
		t.Fatalf("SetModel(clear effort): %v", err)
	}
	if got := switchedTurn(t, built, upstream, planSess.ID); got != (effortCall{model: "gw-reasoner-2", effort: "high"}) {
		t.Fatalf("plan cleared-effort turn = %+v, want gw-reasoner-2 at high (models.slots.plan alias effort)", got)
	}

	// Restart persistence: the reset ordinary session still runs at models.default's medium effort.
	built.Close()
	restarted, upstream2 := effortGatewayBuild(t, "openai-responses", "gw-reasoner", switchableGatewayListing, tune)
	if got := switchedTurn(t, restarted, upstream2, sess.ID); got != (effortCall{model: "gw-reasoner", effort: "medium"}) {
		t.Fatalf("post-restart reset turn = %+v, want gw-reasoner at medium", got)
	}
}

func strp(s string) *string { return &s }
