package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// newEnvTestService builds a minimal Service for exact placement-reattachment tests.
// It returns the service, backing store, and a factory-call counter so tests can
// distinguish environment reattachment from per-session engine reconstruction.
func newEnvTestService(t *testing.T, resolver func(context.Context, session.EnvironmentRef) (tool.Environment, error)) (*server.Service, port.SessionStore, *int32) {
	t.Helper()
	return newEnvTestServiceWithLLM(t, resolver, mockllm.New(mockllm.TextTurn("ok")), nil)
}

// newEnvTestServiceWithLLM is the tools-bearing variant: it registers the given
// tools on the shared engine's catalog and scripts the LLM. Used by tests that
// must prove a tool actually executes against the RESOLVED Environment's
// Workspace/runner (not just that StartRun returns).
func newEnvTestServiceWithLLM(t *testing.T, resolver func(context.Context, session.EnvironmentRef) (tool.Environment, error), llm *mockllm.Provider, tl []tool.Tool) (*server.Service, port.SessionStore, *int32) {
	t.Helper()
	var factoryCalls int32
	cat := tool.NewCatalog()
	for _, tli := range tl {
		cat.MustRegister(tli)
	}
	shared := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: cat,
		Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:   "test-model",
	})
	store := memstore.New()
	svc, err := newPlacementTestService(server.Config{
		Engine: shared,
		Store:  store,

		DefaultLimits:     session.Limits{MaxTurns: 5},
		Now:               func() time.Time { return time.Unix(0, 0) },
		PlacementProvider: resolverPlacementProvider{resolve: resolver},
		PlacementScope:    "test",
		SessionEngine: func(context.Context, server.ProviderSelector, []server.MCPServerSpec, server.SessionProfile, string, session.PermissionMode) (server.SessionEngineResult, error) {
			factoryCalls++
			return server.SessionEngineResult{Engine: shared}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, store, &factoryCalls
}

// TestEnvironmentResolverDoesNotRebuildSessionEngine proves a default-placement
// session can use the shared engine even though run entry still exactly reattaches
// its persisted local EnvironmentRef. The provider-specific remote callback stays
// inert for a local ref.
func TestEnvironmentResolverDoesNotRebuildSessionEngine(t *testing.T) {
	called := false
	svc, _, factoryCalls := newEnvTestService(t, func(_ context.Context, _ session.EnvironmentRef) (tool.Environment, error) {
		called = true
		return tool.Environment{}, nil
	})
	// A plain default-placement session: CreateSession binds an exact local ref,
	// so the provider-specific remote callback must not be consulted.
	sess, err := svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.EnvironmentRef.Kind != session.EnvKindLocal {
		t.Fatalf("create stamped Kind = %q, want local", sess.EnvironmentRef.Kind)
	}
	if sess.EnvironmentRef.ID != "/ws" {
		t.Fatalf("create stamped ID = %q, want opaque test placement", sess.EnvironmentRef.ID)
	}

	run, err := svc.StartRun(context.Background(), sess.ID, "go")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if got := drainServerRun(run); got != "ok" {
		t.Fatalf("run reply = %q, want ok", got)
	}
	if called {
		t.Fatal("remote placement callback was called for an exact local ref")
	}
	if *factoryCalls != 0 {
		t.Fatalf("factory called %d times, want 0 (default session must not rehydrate)", *factoryCalls)
	}

	// The create-time and run-entry EnvironmentRefs must agree exactly, proving
	// Bind and Reattach did not drift.
	loaded, lerr := svc.GetSession(context.Background(), sess.ID)
	if lerr != nil {
		t.Fatalf("GetSession: %v", lerr)
	}
	wantRef := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	if loaded.EnvironmentRef != wantRef {
		t.Fatalf("post-run EnvironmentRef = %+v, want exact bound ref %+v", loaded.EnvironmentRef, wantRef)
	}
}

// TestNoFSCreateSessionStampsNoFSRef (issue #462 phase-3 finding #3) proves
// no-FS creation binds an exact valid no-FS EnvironmentRef, snapshot storage
// round-trips it verbatim, and run entry reattaches the same identity.
func TestNoFSCreateSessionStampsNoFSRef(t *testing.T) {
	ctx := context.Background()
	perSession := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn("ok")),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, nil),
		Model:   "test-model",
	})
	store := memstore.New()
	svc, err := newPlacementTestService(server.Config{
		Engine: agent.NewEngine(agent.Deps{
			LLM:     mockllm.New(mockllm.TextTurn("shared")),
			Catalog: tool.NewCatalog(),
			Policy:  permpolicy.NewPolicy(nil, nil),
			Model:   "test-model",
		}),
		Store: store,

		DefaultLimits: session.Limits{MaxTurns: 5},
		Now:           func() time.Time { return time.Unix(0, 0) },
		SessionEngine: func(_ context.Context, _ server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, _ session.PermissionMode) (server.SessionEngineResult, error) {
			return server.SessionEngineResult{Engine: perSession, Close: func() error { return nil }}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	wantRef := session.EnvironmentRef{Kind: session.EnvKindNoFS, ID: "none", Revision: "in-tree-v1"}
	sess, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileNoFS)
	if err != nil {
		t.Fatalf("CreateSessionWithProfile: %v", err)
	}
	if sess.EnvironmentRef != wantRef {
		t.Fatalf("bound EnvironmentRef = %+v, want %+v", sess.EnvironmentRef, wantRef)
	}

	// The persisted snapshot round-trips the ref verbatim.
	loaded, lerr := svc.GetSession(ctx, sess.ID)
	if lerr != nil {
		t.Fatalf("GetSession: %v", lerr)
	}
	if loaded.EnvironmentRef != wantRef {
		t.Fatalf("persisted EnvironmentRef = %+v, want %+v", loaded.EnvironmentRef, wantRef)
	}

	// Run a turn; the rehydrated (in-process) engine + override carry the same ref.
	run, rerr := svc.StartRun(ctx, sess.ID, "go")
	if rerr != nil {
		t.Fatalf("StartRun: %v", rerr)
	}
	if got := drainServerRun(run); got != "ok" {
		t.Fatalf("run reply = %q, want ok", got)
	}

	// After the run the persisted ref is STILL the nofs ref (not overwritten).
	loaded2, lerr2 := svc.GetSession(ctx, sess.ID)
	if lerr2 != nil {
		t.Fatalf("GetSession after run: %v", lerr2)
	}
	if loaded2.EnvironmentRef != wantRef {
		t.Fatalf("post-run EnvironmentRef = %+v, want %+v", loaded2.EnvironmentRef, wantRef)
	}
}
