# Changelog — `github.com/stacklok/mecatl/serverkit`

All notable changes to the serverkit module's Go API are recorded here. The
format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). The
module is experimental: any minor release can break the Go API, and each entry
says whether it does ([COMPATIBILITY.md](./COMPATIBILITY.md)). Changes to the
Harness API follow the wire API policy and its `APIMajor`, not this file.

## [Unreleased]

### Fixed

- **A prompt no longer discards a restored approval.** Every run-entry path that
  sends a prompt (`StartRun`, `StartInteractiveRunContent` and the others) now
  refuses, with `ErrFailedPrecondition`, a session stored awaiting a tool or plan
  approval that has no live run, as it already did while the run was live.
  Before, a prompt sent after a restart failed the session, and the pending
  approval could not be resolved. The refused prompt gives back a session lease
  it took, whatever `Config.LeaseReleaseWhenIdle` says, so any replica can
  resolve the approval. An ACP client cannot resolve a restored approval yet: its
  prompts are refused until the approval is resolved over HTTP or gRPC. Not
  breaking.

- **Shutdown keeps a parked run's handoff without a lease.** `GracefulDrain`
  and `Close` now stop the engine's cancellation save for a run whose awaiting
  snapshot is already persisted, also when no `SessionLease` is configured.
  Before, a host whose engine saves through `MutationCapability.GuardStore`
  found that run stored as `cancelled`, and the pending approval could not
  resume after a restart. `SessionMutationCapability.Invalidate` stays
  lease-only, and every other session stays admitted without a lease. Not
  breaking.

### Changed

- **Module renamed to `github.com/stacklok/mecatl/serverkit`.** It was
  `github.com/stacklok/mecatl/session` (directory `session/`), a name that
  read as one session rather than the server that hosts them all. Hosts change
  the import prefix from `github.com/stacklok/mecatl/session/` to
  `github.com/stacklok/mecatl/serverkit/`; the packages and their APIs are
  unchanged. Tags are `serverkit/vX.Y.Z`. Changed (breaking, pre-v1 minor).

## [0.2.0] - 2026-12-18 (as `session/v0.2.0`)

### Added

- **Reference host.** `serverkit/testdata/consumer` is a complete outside host
  that CI builds and runs from a module outside `github.com/stacklok/`.

### Changed

- **`PlacementProvider` requires `Reattach`.** The interface embeds
  `PlacementReattacher`, so a provider without `Reattach` no longer compiles;
  every prompt and every reload of a saved session resolves its placement
  through it. Changed (breaking, pre-v1 minor).
- **Construction checks.** `NewService` refuses, with an error wrapping
  `ErrConfig`, `OwnershipEnforced` with a store that cannot create atomically.
  Changed (breaking, pre-v1 minor).
- **Ownerless creates under ownership.** With `OwnershipEnforced`, a create
  without a verified caller is refused with `ErrFailedPrecondition` (gRPC
  `FailedPrecondition`, HTTP 412) instead of saving a session nobody can reach;
  an explicit `WithOwner(nil)` still creates a system-owned session. Changed
  (breaking, pre-v1 minor).

### Fixed

- **Session-engine factory results.** A `SessionEngine` or `DebugSessionEngine`
  result without an `Engine` is refused with `ErrInternal`, and its `Close` is
  called, instead of registering a nil engine that the first prompt
  dereferences.
- **ACP placement release.** `CreateACPSession` releases the placement it bound
  when the create fails, instead of leaving it allocated.

## [0.1.0] - 2026-12-17 (as `session/v0.1.0`)

### Added

- **The session module.** First release, as `github.com/stacklok/mecatl/session`:
  the Harness API server `serverkit/server` (gRPC, HTTP/SSE, ownership,
  scheduling and the run relay) and the packages a host needs with it
  (`agentcredential`, `childstore`, `creatediag`, `mcpapi`, `mcpbroker`,
  `resourceurl`, `sessionretention`, `sysprincipal`), moved out of the root
  module's `internal/` tree. The module never requires the root module, so an
  outside Go service can serve the Harness API from it.
