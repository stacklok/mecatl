package app

import (
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// The server asks its MCP provider only for resources and prompts, through its own
// narrow interface. The adapter's Manager (and so mcp.Provider) must keep satisfying
// it: this package imports both, so the check lives here and creates no cycle.
var (
	_ server.MCPProvider = (*mcp.Manager)(nil)
	_ server.MCPProvider = mcp.Provider(nil)
)
