# AGENTS.md: session module

`session/` is the module `github.com/stacklok/mecatl/session`: the session server
(`session/server`, package `server`) and the packages it needs (`agentcredential`,
`childstore`, `creatediag`, `mcpapi`, `mcpbroker`, `resourceurl`, `sessionretention`,
`sysprincipal`). The root module requires it; outside hosts import it to serve the
Harness API without the root module. It is experimental and tagged
`session/vX.Y.Z` at v0.x (first tag `session/v0.1.0`);
[COMPATIBILITY.md](COMPATIBILITY.md) states its policy and
[CHANGELOG.md](CHANGELOG.md) records its Go API changes: a change to the exported
API goes under Unreleased, marked breaking when it is.

## Commands

- Focused test: `cd session && go test ./server/ -run <Test>`.
- `task test:server-tests-standalone` builds the module, tests included, with
  `GOWORK=off`, taking the sibling modules from the checkout.
- `task test:session-standalone` builds and tests with `GOWORK=off` against the
  sibling versions `session/go.mod` pins. It fails when the server uses an engine
  API that is not published yet.
- `task server:closure` prints what `session/server` reaches in this repository.
- `task test:session-consumer` builds and runs `testdata/consumer/main.go`, the
  reference host, from a throwaway module outside `github.com/stacklok/` with
  `GOWORK=off`: `session` and, by default (CI), the other repository modules from
  the checkout; `SIBLINGS=published` takes every sibling at the version
  `session/go.mod` pins from the proxy, for publication. Its last line is `PASS`.
  A change to what a host must set or implement updates that program and the Go
  doc of `NewService`.

## The module never imports the root

- `session/go.mod` never requires the root module and has no `replace` line; the
  publication tool rejects one.
- Non-test imports follow the strict depguard rule `session-module` in the root
  `.golangci.yml`. A test that needs a root package, a real store backend (the
  `adapters` module), or files of the checkout outside `session/` belongs in
  `internal/serverintegration`, or uses a module-side fake (`servertest`,
  `engine/adapter/mem*`). The module's tests pass outside the monorepo.
- `internal/apicheck` guards it: `TestSessionModuleReachesNoRootPackage` (the whole
  module, tests included), `TestServerImportClosure` with
  `testdata/server_closure.txt` (what the server reaches in other repository modules;
  it only shrinks) and `TestSessionMCPBrokerContractClosure` (`mcpbroker` reaches only
  `engine/*`, `contracts/sessionaffinity`, `agentcredential` and
  `identitybroker/contract`).
- `task test:server-consumer` builds the server against the published `engine` and
  `agentdef`; the CI step is advisory until `test:session-standalone` replaces it.

## Invariants

- `NewService` refuses, with an error wrapping `ErrConfig`, a configuration that
  could not serve: no `Engine`, `Store`, `PlacementProvider` or `PlacementScope`;
  `OwnershipEnforced` with a store that cannot create atomically.
  `PlacementProvider` requires `Reattach` (it embeds `PlacementReattacher`), so a
  provider without it does not compile.
- With `OwnershipEnforced`, every create without a verified caller is refused
  (`ErrFailedPrecondition`) in the shared create path, whatever the entry point
  (gRPC, HTTP, ACP, in-process); only an explicit `WithOwner(nil)` (the fire of an
  ownerless schedule) stays ownerless.
- `Service.appendEvent` in `server/service.go` is the only place that stamps
  `session.Event.Actor`, from the verified caller in the request context, not from
  ownership. Engine emit sites leave `Actor` nil; do not add a second stamping path.
- Wire behavior follows the
  [wire API compatibility rule](../.claude/rules/wire-api-compatibility.md).
