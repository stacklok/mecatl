package serverintegration

import (
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// These helpers are copies of the server tests' helpers of the same names,
// which the server's own tests keep using. connectorServiceWithInspector is
// not: it is connectorService with the inspector set at construction, since a
// test outside the server's package cannot set it on a built Service. Where
// the server tests use brokerPlacementProvider, these tests use
// servertest.PlacementProvider, which binds the same way.

func brokerEngineResult() server.SessionEngineResult {
	return server.SessionEngineResult{Engine: agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil)}), Close: func() error { return nil }}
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
	svc, err := server.NewService(server.Config{PlacementProvider: servertest.PlacementProvider{Root: "/workspace"}, PlacementScope: "test", SharedEngineRoot: "/workspace", Engine: brokerEngineResult().Engine, Store: store, OwnershipEnforced: true, MCPConnectorInspector: inspector})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc
}
