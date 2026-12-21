package server

// testMCPSpec is a test-local MCPServerSpec for the white-box tests. The
// Service never looks inside a spec: it hands the specs to the engine
// factories, keeps a copy for rehydration and reads only the name. So these
// tests do not need the MCP adapter's own config type
// (internal/adapter/mcp.ServerConfig). The external tests have their own copy
// in mcp_spec_test.go.
type testMCPSpec struct {
	Name string
	URL  string
}

// MCPServerName implements MCPServerSpec.
func (s testMCPSpec) MCPServerName() string { return s.Name }
