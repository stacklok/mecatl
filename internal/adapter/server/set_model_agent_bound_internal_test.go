package server

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
)

// TestSetModelRefusesAgentBoundSession proves the agent-bound half of
// acceptance criterion 4: the model of a session bound to an agent definition
// is fixed by that definition, so a switch is an INVALID_ARGUMENT that saves
// nothing and builds nothing.
func TestSetModelRefusesAgentBoundSession(t *testing.T) {
	store := memstore.New()
	factoryCalls := 0
	svc, err := NewService(Config{
		Engine:                brokerEngineResult().Engine,
		Store:                 store,
		PlacementProvider:     brokerPlacementProvider{},
		PlacementScope:        "test",
		OwnershipEnforced:     true,
		AgentDefSessionEngine: agentDefLimitsEngine(10),
		SessionEngine: func(context.Context, ProviderSelector, []mcp.ServerConfig, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
			factoryCalls++
			return brokerEngineResult(), nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() { svc.Close() })
	alice := session.Principal{Issuer: "https://issuer.example", Subject: "alice"}
	ctx := session.WithPrincipal(context.Background(), &alice)

	sess, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, ProviderSelector{}, ProfileDefault, WithAgentDefinitionName("reviewer"))
	if err != nil {
		t.Fatalf("CreateSessionWithProfile: %v", err)
	}
	model, effort := "other-model", "high"
	for name, change := range map[string]ModelSwitch{
		"model":  {ModelID: &model},
		"effort": {ReasoningEffort: &effort},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := svc.SetModel(ctx, sess.ID, change); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("SetModel on an agent-bound session = %v, want ErrInvalidArgument", err)
			}
		})
	}
	if factoryCalls != 0 {
		t.Fatalf("session-engine factory called %d times for a refused switch, want 0", factoryCalls)
	}
	stored, err := store.Load(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if stored.ModelID != sess.ModelID || stored.ReasoningEffort != sess.ReasoningEffort {
		t.Fatalf("a refused switch saved %q/%q", stored.ModelID, stored.ReasoningEffort)
	}
}
