---
matlatl: orphan-intentional
paths:
  - "serverkit/**"
---
# Serverkit module

`serverkit/` is the module `github.com/stacklok/mecatl/serverkit`: the session server
(`serverkit/server`) and the packages it needs. Outside hosts import it without the
root module, so it never imports the root module (`internal/`, `cmd/`, the root path)
and `serverkit/go.mod` never requires the root or carries a `replace` line.

- Depguard rule `serverkit-module` allowlists the non-test imports. A new dependency
  is a reviewed allowlist edit, never a root package.
- `internal/apicheck` guards: `TestServerkitModuleReachesNoRootPackage` (tests included),
  `TestServerImportClosure` (`testdata/server_closure.txt`) and
  `TestSessionMCPBrokerContractClosure` for `serverkit/mcpbroker`.
- A test that needs a root package, a real store backend (`adapters`) or checkout
  files outside `serverkit/` lives in `internal/serverintegration`.
- `task test:server-tests-standalone` builds the module with `GOWORK=off`;
  `task test:serverkit-standalone` does it against the published sibling pins.
- `task test:serverkit-consumer` runs `serverkit/testdata/consumer`, the reference
  host, from a module outside `github.com/stacklok/`; keep it importing only the
  serverkit, engine and contracts modules, gRPC, protobuf and the standard library.
