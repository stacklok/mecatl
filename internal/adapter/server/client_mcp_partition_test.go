package server_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/mcpapi"
)

// namedSpec is a spec that is not the MCP adapter's type: the server must work with
// any value that has a name.
type namedSpec string

func (n namedSpec) MCPServerName() string { return string(n) }

// partitionService builds a service whose client MCP wiring is under test: the
// deployment permits client MCP, partition is the hook (nil leaves it unset), and
// the per-session factory mounts only the names in mounted and counts its calls.
func partitionService(t *testing.T, partition func([]mcpapi.ClientServer) ([]server.MCPServerSpec, error), mounted []string, calls *atomic.Int32) *server.Service {
	t.Helper()
	shared := agent.NewEngine(agent.Deps{
		LLM:     mockllm.New(mockllm.TextTurn("shared")),
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(nil, permstore.New()),
		Model:   "test-model",
	})
	svc, err := newPlacementTestService(server.Config{
		Engine:             shared,
		Store:              memstore.New(),
		SharedEngineRoot:   "/ws",
		Now:                func() time.Time { return time.Unix(0, 0) },
		ClientMCPOnCreate:  true,
		ClientMCPPartition: partition,
		SessionEngine: func(context.Context, server.ProviderSelector, []server.MCPServerSpec, server.SessionProfile, string, session.PermissionMode) (server.SessionEngineResult, error) {
			calls.Add(1)
			return server.SessionEngineResult{
				Engine: agent.NewEngine(agent.Deps{
					LLM:     mockllm.New(mockllm.TextTurn("ok")),
					Catalog: tool.NewCatalog(),
					Policy:  permpolicy.NewPolicy(nil, permstore.New()),
					Model:   "test-model",
				}),
				MountedClientMCP: mounted,
				Close:            func() error { return nil },
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc
}

// With no ClientMCPPartition the deployment has no classifier, so the feature is
// closed: a non-empty list is refused as unsupported and no factory runs. An empty
// list stays a no-op.
func TestClientMCPFromWire_NilPartitionRefusesAndCallsNoFactory(t *testing.T) {
	var calls atomic.Int32
	svc := partitionService(t, nil, nil, &calls)

	_, err := svc.ClientMCPFromWire([]mcpapi.ClientServer{{Name: "notes", URL: "https://notes.example/mcp"}})
	if !errors.Is(err, server.ErrClientMCPUnsupported) {
		t.Fatalf("ClientMCPFromWire without a partition hook = %v, want ErrClientMCPUnsupported", err)
	}
	grant, err := svc.ClientMCPFromWire(nil)
	if err != nil || !grant.IsEmpty() {
		t.Fatalf("ClientMCPFromWire(nil) = %+v, %v, want an empty grant and no error", grant, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("session engine factory ran %d time(s), want 0", got)
	}
}

// The strict mount check reads each spec through MCPServerName only, so it names
// the missing servers in request order for a spec of any type.
func TestVerifyClientMCPMounted_NamesMissingServersThroughTheSpec(t *testing.T) {
	var calls atomic.Int32
	partition := func(servers []mcpapi.ClientServer) ([]server.MCPServerSpec, error) {
		specs := make([]server.MCPServerSpec, 0, len(servers))
		for _, s := range servers {
			specs = append(specs, namedSpec(s.Name))
		}
		return specs, nil
	}
	svc := partitionService(t, partition, []string{"b"}, &calls)

	grant, err := svc.ClientMCPFromWire([]mcpapi.ClientServer{
		{Name: "a", URL: "https://a.example/mcp"},
		{Name: "b", URL: "https://b.example/mcp"},
		{Name: "c", URL: "https://c.example/mcp"},
	})
	if err != nil {
		t.Fatalf("ClientMCPFromWire: %v", err)
	}
	_, err = svc.CreateSessionWithProfile(context.Background(), session.ModeDefault, session.Limits{},
		server.ProviderSelector{}, server.ProfileDefault, server.WithClientMCP(grant))
	if !errors.Is(err, server.ErrClientMCPUnreachable) {
		t.Fatalf("create with a partly mounted request = %v, want ErrClientMCPUnreachable", err)
	}
	if !strings.Contains(err.Error(), "2 of 3 requested server(s) did not connect: a, c") {
		t.Fatalf("error = %q, want it to name the missing servers a, c in request order", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("session engine factory ran %d time(s), want 1", got)
	}
}
