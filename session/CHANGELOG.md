# Changelog — `github.com/stacklok/mecatl/session`

All notable changes to the session module's Go API are recorded here. The
format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). The
module is experimental: any minor release can break the Go API, and each entry
says whether it does ([COMPATIBILITY.md](./COMPATIBILITY.md)). Changes to the
Harness API follow the wire API policy and its `APIMajor`, not this file.

## [Unreleased]

## [0.1.0] - 2026-12-17

### Added

- **The session module.** First release of `github.com/stacklok/mecatl/session`:
  the Harness API server `session/server` (gRPC, HTTP/SSE, ownership,
  scheduling and the run relay) and the packages a host needs with it
  (`agentcredential`, `childstore`, `creatediag`, `mcpapi`, `mcpbroker`,
  `resourceurl`, `sessionretention`, `sysprincipal`), moved out of the root
  module's `internal/` tree. The module never requires the root module, so an
  outside Go service can serve the Harness API from it.
