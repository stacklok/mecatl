package server

import (
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

func TestSessionSummaryProjectsProviderAndEffortMetadata(t *testing.T) {
	svc := &Service{cfg: Config{
		AppliedReasoningEffort: func(providerID, modelID, requested string) string {
			switch {
			case providerID == "openai" && modelID == "gpt-5" && requested == "xhigh":
				return "high"
			case providerID == "openai" && modelID == "gpt-5-mini":
				return ""
			default:
				return requested
			}
		},
	}}

	cases := []struct {
		name          string
		meta          port.SessionDiscoveryMeta
		wantProvider  string
		wantModel     string
		wantApplied   string
		wantRequested string
	}{
		{
			name:          "active concrete effort",
			meta:          port.SessionDiscoveryMeta{ID: "s1", ProviderID: "anthropic", ModelID: "claude-opus-4-5", ReasoningEffort: "high", State: session.StateIdle},
			wantProvider:  "anthropic",
			wantModel:     "claude-opus-4-5",
			wantApplied:   "high",
			wantRequested: "",
		},
		{
			name:          "explicit auto effort",
			meta:          port.SessionDiscoveryMeta{ID: "s2", ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "auto", State: session.StateIdle},
			wantProvider:  "openai",
			wantModel:     "gpt-5",
			wantApplied:   "auto",
			wantRequested: "",
		},
		{
			name:          "default effort with provider",
			meta:          port.SessionDiscoveryMeta{ID: "s3", ProviderID: "openai", ModelID: "gpt-5", State: session.StateIdle},
			wantProvider:  "openai",
			wantModel:     "gpt-5",
			wantApplied:   "",
			wantRequested: "",
		},
		{
			name:          "stepped down to lower tier",
			meta:          port.SessionDiscoveryMeta{ID: "s4", ProviderID: "openai", ModelID: "gpt-5", ReasoningEffort: "xhigh", State: session.StateIdle},
			wantProvider:  "openai",
			wantModel:     "gpt-5",
			wantApplied:   "high",
			wantRequested: "xhigh",
		},
		{
			name:          "stepped down to auto",
			meta:          port.SessionDiscoveryMeta{ID: "s5", ProviderID: "openai", ModelID: "gpt-5-mini", ReasoningEffort: "xhigh", State: session.StateIdle},
			wantProvider:  "openai",
			wantModel:     "gpt-5-mini",
			wantApplied:   "auto",
			wantRequested: "xhigh",
		},
		{
			name:          "legacy bare model omits provider and effort",
			meta:          port.SessionDiscoveryMeta{ID: "s6", ModelID: "legacy-gpt", State: session.StateCompleted},
			wantProvider:  "",
			wantModel:     "legacy-gpt",
			wantApplied:   "",
			wantRequested: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sum := svc.summaryFromDiscoveryMeta(tc.meta)
			pb := toProtoSessionSummary(sum)
			if pb.GetProviderId() != tc.wantProvider || pb.GetModelId() != tc.wantModel ||
				pb.GetReasoningEffort() != tc.wantApplied || pb.GetRequestedReasoningEffort() != tc.wantRequested {
				t.Fatalf("toProtoSessionSummary = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
					pb.GetProviderId(), pb.GetModelId(), pb.GetReasoningEffort(), pb.GetRequestedReasoningEffort(),
					tc.wantProvider, tc.wantModel, tc.wantApplied, tc.wantRequested)
			}
		})
	}
}
