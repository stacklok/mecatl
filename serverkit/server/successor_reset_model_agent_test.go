package server

import (
	"testing"

	"github.com/stacklok/mecatl/engine/session"
)

// An agent-bound session's definition owns its model, so reset_model must leave
// the inherited provider and model in place; otherwise history carryover reads
// the empty provider as the server default and strips replay state although the
// successor still runs on the agent's provider.
func TestSuccessorProviderSelectorResetModelKeepsAgentBoundModel(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentName string
		wantProv  string
		wantModel string
	}{
		{name: "agent-bound keeps model", agentName: "release-reviewer", wantProv: "openai", wantModel: "gpt-x"},
		{name: "unbound resets model", wantProv: "", wantModel: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &session.Session{ProviderID: "openai", ModelID: "gpt-x", AgentDefinitionName: tc.agentName}
			got, err := successorProviderSelector(src, ForkSuccessorRequest{ResetModel: true})
			if err != nil {
				t.Fatalf("successorProviderSelector: %v", err)
			}
			if got.ProviderID != tc.wantProv || got.ModelID != tc.wantModel {
				t.Fatalf("selector = %q/%q, want %q/%q", got.ProviderID, got.ModelID, tc.wantProv, tc.wantModel)
			}
		})
	}
}
