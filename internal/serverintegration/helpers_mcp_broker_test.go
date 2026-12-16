package serverintegration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// These helpers are copies of the server tests' helpers of the same names,
// which the server's own tests keep using. connectorServiceWithInspector is
// not: it is connectorService with the inspector set at construction, since a
// test outside the server's package cannot set it on a built Service.

func brokerEngineResult() server.SessionEngineResult {
	return server.SessionEngineResult{Engine: agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil)}), Close: func() error { return nil }}
}

// brokerPlacementProvider binds every session to the same in-memory workspace;
// these tests exercise the broker attachment lifecycle, not placement itself.
type brokerPlacementProvider struct{}

func (brokerPlacementProvider) Bind(context.Context, server.PlacementBindRequest) (server.PlacementBinding, error) {
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/workspace", Revision: "in-tree-v1"}
	return server.PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/workspace"), memledger.New(), nil)}, nil
}

func (brokerPlacementProvider) Reattach(_ context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	return server.PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, memfs.NewWorkspace(req.Ref.ID), memledger.New(), nil)}, nil
}

type connectorStoreSpy struct {
	port.SessionStore
	saves int
	loads int
	fail  bool
}

func (s *connectorStoreSpy) Load(ctx context.Context, id session.SessionID) (*session.Session, error) {
	s.loads++
	return s.SessionStore.Load(ctx, id)
}

func (s *connectorStoreSpy) Save(ctx context.Context, sess *session.Session) error {
	s.saves++
	if s.fail {
		return errors.New("injected aggregate save failure")
	}
	return s.SessionStore.Save(ctx, sess)
}

func connectorOwner() *session.Principal {
	return &session.Principal{Issuer: "https://issuer.example", Subject: "owner", GrantType: session.GrantTypeUser}
}

// connectorServiceWithInspector serves one stored session, "connector-session",
// owned by owner, with inspector as Config.MCPConnectorInspector.
func connectorServiceWithInspector(t *testing.T, owner *session.Principal, inspector brokercontract.ConnectorInspector) *server.Service {
	t.Helper()
	store := memstore.New()
	sess := session.New("connector-session", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/private", Revision: "v1"}, session.Limits{}, time.Unix(1, 0))
	if err := sess.RestoreLabels(owner, session.Authority{}); err != nil {
		t.Fatal(err)
	}
	sess.ExternalBinding = "private-binding"
	if err := store.Save(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	svc, err := server.NewService(server.Config{PlacementProvider: brokerPlacementProvider{}, PlacementScope: "test", SharedEngineRoot: "/workspace", Engine: brokerEngineResult().Engine, Store: store, OwnershipEnforced: true, MCPConnectorInspector: inspector})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc
}
