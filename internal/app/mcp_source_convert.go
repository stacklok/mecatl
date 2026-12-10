package app

import (
	mcpsource "github.com/stacklok/mecatl/internal/adapter/mcp/source"
	serveradapter "github.com/stacklok/mecatl/internal/adapter/server"
)

// The server package owns its own copy of the MCP inventory types
// (serveradapter.MCPSourceInfo and MCPServerInfo) so that it does not import
// the MCP source resolver. These two functions are the only place the
// composition root converts between the copies. Both copy Servers and
// Diagnostics into new slices (a nil or empty list stays nil, as the clone
// helpers they replace behave), so a converted value never aliases its input and
// a cached status snapshot stays a deep copy.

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

// mcpSourcesFromServer converts the server's inventory types back to the
// resolver's.
func mcpSourcesFromServer(in []serveradapter.MCPSourceInfo) []mcpsource.SourceInfo {
	out := make([]mcpsource.SourceInfo, len(in))
	for i, info := range in {
		out[i] = mcpsource.SourceInfo{
			Name:        info.Name,
			Kind:        info.Kind,
			Enabled:     info.Enabled,
			Group:       info.Group,
			Diagnostics: append([]string(nil), info.Diagnostics...),
		}
		if len(info.Servers) > 0 {
			out[i].Servers = make([]mcpsource.ServerInfo, len(info.Servers))
		}
		for j, sv := range info.Servers {
			out[i].Servers[j] = mcpsource.ServerInfo(sv)
		}
	}
	return out
}
