package server_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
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
// closed on the wire: a create request that carries MCP servers is refused as
// unsupported before any factory runs, and mcp_servers_on_create is not advertised
// even though the deployment permits client MCP. A request without MCP servers
// still creates a session.
func TestClientMCPFromWire_NilPartitionRefusesOnTheWireAndIsNotAdvertised(t *testing.T) {
	var calls atomic.Int32
	svc := partitionService(t, nil, nil, &calls)
	client, cleanup := dialGRPC(t, svc)
	defer cleanup()

	_, err := client.CreateSession(context.Background(), &mecatlv1.CreateSessionRequest{
		McpServers: []*mecatlv1.McpServerSpec{protoMCPEntry()},
	})
	if got := status.Code(err); got != codes.Unimplemented {
		t.Fatalf("CreateSession with client MCP and no partition hook = %v (%v), want Unimplemented", got, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("session engine factory ran %d time(s) for a refused request, want 0", got)
	}

	info, err := client.GetCompatibilityInfo(context.Background(), &mecatlv1.GetCompatibilityInfoRequest{})
	if err != nil {
		t.Fatalf("GetCompatibilityInfo: %v", err)
	}
	if slices.Contains(info.GetFeatures(), server.FeatureMCPServersOnCreate) {
		t.Fatalf("features advertise %q although no classifier is wired: %v", server.FeatureMCPServersOnCreate, info.GetFeatures())
	}

	if _, err := client.CreateSession(context.Background(), &mecatlv1.CreateSessionRequest{}); err != nil {
		t.Fatalf("CreateSession without client MCP: %v", err)
	}
}

// A classifier that returns a nil spec is a host fault. The server refuses the
// request instead of panicking on the spec's name, and calls no factory.
func TestClientMCPFromWire_NilSpecFromTheClassifierIsRefusedWithoutPanic(t *testing.T) {
	var calls atomic.Int32
	partition := func([]mcpapi.ClientServer) ([]server.MCPServerSpec, error) {
		return []server.MCPServerSpec{namedSpec("a"), nil}, nil
	}
	svc := partitionService(t, partition, []string{"a"}, &calls)

	grant, err := svc.ClientMCPFromWire([]mcpapi.ClientServer{
		{Name: "a", URL: "https://a.example/mcp"},
		{Name: "b", URL: "https://b.example/mcp"},
	})
	if err == nil || !strings.Contains(err.Error(), "nil spec") {
		t.Fatalf("ClientMCPFromWire with a nil spec = %v, want a nil-spec refusal", err)
	}
	if !grant.IsEmpty() {
		t.Fatalf("grant = %+v, want empty", grant)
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
