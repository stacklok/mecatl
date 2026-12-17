package server

// MCPServerInfo is one resolved MCP server candidate in an inventory snapshot:
// the four plain fields the ListMcpSources and ListToolHiveGroups RPCs read.
//
// It is a server-owned copy of the composition's inventory type
// (internal/adapter/mcp/source.ServerInfo) so that this package does not import
// the MCP source resolver and the ToolHive client code behind it. internal/app
// converts between the two at the boundary, and a reflection test there fails
// when a field is added to either side.
type MCPServerInfo struct {
	Name      string
	URL       string
	Transport string
	Group     string
}

// MCPSourceInfo is the inventory for one resolved MCP source: its identity, the
// servers it contributed, and any diagnostics it raised.
//
// It is a server-owned copy of internal/adapter/mcp/source.SourceInfo; see
// MCPServerInfo for why it is copied and how the copy is kept in step.
type MCPSourceInfo struct {
	// Name is the source's name, e.g. "static" or "toolhive(default)".
	Name string
	// Kind is the coarse source kind: "static" or "toolhive".
	Kind string
	// Enabled reports whether this source was active in the resolution.
	Enabled bool
	// Group is the ToolHive group (empty for the static source).
	Group string
	// Servers are the configs this source contributed (before cross-source
	// shadowing: the source's own view).
	Servers []MCPServerInfo
	// Diagnostics are this source's per-server skip reasons.
	Diagnostics []string
}
