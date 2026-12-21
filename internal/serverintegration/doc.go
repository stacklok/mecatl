// Package serverintegration holds the session server's tests that need a
// root-module package: the real MCP broker adapter with ToolHive
// (internal/adapter/mcpbroker), the real audit sink (internal/adapter/apiaudit),
// the real in-process scheduler (internal/adapter/scheduler), the MCP adapter's
// client classifier and limits (internal/adapter/mcp), and one root package
// each for the rest (remoteenv, permconfig, microvm, telemetry, sessiondebug,
// the memory and skills tools, toolkit, the mecatui client types, and gitenv
// and procgroup for the TypeScript SDK release scripts). They live in the root
// module so that the server, which is leaving the root module, does not depend
// on it, not even from its tests. The tests that need a real store backend (the
// adapters module's jsonlstore and redisstore, with miniredis: durable files,
// cross-process readers, Redis keys) live here too, so the serverkit module does
// not require that module; the session tests that only need some store use the
// in-memory ones. The checks that read the repository checkout
// (the TypeScript SDK parity and release checks) live here too, so the session
// module's tests pass outside the monorepo; where such a check needs the server's
// private registries, a test of the same name in serverkit/server pins them into
// serverkit/server/testdata/sdkparity and the check here reads that golden. They
// observe the server only through its exported API; the server tests that read
// its private state stay in the server's directory, against contract fakes.
package serverintegration
