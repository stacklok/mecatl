package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestSetModelOverGRPC drives the RPC: the response is the updated session with
// the new resolved model, and the refusals map to their documented codes.
func TestSetModelOverGRPC(t *testing.T) {
	ctx := context.Background()
	svc := modelSwitchService(t, memstore.New(), &modelSwitchProbe{})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}

	resp, err := client.SetModel(ctx, &mecatlv1.SetModelRequest{
		SessionId: string(sess.ID), ProviderId: strp("openai"), ModelId: strp("gpt-5-mini"), ReasoningEffort: strp("high"),
	})
	if err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if resp.GetSession().GetSessionId() != string(sess.ID) {
		t.Fatalf("session id = %q, want %q", resp.GetSession().GetSessionId(), sess.ID)
	}
	if rm := resp.GetSession().GetResolvedModel(); rm.GetModelId() != "gpt-5-mini" || rm.GetProviderId() != "openai" || rm.GetRequestedReasoningEffort() != "high" {
		t.Fatalf("resolved_model = %v, want openai/gpt-5-mini at high", rm)
	}

	for name, tc := range map[string]struct {
		req  *mecatlv1.SetModelRequest
		want codes.Code
	}{
		"different provider": {&mecatlv1.SetModelRequest{SessionId: string(sess.ID), ProviderId: strp("anthropic"), ModelId: strp("claude-opus")}, codes.InvalidArgument},
		"unknown model":      {&mecatlv1.SetModelRequest{SessionId: string(sess.ID), ModelId: strp("gpt-9")}, codes.InvalidArgument},
		"nothing to change":  {&mecatlv1.SetModelRequest{SessionId: string(sess.ID)}, codes.InvalidArgument},
		"unknown session":    {&mecatlv1.SetModelRequest{SessionId: "nope", ModelId: strp("gpt-5")}, codes.NotFound},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := client.SetModel(ctx, tc.req); status.Code(err) != tc.want {
				t.Fatalf("SetModel = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestSetModelOverHTTP drives POST /v1/sessions/{id}/model.
func TestSetModelOverHTTP(t *testing.T) {
	ctx := context.Background()
	svc := modelSwitchService(t, memstore.New(), &modelSwitchProbe{})
	srv := httptest.NewServer(server.NewHTTPHandler(svc))
	defer srv.Close()
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	post := func(id, body string) (int, map[string]any) {
		resp, err := http.Post(srv.URL+"/v1/sessions/"+id+"/model", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST /model: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	code, out := post(string(sess.ID), `{"model_id":"gpt-5-mini","reasoning_effort":"high"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %v", code, out)
	}
	rm, _ := out["resolved_model"].(map[string]any)
	if out["session_id"] != string(sess.ID) || rm["model_id"] != "gpt-5-mini" || rm["requested_reasoning_effort"] != "high" {
		t.Fatalf("response = %v, want the same session on gpt-5-mini at high", out)
	}
	if code, _ := post(string(sess.ID), `{"provider_id":"anthropic","model_id":"claude-opus"}`); code != http.StatusBadRequest {
		t.Fatalf("different provider status = %d, want 400", code)
	}
	if code, _ := post(string(sess.ID), `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty body status = %d, want 400", code)
	}
	if code, _ := post("nope", `{"model_id":"gpt-5"}`); code != http.StatusNotFound {
		t.Fatalf("unknown session status = %d, want 404", code)
	}
}

// TestSessionModelSwitchFeatureAdvertisedOnlyWithEngineFactory proves the
// advertisement tracks what the deployment can do: a client that does not see
// the feature forks, so a server without a per-session engine factory must not
// claim it.
func TestSessionModelSwitchFeatureAdvertisedOnlyWithEngineFactory(t *testing.T) {
	ctx := context.Background()
	with, cleanupWith := dialGRPC(t, modelSwitchService(t, memstore.New(), &modelSwitchProbe{}))
	defer cleanupWith()
	info, err := with.GetCompatibilityInfo(ctx, &mecatlv1.GetCompatibilityInfoRequest{})
	if err != nil {
		t.Fatalf("GetCompatibilityInfo: %v", err)
	}
	if !slices.Contains(info.GetFeatures(), server.FeatureSessionModelSwitch) || server.FeatureSessionModelSwitch != "session_model_switch" {
		t.Fatalf("features = %v, want session_model_switch advertised", info.GetFeatures())
	}

	without, cleanupWithout := dialGRPC(t, newService(t, mockllm.New(), allowRules()))
	defer cleanupWithout()
	info, err = without.GetCompatibilityInfo(ctx, &mecatlv1.GetCompatibilityInfoRequest{})
	if err != nil {
		t.Fatalf("GetCompatibilityInfo: %v", err)
	}
	if slices.Contains(info.GetFeatures(), server.FeatureSessionModelSwitch) {
		t.Fatalf("features = %v, session_model_switch advertised without a per-session engine factory", info.GetFeatures())
	}
}

// setModelHTTP posts body to /v1/sessions/{id}/model on a handler over svc and
// returns the status code and decoded JSON body.
func setModelHTTP(t *testing.T, svc *server.Service, id session.SessionID, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	server.NewHTTPHandler(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/"+string(id)+"/model", strings.NewReader(body)))
	var out map[string]any
	_ = json.NewDecoder(rec.Body).Decode(&out)
	return rec.Code, out
}

// TestSetModelRunningIsFailedPreconditionOnBothTransports maps the running
// refusal: FAILED_PRECONDITION over gRPC and 412 over HTTP, with the stored
// model unchanged.
func TestSetModelRunningIsFailedPreconditionOnBothTransports(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	blocking := func(_ context.Context, sel server.ProviderSelector, _ []mcp.ServerConfig, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
		eng := agent.NewEngine(agent.Deps{
			LLM: mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(port.LLMRequest) {
				once.Do(func() { close(entered) })
				<-release
			})}, mockllm.TextTurn("late")),
			Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: sel.ModelID,
		})
		return server.SessionEngineResult{Engine: eng, ModelID: sel.ModelID, ProviderID: "openai", BuiltForMode: mode, Close: func() error { return nil }}, nil
	}
	svc := modeServiceOverStore(t, memstore.New(), blocking, nil)
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	run, err := svc.StartRun(ctx, sess.ID, "go")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	<-entered
	_, grpcErr := client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: string(sess.ID), ModelId: strp("gpt-5-mini")})
	httpCode, _ := setModelHTTP(t, svc, sess.ID, `{"model_id":"gpt-5-mini"}`)
	close(release)
	_ = drainServerRun(run)
	svc.FinishRun(sess.ID, run)
	if status.Code(grpcErr) != codes.FailedPrecondition {
		t.Fatalf("gRPC SetModel mid-turn = %v, want FailedPrecondition", grpcErr)
	}
	if httpCode != http.StatusPreconditionFailed {
		t.Fatalf("HTTP SetModel mid-turn status = %d, want 412", httpCode)
	}
	if got := mustLoad(t, svc, sess.ID); got.ModelID != "gpt-5" {
		t.Fatalf("a refused switch saved model %q", got.ModelID)
	}
}

// TestSetModelEmptyEffortClearsOnBothTransports proves that reasoning_effort ""
// is a value, not an absence: it survives proto3 optional on the wire and JSON
// omitempty on a pointer, and clears the effort to unset, with neither
// model_id nor anything else in the request.
func TestSetModelEmptyEffortClearsOnBothTransports(t *testing.T) {
	ctx := context.Background()
	svc := modelSwitchService(t, memstore.New(), &modelSwitchProbe{})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "low"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	relow := func() {
		t.Helper()
		if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ReasoningEffort: strp("low")}); err != nil {
			t.Fatalf("SetModel(low): %v", err)
		}
		if got := mustLoad(t, svc, sess.ID); got.ReasoningEffort != "low" {
			t.Fatalf("precondition: effort = %q, want low", got.ReasoningEffort)
		}
	}

	relow()
	resp, err := client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: string(sess.ID), ReasoningEffort: strp("")})
	if err != nil {
		t.Fatalf("gRPC SetModel(effort \"\"): %v", err)
	}
	if got := resp.GetSession().GetResolvedModel().GetRequestedReasoningEffort(); got != "" {
		t.Fatalf("gRPC resolved requested effort = %q, want cleared", got)
	}
	if got := mustLoad(t, svc, sess.ID); got.ReasoningEffort != "" || got.ModelID != "gpt-5" {
		t.Fatalf("after the gRPC clear: effort %q model %q, want unset on gpt-5", got.ReasoningEffort, got.ModelID)
	}

	relow()
	code, out := setModelHTTP(t, svc, sess.ID, `{"reasoning_effort":""}`)
	if code != http.StatusOK {
		t.Fatalf("HTTP SetModel(effort \"\") status = %d: %v", code, out)
	}
	if got := mustLoad(t, svc, sess.ID); got.ReasoningEffort != "" || got.ModelID != "gpt-5" {
		t.Fatalf("after the HTTP clear: effort %q model %q, want unset on gpt-5", got.ReasoningEffort, got.ModelID)
	}
}

// TestSetModelAgentBoundIsInvalidArgumentOnBothTransports maps the agent-bound
// refusal: INVALID_ARGUMENT over gRPC and 400 over HTTP, with the stored
// selector unchanged and the per-session factory never asked to build.
func TestSetModelAgentBoundIsInvalidArgumentOnBothTransports(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	store := memstore.New()
	svc := modelSwitchServiceWith(t, store, probe, func(cfg *server.Config) {
		cfg.AgentDefSessionEngine = func(_ context.Context, _ server.ProviderSelector, _ server.SessionProfile, mode session.PermissionMode, _ session.Limits, name string, _ []tool.Tool) (server.SessionEngineResult, error) {
			eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "def-model"})
			return server.SessionEngineResult{
				AgentDefinitionName: name, Engine: eng, ProviderID: "openai", ModelID: "def-model", BuiltForMode: mode,
				Authority: session.Authority{Provenance: "agent-def:test", CapabilitySet: governance.CapabilitySet{Tools: []string{"Read"}}, Ceiling: &governance.CapabilitySet{Tools: []string{"Read"}}},
				Close:     func() error { return nil },
			}, nil
		}
	})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	sess, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithAgentDefinitionName("reviewer"))
	if err != nil {
		t.Fatalf("CreateSessionWithProfile: %v", err)
	}
	built := len(probe.built())

	// The agent definition owns an agent-bound session's model and effort, so
	// GetSession reports it as the resolved model and leaves override_* empty.
	snap, err := client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: string(sess.ID)})
	if err != nil {
		t.Fatalf("gRPC GetSession(agent-bound): %v", err)
	}
	if rm := snap.GetSession().GetResolvedModel(); rm.GetModelId() != "def-model" ||
		rm.GetOverrideProviderId() != "" || rm.GetOverrideModelId() != "" || rm.GetOverrideReasoningEffort() != "" {
		t.Fatalf("agent-bound resolved_model = %v, want def-model with empty override_* fields", rm)
	}

	_, grpcErr := client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: string(sess.ID), ModelId: strp("gpt-5-mini")})
	if status.Code(grpcErr) != codes.InvalidArgument {
		t.Fatalf("gRPC SetModel on an agent-bound session = %v, want InvalidArgument", grpcErr)
	}
	if code, _ := setModelHTTP(t, svc, sess.ID, `{"reasoning_effort":"high"}`); code != http.StatusBadRequest {
		t.Fatalf("HTTP SetModel on an agent-bound session status = %d, want 400", code)
	}
	if n := len(probe.built()) - built; n != 0 {
		t.Fatalf("a refused switch built %d engines, want none", n)
	}
	if got, err := store.Load(ctx, sess.ID); err != nil || got.ModelID != sess.ModelID || got.ReasoningEffort != "" {
		t.Fatalf("stored session = %+v (%v), want the selector unchanged", got, err)
	}
}

// TestSetModelResponseDescribesTheNewModel proves the SetModel response carries
// the capabilities of the model it switched to, not the old one's: on both
// transports session_capabilities.image follows the new model.
func TestSetModelResponseDescribesTheNewModel(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	svc := modelSwitchServiceWith(t, memstore.New(), probe, func(cfg *server.Config) {
		inner := probe.factory()
		cfg.SessionEngine = func(ctx context.Context, sel server.ProviderSelector, specs []mcp.ServerConfig, profile server.SessionProfile, workspace string, mode session.PermissionMode) (server.SessionEngineResult, error) {
			res, err := inner(ctx, sel, specs, profile, workspace, mode)
			res.Capabilities = port.ProviderCapabilities{Image: sel.ModelID == "gpt-5-mini"}
			return res, err
		}
	})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	snap, err := client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: string(sess.ID)})
	if err != nil || snap.GetSession().GetSessionCapabilities().GetImage() {
		t.Fatalf("precondition: gpt-5 session image capability = %v (%v), want false", snap.GetSession().GetSessionCapabilities().GetImage(), err)
	}

	resp, err := client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: string(sess.ID), ModelId: strp("gpt-5-mini")})
	if err != nil {
		t.Fatalf("gRPC SetModel: %v", err)
	}
	if !resp.GetSession().GetSessionCapabilities().GetImage() {
		t.Fatalf("gRPC session_capabilities = %v, want image true for gpt-5-mini", resp.GetSession().GetSessionCapabilities())
	}

	if _, err := svc.SetModel(ctx, sess.ID, server.ModelSwitch{ModelID: strp("gpt-5")}); err != nil {
		t.Fatalf("SetModel back: %v", err)
	}
	code, out := setModelHTTP(t, svc, sess.ID, `{"model_id":"gpt-5-mini"}`)
	caps, _ := out["session_capabilities"].(map[string]any)
	if code != http.StatusOK || caps["image"] != true {
		t.Fatalf("HTTP status %d session_capabilities = %v, want image true for gpt-5-mini", code, out["session_capabilities"])
	}
}

// TestSessionModelResetWireParity proves that session_model_reset is advertised,
// SetModel clears model_id="" over both gRPC and HTTP, and ForkSession honors
// reset_model and reset_reasoning_effort over both transports (including
// cross-provider resets and conflict refusals).
func TestSessionModelResetWireParity(t *testing.T) {
	ctx := context.Background()
	svc := modelSwitchService(t, memstore.New(), &modelSwitchProbe{})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	srv := httptest.NewServer(server.NewHTTPHandler(svc))
	defer srv.Close()

	info, err := client.GetCompatibilityInfo(ctx, &mecatlv1.GetCompatibilityInfoRequest{})
	if err != nil {
		t.Fatalf("GetCompatibilityInfo: %v", err)
	}
	if !slices.Contains(info.GetFeatures(), server.FeatureSessionModelReset) || server.FeatureSessionModelReset != "session_model_reset" {
		t.Fatalf("features = %v, want session_model_reset advertised", info.GetFeatures())
	}

	// gRPC SetModel with model_id: "" resets same-provider session to server default.
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "high"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	// Before reset, GetSession echoes the explicit stored overrides over gRPC and HTTP.
	preGRPC, err := client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: string(sess.ID)})
	if err != nil {
		t.Fatalf("gRPC GetSession(pre-reset): %v", err)
	}
	if rm := preGRPC.GetSession().GetResolvedModel(); rm.GetOverrideProviderId() != "openai" || rm.GetOverrideModelId() != "gpt-5-mini" || rm.GetOverrideReasoningEffort() != "high" {
		t.Fatalf("gRPC pre-reset overrides = (%q,%q,%q), want (openai,gpt-5-mini,high)",
			rm.GetOverrideProviderId(), rm.GetOverrideModelId(), rm.GetOverrideReasoningEffort())
	}
	resp, err := client.SetModel(ctx, &mecatlv1.SetModelRequest{
		SessionId: string(sess.ID), ModelId: strp(""), ReasoningEffort: strp(""),
	})
	if err != nil {
		t.Fatalf("gRPC SetModel(reset): %v", err)
	}
	if rm := resp.GetSession().GetResolvedModel(); rm.GetProviderId() != "openai" || rm.GetModelId() != "shared-model" || rm.GetReasoningEffort() != "" ||
		rm.GetOverrideProviderId() != "" || rm.GetOverrideModelId() != "" || rm.GetOverrideReasoningEffort() != "" {
		t.Fatalf("gRPC SetModel(reset) resolved_model = %v, want openai/shared-model with empty overrides", rm)
	}
	if got := mustLoad(t, svc, sess.ID); got.ProviderID != "" || got.ModelID != "" || got.ReasoningEffort != "" {
		t.Fatalf("gRPC SetModel(reset) stored = %q/%q/%q, want empty", got.ProviderID, got.ModelID, got.ReasoningEffort)
	}

	// HTTP SetModel with model_id: "" resets same-provider session to server default.
	sessHTTP, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "low"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider(http): %v", err)
	}
	preHTTPResp, err := http.Get(srv.URL + "/v1/sessions/" + string(sessHTTP.ID))
	if err != nil {
		t.Fatalf("HTTP GetSession(pre-reset): %v", err)
	}
	var preHTTPOut map[string]any
	_ = json.NewDecoder(preHTTPResp.Body).Decode(&preHTTPOut)
	_ = preHTTPResp.Body.Close()
	if preRM, _ := preHTTPOut["resolved_model"].(map[string]any); preRM["override_provider_id"] != "openai" || preRM["override_model_id"] != "gpt-5-mini" || preRM["override_reasoning_effort"] != "low" {
		t.Fatalf("HTTP pre-reset overrides = %v, want openai/gpt-5-mini/low", preRM)
	}
	code, out := setModelHTTP(t, svc, sessHTTP.ID, `{"model_id":"","reasoning_effort":""}`)
	if code != http.StatusOK {
		t.Fatalf("HTTP SetModel(reset) status = %d: %v", code, out)
	}
	rm, _ := out["resolved_model"].(map[string]any)
	if rm["model_id"] != "shared-model" || rm["provider_id"] != "openai" {
		t.Fatalf("HTTP SetModel(reset) resolved_model = %v, want openai/shared-model", rm)
	}
	if _, has := rm["override_provider_id"]; has {
		t.Fatalf("HTTP post-reset resolved_model should omit empty override_provider_id: %v", rm)
	}
	if _, has := rm["override_reasoning_effort"]; has {
		t.Fatalf("HTTP post-reset resolved_model should omit empty override_reasoning_effort: %v", rm)
	}

	// Cross-provider SetModel reset returns stable error code model_reset_requires_fork
	// over both gRPC (ErrorInfo) and HTTP (RFC 9457 problem code).
	cross, err := svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "anthropic", ModelID: "claude-opus", ReasoningEffort: "auto"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider(anthropic): %v", err)
	}
	crossSnap, err := client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: string(cross.ID)})
	if err != nil {
		t.Fatalf("gRPC GetSession(cross): %v", err)
	}
	if crossRM := crossSnap.GetSession().GetResolvedModel(); crossRM.GetOverrideReasoningEffort() != "auto" {
		t.Fatalf("cross explicit auto override_reasoning_effort = %q, want auto", crossRM.GetOverrideReasoningEffort())
	}
	_, crossResetErr := client.SetModel(ctx, &mecatlv1.SetModelRequest{SessionId: string(cross.ID), ModelId: strp("")})
	st, _ := status.FromError(crossResetErr)
	if st.Code() != codes.InvalidArgument {
		t.Fatalf("gRPC cross-provider reset code = %v, want InvalidArgument", st.Code())
	}
	foundReason := false
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok && ei.GetDomain() == "mecatl.stacklok.com" && ei.GetReason() == "model_reset_requires_fork" {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatalf("gRPC cross-provider reset details = %v, want ErrorInfo reason model_reset_requires_fork", st.Details())
	}
	httpCrossCode, httpCrossOut := setModelHTTP(t, svc, cross.ID, `{"model_id":""}`)
	if httpCrossCode != http.StatusBadRequest || httpCrossOut["code"] != "model_reset_requires_fork" {
		t.Fatalf("HTTP cross-provider reset = (%d, %v), want (400, code=model_reset_requires_fork)", httpCrossCode, httpCrossOut)
	}
	forkResp, err := client.ForkSession(ctx, &mecatlv1.ForkSessionRequest{
		SourceSessionId: string(cross.ID), ResetModel: true, ResetReasoningEffort: true,
	})
	if err != nil {
		t.Fatalf("gRPC ForkSession(reset): %v", err)
	}
	forked := mustLoad(t, svc, session.SessionID(forkResp.GetSessionId()))
	if forked.ProviderID != "" || forked.ModelID != "" || forked.ReasoningEffort != "" {
		t.Fatalf("gRPC ForkSession(reset) stored = %q/%q/%q, want empty", forked.ProviderID, forked.ModelID, forked.ReasoningEffort)
	}
	if _, err := client.ForkSession(ctx, &mecatlv1.ForkSessionRequest{
		SourceSessionId: string(cross.ID), ResetModel: true, ProviderId: "openai",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("gRPC ForkSession(reset_model + provider_id) = %v, want InvalidArgument", err)
	}
	if _, err := client.ForkSession(ctx, &mecatlv1.ForkSessionRequest{
		SourceSessionId: string(cross.ID), ResetReasoningEffort: true, ReasoningEffort: "high",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("gRPC ForkSession(reset_reasoning_effort + reasoning_effort) = %v, want InvalidArgument", err)
	}

	// Cross-provider ForkSession with reset_model + reset_reasoning_effort over HTTP.
	httpFork := func(body string) (int, map[string]any) {
		r, err := http.Post(srv.URL+"/v1/sessions/"+string(cross.ID)+"/fork", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST /fork: %v", err)
		}
		defer r.Body.Close()
		var dec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&dec)
		return r.StatusCode, dec
	}
	fCode, fOut := httpFork(`{"reset_model":true,"reset_reasoning_effort":true}`)
	if fCode != http.StatusCreated {
		t.Fatalf("HTTP ForkSession(reset) status = %d: %v", fCode, fOut)
	}
	httpForkID, _ := fOut["session_id"].(string)
	httpForked := mustLoad(t, svc, session.SessionID(httpForkID))
	if httpForked.ProviderID != "" || httpForked.ModelID != "" || httpForked.ReasoningEffort != "" {
		t.Fatalf("HTTP ForkSession(reset) stored = %q/%q/%q, want empty", httpForked.ProviderID, httpForked.ModelID, httpForked.ReasoningEffort)
	}
	if c, _ := httpFork(`{"reset_model":true,"model_id":"gpt-5"}`); c != http.StatusBadRequest {
		t.Fatalf("HTTP ForkSession(reset_model + model_id) status = %d, want 400", c)
	}
	if c, _ := httpFork(`{"reset_reasoning_effort":true,"reasoning_effort":"high"}`); c != http.StatusBadRequest {
		t.Fatalf("HTTP ForkSession(reset_reasoning_effort + reasoning_effort) status = %d, want 400", c)
	}

	// HTTP /clear rejects fork-only reset fields rather than silently ignoring them.
	for _, body := range []string{`{"reset_model":true}`, `{"reset_reasoning_effort":true}`} {
		r, err := http.Post(srv.URL+"/v1/sessions/"+string(cross.ID)+"/clear", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST /clear(%s): %v", body, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /clear(%s) status = %d, want 400", body, r.StatusCode)
		}
	}
}

// TestResolvedModelOmitsOverrideEffortWhenInheritedFromAliasOrSlot proves that
// when a server alias or plan slot supplies a non-empty effective/requested
// effort without an explicit per-session effort override, both gRPC and HTTP
// echo the effective effort while leaving override_reasoning_effort empty.
func TestResolvedModelOmitsOverrideEffortWhenInheritedFromAliasOrSlot(t *testing.T) {
	ctx := context.Background()
	probe := &modelSwitchProbe{}
	baseFactory := probe.factory()
	svc := modelSwitchServiceWith(t, memstore.New(), probe, func(cfg *server.Config) {
		cfg.DefaultResolvedModel = server.ResolvedModel{
			ProviderID:               "openai",
			ModelID:                  "shared-model",
			ReasoningEffort:          "medium",
			RequestedReasoningEffort: "medium",
		}
		cfg.SessionEngine = func(ctx context.Context, sel server.ProviderSelector, specs []mcp.ServerConfig, profile server.SessionProfile, root string, mode session.PermissionMode) (server.SessionEngineResult, error) {
			res, err := baseFactory(ctx, sel, specs, profile, root, mode)
			if err != nil {
				return res, err
			}
			// Simulate models.slots.plan / models.default alias effort when no
			// explicit per-session effort override was provided.
			if sel.ReasoningEffort == "" {
				res.ReasoningEffort = "xhigh"
				res.RequestedReasoningEffort = "xhigh"
			}
			return res, nil
		}
	})
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	srv := httptest.NewServer(server.NewHTTPHandler(svc))
	defer srv.Close()

	// Explicit model override with no effort override (e.g. plan slot supplies xhigh).
	sess, err := svc.CreateSessionWithProvider(ctx, session.ModePlan, session.Limits{},
		server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	grpcSnap, err := client.GetSession(ctx, &mecatlv1.GetSessionRequest{SessionId: string(sess.ID)})
	if err != nil {
		t.Fatalf("gRPC GetSession: %v", err)
	}
	rm := grpcSnap.GetSession().GetResolvedModel()
	if rm.GetReasoningEffort() != "xhigh" || rm.GetRequestedReasoningEffort() != "xhigh" {
		t.Fatalf("gRPC effective/requested effort = (%q,%q), want (xhigh,xhigh)", rm.GetReasoningEffort(), rm.GetRequestedReasoningEffort())
	}
	if rm.GetOverrideProviderId() != "openai" || rm.GetOverrideModelId() != "gpt-5-mini" || rm.GetOverrideReasoningEffort() != "" {
		t.Fatalf("gRPC overrides = (%q,%q,%q), want (openai,gpt-5-mini,\"\")",
			rm.GetOverrideProviderId(), rm.GetOverrideModelId(), rm.GetOverrideReasoningEffort())
	}

	httpResp, err := http.Get(srv.URL + "/v1/sessions/" + string(sess.ID))
	if err != nil {
		t.Fatalf("HTTP GetSession: %v", err)
	}
	defer httpResp.Body.Close()
	var httpOut map[string]any
	if err := json.NewDecoder(httpResp.Body).Decode(&httpOut); err != nil {
		t.Fatalf("decode HTTP GetSession: %v", err)
	}
	httpRM, _ := httpOut["resolved_model"].(map[string]any)
	if httpRM["reasoning_effort"] != "xhigh" || httpRM["requested_reasoning_effort"] != "xhigh" {
		t.Fatalf("HTTP effective/requested effort = %v, want xhigh/xhigh", httpRM)
	}
	if httpRM["override_provider_id"] != "openai" || httpRM["override_model_id"] != "gpt-5-mini" {
		t.Fatalf("HTTP model overrides = %v, want openai/gpt-5-mini", httpRM)
	}
	if _, has := httpRM["override_reasoning_effort"]; has {
		t.Fatalf("HTTP resolved_model should omit empty override_reasoning_effort: %v", httpRM)
	}
}
