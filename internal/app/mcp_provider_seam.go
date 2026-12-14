package app

import (
	"fmt"

	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/mcpapi"
)

// The server asks its MCP provider only for resources and prompts, through its own
// narrow interface. The adapter's Manager (and so mcp.Provider) must keep satisfying
// it: this package imports both, so the check lives here and creates no cycle.
var (
	_ server.MCPProvider = (*mcp.Manager)(nil)
	_ server.MCPProvider = mcp.Provider(nil)
)

// The server mounts client MCP servers as opaque specs. The adapter's ServerConfig
// is the only concrete spec this composition builds, and it must keep satisfying
// the interface.
var _ server.MCPServerSpec = mcp.ServerConfig{}

// clientMCPPartition is the server's Config.ClientMCPPartition: the shared
// classifier that the ACP surface also uses, with its result handed to the server
// as opaque specs. Classification errors pass through unchanged.
func clientMCPPartition(servers []mcpapi.ClientServer) ([]server.MCPServerSpec, error) {
	configs, err := mcp.PartitionClientServers(servers)
	if err != nil {
		return nil, err
	}
	if len(configs) == 0 {
		return nil, nil
	}
	specs := make([]server.MCPServerSpec, len(configs))
	for i, c := range configs {
		specs[i] = c
	}
	return specs, nil
}

// mcpServerConfigs turns the specs a session-engine factory receives back into
// the adapter's ServerConfig values. It returns a copy, and an error rather than a
// panic for a spec of any other type, so a host that wires a foreign spec into this
// factory fails the create instead of crashing the process.
func mcpServerConfigs(specs []server.MCPServerSpec) ([]mcp.ServerConfig, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	configs := make([]mcp.ServerConfig, len(specs))
	for i, spec := range specs {
		c, ok := spec.(mcp.ServerConfig)
		if !ok {
			return nil, fmt.Errorf("app: client MCP spec %d has unsupported type %T", i, spec)
		}
		configs[i] = c
	}
	return configs, nil
}
