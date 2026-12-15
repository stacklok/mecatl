# AGENTS.md: internal

## Where to change what

- A `settings.yaml` key is a field on a `*Section` struct in
  `adapter/permconfig/schema.go`. Its doc comment becomes the row in the
  [configuration reference](../user-docs/reference/configuration.md); the generator
  reads comments from that file only. A new top-level section also needs a subtree with a pinned `Tier` in
  `configgen/build.go`. Regenerate with `task docs:configref`.
- `Service.appendEvent` in `adapter/server/service.go` is the only place that stamps
  `session.Event.Actor`, from the verified caller in the request context, not from
  ownership. Engine emit sites leave `Actor` nil; do not add a second stamping path.

## Invariants

- Placement is server-owned (`app/placement.go`): exact
  `EnvironmentRef{Kind, ID, Revision}`, fail-closed reattachment, no public paths or
  cwd-based inference. A binding's governance root (the host checkout) is not its
  execution root; see [placement](../docs/architecture/microvm-environments.md#exact-reattachment).
- Operator `command_runner.environment.inherit` grants reach built-in main runners and
  direct-write children, not hardened children or internal Git. Reserved harness
  credential names stay scrubbed even when listed.
- The root `execution/` package re-exports `adapter/kubernetes/client` for Stacklok
  hosts, which build it against the published `engine`. Code it reaches must not use
  unreleased `engine` APIs; `task test:execution-consumer` checks this.
- `task test:server-consumer` builds `adapter/server` against the published `engine`
  and `agentdef`, and the other tagged siblings at their pinned versions. It fails
  when the server uses an API that is not released yet; the CI step is advisory
  until the session module replaces it.
- `adapter/server` is to leave the root module (#3093), so what it reaches only
  shrinks. `internal/apicheck/testdata/server_closure.txt` lists the third-party
  modules in its import closure and, one by one, the packages it reaches in this
  repository: the root module's and those of other repository modules, such as the
  identity broker, but not engine's. `task server:closure` checks it and prints the
  counts. A failure names an unlisted repository package (an import was added; remove it,
  or add the line by hand and say why in the PR) or a stale line (an import went away;
  delete the line, or run `go test ./internal/apicheck -run TestServerImportClosure -update`).
  Drift in third-party module lines is only logged, so dependency bumps do not fail it.
