package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/session"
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
