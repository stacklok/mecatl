---
matlatl: orphan-intentional
paths:
  - "session/**"
---
# Session module

`session/` is the module `github.com/stacklok/mecatl/session`: the session server
(`session/server`) and the packages it needs. Outside hosts import it without the
root module, so it never imports the root module (`internal/`, `cmd/`, the root path)
and `session/go.mod` never requires the root or carries a `replace` line.

- Depguard rule `session-module` allowlists the non-test imports. A new dependency
  is a reviewed allowlist edit, never a root package.
- `internal/apicheck` guards: `TestSessionModuleReachesNoRootPackage` (tests included),
  `TestServerImportClosure` (`testdata/server_closure.txt`) and
  `TestSessionMCPBrokerContractClosure` for `session/mcpbroker`.
- A test that needs a root package, a real store backend (`adapters`) or checkout
  files outside `session/` lives in `internal/serverintegration`.
- `task test:server-tests-standalone` builds the module with `GOWORK=off`;
  `task test:session-standalone` does it against the published sibling pins.
- `task test:session-consumer` runs `session/testdata/consumer`, the reference
  host, from a module outside `github.com/stacklok/`; keep it importing only the
  session, engine and contracts modules, gRPC, protobuf and the standard library.
