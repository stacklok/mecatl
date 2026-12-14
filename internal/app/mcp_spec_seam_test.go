package app

import (
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/mcpapi"
)

// foreignSpec is a server spec the composition did not build.
type foreignSpec struct{}

func (foreignSpec) MCPServerName() string { return "foreign" }

// A spec that is not the adapter's ServerConfig makes the per-session factory
// return an error instead of panicking on the type assertion.
func TestSessionEngineFactoryRejectsForeignMCPSpec(t *testing.T) {
	cfg := configWithCollaborators()
	provider := mockllm.New(mockllm.TextTurn("x"))
	reg := &providerRegistry{
		entries:   map[string]providerEntry{providerMock: {id: providerMock, provider: provider, available: true}},
		defaultID: providerMock,
	}
	factory := sessionEngineFactory(cfg, reg, provider, memstore.New(), permpolicy.NewPolicy(defaultRules(), nil), hookexec.New(nil), nil, prompt.RootAssembler{}, catalogAssets{}, nil)

	specs := []server.MCPServerSpec{mcp.ServerConfig{Name: "ok", URL: "https://ok.example/mcp"}, foreignSpec{}}
	_, err := factory(context.Background(), server.ProviderSelector{}, specs, server.ProfileDefault, "", session.ModeDefault)
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("factory with a foreign spec = %v, want an unsupported type error", err)
	}
}

// The partition hook and the factory-side conversion are inverses over
// ServerConfig, and the conversion returns a copy.
func TestClientMCPPartitionRoundTrip(t *testing.T) {
	specs, err := clientMCPPartition([]mcpapi.ClientServer{{Name: "notes", URL: "https://notes.example/mcp"}})
	if err != nil {
		t.Fatalf("clientMCPPartition: %v", err)
	}
	if len(specs) != 1 || specs[0].MCPServerName() != "notes" {
		t.Fatalf("specs = %v, want one spec named notes", specs)
	}
	configs, err := mcpServerConfigs(specs)
	if err != nil {
		t.Fatalf("mcpServerConfigs: %v", err)
	}
	if len(configs) != 1 || configs[0].Name != "notes" || configs[0].URL != "https://notes.example/mcp" {
		t.Fatalf("configs = %+v, want the notes server", configs)
	}
	configs[0].Name = "changed"
	if specs[0].MCPServerName() != "notes" {
		t.Fatal("mcpServerConfigs returned a view of the specs, want a copy")
	}
	if specs, err := clientMCPPartition(nil); err != nil || specs != nil {
		t.Fatalf("clientMCPPartition(nil) = %v, %v, want nil, nil", specs, err)
	}
}
