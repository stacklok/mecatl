# AGENTS.md: internal

## Where to change what

- A `settings.yaml` key is a field on a `*Section` struct in
  `adapter/permconfig/schema.go`. Its doc comment becomes the row in the
  [configuration reference](../user-docs/reference/configuration.md); the generator
  reads comments from that file only. A new top-level section also needs a subtree with a pinned `Tier` in
  `configgen/build.go`. Regenerate with `task docs:configref`.
- The session server moved to the serverkit module (`../serverkit/server`, #3196); its
  invariants are in [`serverkit/AGENTS.md`](../serverkit/AGENTS.md).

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
  unreleased `engine` APIs. `task test:execution-consumer SIBLINGS=published` checks
  this and runs in the release workflows; pull-request CI runs the default
  `SIBLINGS=checkout`, which takes every repository module from the checkout.
- `apicheck/testdata/server_closure.txt` lists what `serverkit/server` reaches outside
  the serverkit module: third-party modules and, one by one, the packages of other
  repository modules (never the root's), but not engine's. `task server:closure`
  checks it. A failure names an unlisted repository package (an import was added;
  remove it, or add the line by hand and say why in the PR) or a stale line (delete
  it, or run `go test ./internal/apicheck -run TestServerImportClosure -update`).
  Drift in third-party module lines is only logged, so dependency bumps do not fail it.
