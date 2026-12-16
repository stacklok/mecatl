package serverintegration

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	microvmadapter "github.com/stacklok/mecatl/internal/adapter/microvm"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func TestPlacementReadinessFailurePersistsNothingAndDoesNotFallBack(t *testing.T) {
	store := memstore.New()
	readinessCalls := 0
	provider, err := microvmadapter.NewPlacementProvider("unix:///run/unused-microvmd.sock", "/host/source", "microvm-local", "test", func(context.Context) error {
		readinessCalls++
		return errors.New("readiness failed")
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := server.NewService(placementLifecycleConfig(provider, store))
	if err != nil {
		t.Fatalf("startup must not exercise readiness: %v", err)
	}
	if readinessCalls != 0 {
		t.Fatalf("startup readiness calls = %d, want 0", readinessCalls)
	}
	defer svc.Close()
	if _, err := svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{}); err == nil {
		t.Fatal("CreateSession succeeded after readiness failure")
	}
	if _, err := store.Load(context.Background(), "created"); err == nil {
		t.Fatal("failed readiness persisted a session")
	}
	if readinessCalls != 1 {
		t.Fatalf("create readiness calls = %d, want 1", readinessCalls)
	}
}

func placementLifecycleConfig(provider server.PlacementProvider, store *memstore.Store) server.Config {
	var ids atomic.Int32
	return server.Config{
		Engine: agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog()}),
		Store:  store, PlacementProvider: provider, PlacementScope: "test", SharedEngineRoot: "/host/shared",
		SessionEngine: func(_ context.Context, _ server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, _ session.PermissionMode) (server.SessionEngineResult, error) {
			return server.SessionEngineResult{Engine: agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog()})}, nil
		},
		NewID: func() session.SessionID {
			if ids.Add(1) == 1 {
				return "created"
			}
			return "created-next"
		},
	}
}
