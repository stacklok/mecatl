package client

import (
	"context"
	"errors"
	"net"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func (s *sessionCapabilitiesServer) SetModel(_ context.Context, req *mecatlv1.SetModelRequest) (*mecatlv1.SetModelResponse, error) {
	s.setModelRequests = append(s.setModelRequests, req)
	return &mecatlv1.SetModelResponse{Session: &mecatlv1.Session{SessionId: req.GetSessionId()}}, nil
}

// TestSetModelRequestMapsAbsentAndEmptyDistinctly proves how a ModelChange
// reaches the wire: an unset field is ABSENT (the server keeps the session's
// value), a pointer to "" is PRESENT and empty (the server clears the effort),
// and an empty ProviderID or ModelID is absent, never an empty present string
// the server would refuse.
func TestSetModelRequestMapsAbsentAndEmptyDistinctly(t *testing.T) {
	high, empty := "high", ""
	for name, tc := range map[string]struct {
		change                  ModelChange
		wantProvider, wantModel *string
		wantEffort              *string
	}{
		"nil effort is absent":         {change: ModelChange{ModelID: "gpt-5-mini"}, wantModel: &[]string{"gpt-5-mini"}[0]},
		"pointer to empty is present":  {change: ModelChange{ReasoningEffort: &empty}, wantEffort: &empty},
		"pointer to a tier is present": {change: ModelChange{ReasoningEffort: &high}, wantEffort: &high},
		"empty model id is absent":     {change: ModelChange{ProviderID: "openai", ReasoningEffort: &high}, wantProvider: &[]string{"openai"}[0], wantEffort: &high},
		"empty provider id is absent":  {change: ModelChange{ModelID: "gpt-5-mini", ReasoningEffort: &empty}, wantModel: &[]string{"gpt-5-mini"}[0], wantEffort: &empty},
		"provider and model both set":  {change: ModelChange{ProviderID: "openai", ModelID: "gpt-5-mini"}, wantProvider: &[]string{"openai"}[0], wantModel: &[]string{"gpt-5-mini"}[0]},
		"reset model sends empty":      {change: ModelChange{ResetModel: true}, wantModel: &empty},
		"reset model and effort":       {change: ModelChange{ResetModel: true, ReasoningEffort: &empty}, wantModel: &empty, wantEffort: &empty},
	} {
		t.Run(name, func(t *testing.T) {
			server := &sessionCapabilitiesServer{}
			cl := newSessionCapabilitiesClient(t, server)
			if _, err := cl.SetModel(t.Context(), "sess-1", tc.change); err != nil {
				t.Fatalf("SetModel: %v", err)
			}
			if len(server.setModelRequests) != 1 {
				t.Fatalf("server saw %d requests, want 1", len(server.setModelRequests))
			}
			req := server.setModelRequests[0]
			if req.GetSessionId() != "sess-1" {
				t.Fatalf("session id = %q, want sess-1", req.GetSessionId())
			}
			for field, got := range map[string]struct{ got, want *string }{
				"provider_id":      {req.ProviderId, tc.wantProvider},
				"model_id":         {req.ModelId, tc.wantModel},
				"reasoning_effort": {req.ReasoningEffort, tc.wantEffort},
			} {
				if (got.got == nil) != (got.want == nil) || got.got != nil && *got.got != *got.want {
					t.Errorf("%s on the wire = %v, want %v (nil means absent)", field, deref(got.got), deref(got.want))
				}
			}
		})
	}
}

func deref(s *string) any {
	if s == nil {
		return "<absent>"
	}
	return *s
}

// TestIsAgentBoundRefusal recognises only the server's agent-bound refusal of
// SetModel, which the ui answers with the fork; any other refusal stays an error.
func TestIsAgentBoundRefusal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"agent-bound refusal", grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "s"`), true},
		{"unlisted model", grpcstatus.Error(codes.InvalidArgument, `model "x" is not listed`), false},
		{"unlisted model whose id mentions agent-bound", grpcstatus.Error(codes.InvalidArgument, `model "agent-bound-x" is not listed`), false},
		{"same text, other code", grpcstatus.Error(codes.FailedPrecondition, "agent-bound"), false},
		{"not a status", errors.New("agent-bound"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := IsAgentBoundRefusal(tc.err); got != tc.want {
			t.Errorf("%s: IsAgentBoundRefusal = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsProviderChangeRefusal(t *testing.T) {
	withReason := func(code codes.Code, domain, reason, msg string) error {
		st, err := grpcstatus.New(code, msg).WithDetails(&errdetails.ErrorInfo{Domain: domain, Reason: reason})
		if err != nil {
			t.Fatalf("WithDetails: %v", err)
		}
		return st.Err()
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"model_reset_requires_fork reason", withReason(codes.InvalidArgument, "mecatl.stacklok.com", "model_reset_requires_fork", "any text"), true},
		{"unstructured matching text without ErrorInfo", grpcstatus.Error(codes.InvalidArgument, `resetting to server default would change provider from "anthropic" to "openai"; a provider change needs ForkSession`), false},
		{"other reason", withReason(codes.InvalidArgument, "mecatl.stacklok.com", "invalid_argument", "reset"), false},
		{"wrong domain", withReason(codes.InvalidArgument, "other.example", "model_reset_requires_fork", "reset"), false},
		{"wrong code", withReason(codes.FailedPrecondition, "mecatl.stacklok.com", "model_reset_requires_fork", "reset"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := IsProviderChangeRefusal(tc.err); got != tc.want {
			t.Errorf("%s: IsProviderChangeRefusal = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestIsProviderChangeRefusalMatchesRealServer pins the server<->client wire
// error text contract against a real HarnessServer: a cross-provider SetModel
// reset produces an error that IsProviderChangeRefusal recognizes, while an
// ordinary different-provider SetModel does not.
func TestIsProviderChangeRefusalMatchesRealServer(t *testing.T) {
	eng := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "gpt-5",
	})
	svc, err := server.NewService(server.Config{
		Engine:               eng,
		Store:                memstore.New(),
		PlacementProvider:    modeledPlacementProvider{},
		PlacementScope:       "test-scope",
		DefaultResolvedModel: server.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"},
		SessionEngine: func(_ context.Context, sel server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
			return server.SessionEngineResult{
				Engine: eng, ProviderID: sel.ProviderID, ModelID: sel.ModelID, BuiltForMode: mode,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(gs, server.NewHarnessServer(svc))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	cl := &Client{svc: mecatlv1.NewHarnessServiceClient(conn)}

	sess, err := svc.CreateSessionWithProvider(t.Context(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{ProviderID: "anthropic", ModelID: "claude-opus"})
	if err != nil {
		t.Fatalf("CreateSessionWithProvider: %v", err)
	}
	_, resetErr := cl.SetModel(t.Context(), string(sess.ID), ModelChange{ResetModel: true})
	if !IsProviderChangeRefusal(resetErr) {
		t.Fatalf("real server cross-provider reset error = %v, want IsProviderChangeRefusal == true", resetErr)
	}
	_, otherProvErr := cl.SetModel(t.Context(), string(sess.ID), ModelChange{ProviderID: "openai", ModelID: "gpt-5"})
	if IsProviderChangeRefusal(otherProvErr) {
		t.Fatalf("ordinary different-provider error = %v, want IsProviderChangeRefusal == false", otherProvErr)
	}
}

type forkCaptureServer struct {
	mecatlv1.UnimplementedHarnessServiceServer
	lastFork *mecatlv1.ForkSessionRequest
}

func (s *forkCaptureServer) ForkSession(_ context.Context, req *mecatlv1.ForkSessionRequest) (*mecatlv1.ForkSessionResponse, error) {
	s.lastFork = req
	return &mecatlv1.ForkSessionResponse{SessionId: "fork-1"}, nil
}

func (*forkCaptureServer) GetSession(_ context.Context, req *mecatlv1.GetSessionRequest) (*mecatlv1.GetSessionResponse, error) {
	return &mecatlv1.GetSessionResponse{Session: &mecatlv1.Session{SessionId: req.GetSessionId()}}, nil
}

func (*forkCaptureServer) GetCompatibilityInfo(_ context.Context, _ *mecatlv1.GetCompatibilityInfoRequest) (*mecatlv1.GetCompatibilityInfoResponse, error) {
	return &mecatlv1.GetCompatibilityInfoResponse{ApiMajor: 2, Features: []string{SessionModelResetFeature}}, nil
}

// TestForkWithCarryoverWireMapping proves CreateSessionWithCarryover never
// implicitly sets reset flags and ForkWithCarryover maps every client.ModelChange
// combination faithfully onto ForkSessionRequest.
func TestForkWithCarryoverWireMapping(t *testing.T) {
	srv := &forkCaptureServer{}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop(); _ = lis.Close() })
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	cl := &Client{svc: mecatlv1.NewHarnessServiceClient(conn)}

	if _, _, _, err := cl.CreateSessionWithCarryover(t.Context(), ModelSelection{}, "src-1"); err != nil {
		t.Fatalf("CreateSessionWithCarryover: %v", err)
	}
	if srv.lastFork.GetResetModel() || srv.lastFork.GetResetReasoningEffort() {
		t.Fatalf("CreateSessionWithCarryover(empty) unexpectedly set reset flags: %+v", srv.lastFork)
	}

	for _, tc := range []struct {
		name           string
		change         ModelChange
		wantProvider   string
		wantModel      string
		wantEffort     string
		wantResetModel bool
		wantResetEff   bool
	}{
		{
			name:   "empty change inherits everything",
			change: ModelChange{},
		},
		{
			name:         "explicit model and effort",
			change:       ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: new("high")},
			wantProvider: "openrouter", wantModel: "anthropic/claude", wantEffort: "high",
		},
		{
			name:         "explicit model with reset effort",
			change:       ModelChange{ProviderID: "openrouter", ModelID: "anthropic/claude", ReasoningEffort: new("")},
			wantProvider: "openrouter", wantModel: "anthropic/claude", wantResetEff: true,
		},
		{
			name:           "reset model with explicit effort",
			change:         ModelChange{ResetModel: true, ReasoningEffort: new("low")},
			wantEffort:     "low",
			wantResetModel: true,
		},
		{
			name:           "reset model and reset effort",
			change:         ModelChange{ResetModel: true, ReasoningEffort: new("")},
			wantResetModel: true, wantResetEff: true,
		},
		{
			name:           "reset model preserving effort",
			change:         ModelChange{ResetModel: true},
			wantResetModel: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := cl.ForkWithCarryover(t.Context(), "src-1", tc.change); err != nil {
				t.Fatalf("ForkWithCarryover: %v", err)
			}
			got := srv.lastFork
			if got.GetSourceSessionId() != "src-1" ||
				got.GetProviderId() != tc.wantProvider ||
				got.GetModelId() != tc.wantModel ||
				got.GetReasoningEffort() != tc.wantEffort ||
				got.GetResetModel() != tc.wantResetModel ||
				got.GetResetReasoningEffort() != tc.wantResetEff {
				t.Fatalf("ForkSessionRequest = %+v, want provider=%q model=%q effort=%q resetModel=%v resetEffort=%v",
					got, tc.wantProvider, tc.wantModel, tc.wantEffort, tc.wantResetModel, tc.wantResetEff)
			}
		})
	}
}

// TestForkWithCarryoverAndSetModelResetMatchRealServer drives both
// ForkWithCarryover (cross-provider model change + reset_reasoning_effort) and
// SetModel (reset_model + explicit concrete reasoning_effort) through a real
// HarnessServer.
func TestForkWithCarryoverAndSetModelResetMatchRealServer(t *testing.T) {
	eng := agent.NewEngine(agent.Deps{
		LLM: mockllm.New(mockllm.TextTurn("ok")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "gpt-5",
	})
	svc, err := server.NewService(server.Config{
		Engine:               eng,
		Store:                memstore.New(),
		PlacementProvider:    modeledPlacementProvider{},
		PlacementScope:       "test-scope",
		DefaultResolvedModel: server.ResolvedModel{ProviderID: "openai", ModelID: "gpt-5"},
		SessionEngine: func(_ context.Context, sel server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
			providerID, modelID := sel.ProviderID, sel.ModelID
			if providerID == "" {
				providerID = "openai"
			}
			if modelID == "" {
				modelID = "gpt-5"
			}
			return server.SessionEngineResult{
				Engine: eng, ProviderID: providerID, ModelID: modelID,
				ReasoningEffort: sel.ReasoningEffort, RequestedReasoningEffort: sel.ReasoningEffort,
				BuiltForMode: mode,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(gs, server.NewHarnessServer(svc))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop(); _ = lis.Close() })

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	cl := &Client{svc: mecatlv1.NewHarnessServiceClient(conn)}

	t.Run("cross-provider ForkWithCarryover clears effort override", func(t *testing.T) {
		src, err := svc.CreateSessionWithProvider(t.Context(), session.ModeDefault, session.Limits{},
			server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "high"})
		if err != nil {
			t.Fatalf("CreateSessionWithProvider: %v", err)
		}

		targetID, _, resolved, err := cl.ForkWithCarryover(t.Context(), string(src.ID), ModelChange{
			ProviderID: "anthropic", ModelID: "claude-opus", ReasoningEffort: new(""),
		})
		if err != nil {
			t.Fatalf("ForkWithCarryover: %v", err)
		}
		if targetID == "" || targetID == string(src.ID) {
			t.Fatalf("targetID = %q (src=%q), want new successor ID", targetID, src.ID)
		}
		if resolved.ProviderID != "anthropic" || resolved.ModelID != "claude-opus" || resolved.OverrideProviderID != "anthropic" || resolved.OverrideModelID != "claude-opus" {
			t.Fatalf("resolved model = %+v, want anthropic/claude-opus override", resolved)
		}
		if resolved.OverrideReasoningEffort != "" || resolved.ReasoningEffort != "" {
			t.Fatalf("resolved effort = %+v, want cleared override and effort", resolved)
		}
	})

	t.Run("in-place SetModel resets model to server default while applying explicit effort", func(t *testing.T) {
		src, err := svc.CreateSessionWithProvider(t.Context(), session.ModeDefault, session.Limits{},
			server.ProviderSelector{ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "low"})
		if err != nil {
			t.Fatalf("CreateSessionWithProvider: %v", err)
		}

		snap, err := cl.SetModel(t.Context(), string(src.ID), ModelChange{
			ResetModel: true, ReasoningEffort: new("high"),
		})
		if err != nil {
			t.Fatalf("SetModel(ResetModel + high): %v", err)
		}
		got := snap.ResolvedModel
		if got.ProviderID != "openai" || got.ModelID != "gpt-5" || got.OverrideProviderID != "" || got.OverrideModelID != "" {
			t.Fatalf("resolved model = %+v, want server default openai/gpt-5 with empty model overrides", got)
		}
		if got.OverrideReasoningEffort != "high" || got.ReasoningEffort != "high" {
			t.Fatalf("resolved effort = %+v, want explicit high override", got)
		}
	})
}
