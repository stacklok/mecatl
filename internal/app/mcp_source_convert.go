package app

import (
	mcpsource "github.com/stacklok/mecatl/internal/adapter/mcp/source"
	serveradapter "github.com/stacklok/mecatl/internal/adapter/server"
)

// The server package owns its own copy of the MCP inventory types
// (serveradapter.MCPSourceInfo and MCPServerInfo) so that it does not import
// the MCP source resolver. serverMCPSources is the only place the composition
// root converts from the resolver's types, and cloneServerMCPSources copies the
// server's. Both copy Servers and Diagnostics into new slices (a nil or empty
// list stays nil, as the clone helper they replace behaves), so a converted
// value never aliases its input and a cached status snapshot stays a deep copy.

// serverMCPSources converts the resolver's inventory to the server's types.
// A nil or empty input yields an empty non-nil slice, as cloneMCPInventory does.
func serverMCPSources(in []mcpsource.SourceInfo) []serveradapter.MCPSourceInfo {
	out := make([]serveradapter.MCPSourceInfo, len(in))
	for i, info := range in {
		out[i] = serveradapter.MCPSourceInfo{
			Name:        info.Name,
			Kind:        info.Kind,
			Enabled:     info.Enabled,
			Group:       info.Group,
			Diagnostics: append([]string(nil), info.Diagnostics...),
		}
		if len(info.Servers) > 0 {
			out[i].Servers = make([]serveradapter.MCPServerInfo, len(info.Servers))
		}
		for j, sv := range info.Servers {
			out[i].Servers[j] = serveradapter.MCPServerInfo(sv)
		}
	}
	return out
}

// cloneServerMCPSources deep-copies the server's inventory with the same rules:
// Servers and Diagnostics are new slices, an empty list stays nil, and a nil
// input gives an empty non-nil slice.
func cloneServerMCPSources(in []serveradapter.MCPSourceInfo) []serveradapter.MCPSourceInfo {
	out := make([]serveradapter.MCPSourceInfo, len(in))
	for i, info := range in {
		out[i] = info
		out[i].Servers = append([]serveradapter.MCPServerInfo(nil), info.Servers...)
		out[i].Diagnostics = append([]string(nil), info.Diagnostics...)
	}
	return out
}
