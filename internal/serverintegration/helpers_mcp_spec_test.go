package serverintegration

import (
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/mcpapi"
)

// mcpSpecs hands adapter configs to the server as the opaque specs it takes.
func mcpSpecs(cfgs ...mcp.ServerConfig) []server.MCPServerSpec {
	if cfgs == nil {
		return nil
	}
	specs := make([]server.MCPServerSpec, len(cfgs))
	for i, c := range cfgs {
		specs[i] = c
	}
	return specs
}

// mcpConfig reads a spec that a factory received back as the adapter's config.
func mcpConfig(spec server.MCPServerSpec) mcp.ServerConfig {
	return spec.(mcp.ServerConfig)
}

// mcpConfigs is mcpConfig over a whole list.
func mcpConfigs(specs []server.MCPServerSpec) []mcp.ServerConfig {
	if specs == nil {
		return nil
	}
	cfgs := make([]mcp.ServerConfig, len(specs))
	for i, s := range specs {
		cfgs[i] = mcpConfig(s)
	}
	return cfgs
}

// partitionClientMCP is the Config.ClientMCPPartition a host sets: the adapter's
// shared classifier, with its result handed over as opaque specs.
func partitionClientMCP(servers []mcpapi.ClientServer) ([]server.MCPServerSpec, error) {
	cfgs, err := mcp.PartitionClientServers(servers)
	if err != nil {
		return nil, err
	}
	return mcpSpecs(cfgs...), nil
}
