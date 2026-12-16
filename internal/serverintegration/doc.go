// Package serverintegration holds the session server's tests that need a
// root-module package: the real MCP broker adapter with ToolHive
// (internal/adapter/mcpbroker), the real audit sink (internal/adapter/apiaudit),
// the real in-process scheduler (internal/adapter/scheduler), the MCP adapter's
// client classifier and limits (internal/adapter/mcp), and one root package
// each for the rest (remoteenv, permconfig, microvm, telemetry, sessiondebug,
// the memory and skills tools, toolkit, the mecatui client types, and gitenv
// and procgroup for the TypeScript SDK release scripts). They live in the root
// module so that the server, which is leaving the root module, does not depend
// on it, not even from its tests. They observe the server only through its
// exported API; the server tests that read its private state stay in the
// server's directory, against contract fakes.
package serverintegration
