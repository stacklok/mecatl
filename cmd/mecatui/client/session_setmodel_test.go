package client

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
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
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"provider change refusal", grpcstatus.Error(codes.InvalidArgument, `resetting to server default would change provider from "anthropic" to "openai"; a provider change needs ForkSession`), true},
		{"agent-bound refusal", grpcstatus.Error(codes.InvalidArgument, `model is fixed for an agent-bound session "s"`), false},
		{"wrong code", grpcstatus.Error(codes.FailedPrecondition, "a provider change needs ForkSession"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := IsProviderChangeRefusal(tc.err); got != tc.want {
			t.Errorf("%s: IsProviderChangeRefusal = %v, want %v", tc.name, got, tc.want)
		}
	}
}
