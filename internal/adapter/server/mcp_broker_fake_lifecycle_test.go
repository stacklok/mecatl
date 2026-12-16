package server_test

import (
	"context"
	"slices"
	"testing"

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

// newFakeBrokerService serves one session, "fake-broker-session", with the
// contract-level MCP broker fake wired as Config.MCPBroker, so the tests below
// check what the Service itself owns and need no connector runtime.
func newFakeBrokerService(t *testing.T, broker *servertest.MCPBroker, store *memstore.Store) *server.Service {
	t.Helper()
	engine := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil)})
	svc, err := servertest.NewPlacementTestService(server.Config{
		Engine: engine, Store: store, MCPBroker: broker,
		NewID: func() session.SessionID { return "fake-broker-session" },
		SessionEngineWithTools: func(context.Context, server.ProviderSelector, []server.MCPServerSpec, server.SessionProfile, string, session.PermissionMode, []tool.Tool, []string) (server.SessionEngineResult, error) {
			return server.SessionEngineResult{Engine: engine, Close: func() error { return nil }}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

func TestMCPBrokerFakeCreateAttachesCommitsAndPersistsTheBinding(t *testing.T) {
	broker := &servertest.MCPBroker{}
	store := memstore.New()
	svc := newFakeBrokerService(t, broker, store)

	created, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if want := []string{"attach fake-broker-session", "commit fake-broker-session"}; !slices.Equal(broker.Events(), want) {
		t.Fatalf("broker calls = %v, want %v", broker.Events(), want)
	}
	if created.ExternalBinding != "fake-binding/fake-broker-session/1" {
		t.Fatalf("binding = %q, want the first incarnation's", created.ExternalBinding)
	}
	stored, err := store.Load(t.Context(), created.ID)
	if err != nil || stored.ExternalBinding != created.ExternalBinding {
		t.Fatalf("stored binding = %q, err %v; want %q", stored.ExternalBinding, err, created.ExternalBinding)
	}
}

func TestMCPBrokerFakeCloseKeepsTheLogicalStateAndDeleteDestroysIt(t *testing.T) {
	broker := &servertest.MCPBroker{}
	svc := newFakeBrokerService(t, broker, memstore.New())
	created, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	svc.CloseSession(created.ID)
	for _, call := range broker.Events() {
		if call == "delete fake-broker-session" {
			t.Fatalf("closing the session deleted its logical broker state: %v", broker.Events())
		}
	}
	handle, outcome, err := broker.AttachSession(t.Context(), created.ID)
	if err != nil || outcome != brokercontract.AttachReattached || handle.Binding() != created.ExternalBinding {
		t.Fatalf("attach after a local close = %v, %v, binding %q; want the same incarnation reattached (%q)", outcome, err, handle.Binding(), created.ExternalBinding)
	}

	if err := svc.DeleteSession(t.Context(), created.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if !slices.Contains(broker.Events(), "delete fake-broker-session") {
		t.Fatalf("deleting the session did not delete its logical broker state: %v", broker.Events())
	}
	handle, outcome, err = broker.AttachSession(t.Context(), created.ID)
	if err != nil || outcome != brokercontract.AttachCreated || handle.Binding() == created.ExternalBinding {
		t.Fatalf("attach after a delete = %v, %v, binding %q; want a new incarnation (old %q)", outcome, err, handle.Binding(), created.ExternalBinding)
	}
}
