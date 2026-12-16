// Package serverintegration holds the session server's tests that need a
// root-module implementation: the real MCP broker adapter with ToolHive
// (internal/adapter/mcpbroker) and the real audit sink
// (internal/adapter/apiaudit). They live in the root module so that the
// server, which is leaving the root module, does not depend on it, not even
// from its tests. They observe the server only through its exported API; the
// server tests that read its private state stay in the server's directory,
// against contract fakes.
package serverintegration
