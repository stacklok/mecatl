package server_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// capsFromCreate reads the canonical deployment-wide compatibility projection.
func capsFromCreate(t *testing.T, svc *server.Service) *mecatlv1.ServerCapabilities {
	t.Helper()
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.GetCompatibilityInfo(ctx, &mecatlv1.GetCompatibilityInfoRequest{})
	if err != nil {
		t.Fatalf("GetCompatibilityInfo: %v", err)
	}
	return resp.GetCapabilities()
}

// profileRecordingFactory returns a SessionEngineFactory that records the
// profile it was called with and serves a fresh per-session engine replying
// with reply.
func profileRecordingFactory(reply string, got *atomic.Value, calls *atomic.Int32) server.SessionEngineFactory {
	return func(_ context.Context, _ server.ProviderSelector, _ []server.MCPServerSpec, profile server.SessionProfile, _ string, _ session.PermissionMode) (server.SessionEngineResult, error) {
		calls.Add(1)
		got.Store(profile)
		eng := agent.NewEngine(agent.Deps{
			LLM:     mockllm.New(mockllm.TextTurn(reply)),
			Catalog: tool.NewCatalog(),
			Policy:  permpolicy.NewPolicy(nil, nil),
			Model:   "test-model",
		})
		return server.SessionEngineResult{Engine: eng, Close: func() error { return nil }}, nil
	}
}

// newMCPService builds a server.Service with a configurable SessionEngine factory,
// a shared engine that streams sharedReply, and the in-memory store/workspace.
func newMCPService(t *testing.T, sharedReply string, factory server.SessionEngineFactory) *server.Service {
	t.Helper()
	svc, _ := newMCPServiceStore(t, sharedReply, factory)
	return svc
}

// newMCPServiceStore is newMCPService that also returns the backing store, so a test
// can pre-persist a session (e.g. a completed one) for the LoadSessionWithMCP path.
func newMCPServiceStore(t *testing.T, sharedReply string, factory server.SessionEngineFactory) (*server.Service, *memstore.Store) {
	t.Helper()
	shared := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn(sharedReply)),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	store := memstore.New()
	svc, err := newPlacementTestService(server.Config{
		Engine: shared,
		Store:  store,

		DefaultLimits: session.Limits{MaxTurns: 10, MaxToolCalls: 20},
		Now:           func() time.Time { return time.Unix(0, 0) },
		SessionEngine: factory,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, store
}

// persistCompleted creates a session via the store, drives it to a completed
// terminal state, and re-persists it — so LoadSession*/LoadSessionWithMCP exercise
// the reopen-if-completed path. It returns the session id.
func persistCompleted(t *testing.T, store *memstore.Store) session.SessionID {
	t.Helper()
	sess := session.New("sess-1", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 3}, time.Unix(0, 0))
	if err := sess.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	if err := sess.Complete(); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := store.Save(context.Background(), sess); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return sess.ID
}

// finalText drains a run and returns the terminal result text.
func finalText(t *testing.T, run *agent.Run) string {
	t.Helper()
	var text string
	for ev := range run.Events() {
		if ev.Type == session.EvResult && ev.Result != nil {
			text = ev.Result.Text
		}
	}
	return text
}
