package server_test

import (
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// testMCPSpec is a test-local server.MCPServerSpec. The Service never looks
// inside a spec: it hands the specs to the engine factories, keeps a copy for
// rehydration and reads only the name. So these tests do not need the MCP
// adapter's own config type (internal/adapter/mcp.ServerConfig), only a value
// with the same name, URL and timeout a factory can read back. The tests that
// need the adapter's real client classifier are in internal/serverintegration.
type testMCPSpec struct {
	Name string
	URL  string
}

// MCPServerName implements server.MCPServerSpec.
func (s testMCPSpec) MCPServerName() string { return s.Name }

// mcpConfig reads a spec that a factory received back as the test's spec.
func mcpConfig(spec server.MCPServerSpec) testMCPSpec {
	return spec.(testMCPSpec)
}
