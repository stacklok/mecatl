# Serverkit module compatibility policy

This policy covers `github.com/stacklok/mecatl/serverkit`, the serverkit module: the
Harness API server (`serverkit/server`) and the packages it needs. An outside Go
service imports it to serve the Harness API over gRPC and HTTP from its own
process, with its own engine, store and edge. The module is **experimental**.
It was published as `github.com/stacklok/mecatl/session` up to `session/v0.2.0`;
those tags stay available but get no further releases.

## No Go API promise between minor versions

The module is tagged independently as `serverkit/vX.Y.Z` and stays at v0.x until
the session history cutover (#2666) lands, which is expected to rewrite the
middle of the session service and change its storage ports. Until then:

- any minor release (`v0.Y+1.0`) can add, change, or remove exported
  identifiers without a deprecation period, and [the changelog](CHANGELOG.md)
  says which;
- a patch release carries fixes only;
- pin an exact version and expect to adapt when you upgrade.

No public-API snapshot gate covers this module, unlike the
[engine](../engine/COMPATIBILITY.md). Reviewers check exported changes and their
changelog classification by hand when preparing a release.

## What a host uses

The public contract of the module is:

- **The Harness API** over gRPC and HTTP/SSE, served by `NewHarnessServer` and
  `NewHTTPHandler`. Its compatibility is the wire policy below, not this
  module's version.
- **The construction surface**: `server.Config`, `NewService`,
  `NewHarnessServer`, `NewHTTPHandler`, `NewAuthenticator` with
  `SecurityConfig`, `GracefulDrain` and `Close`, and the types named by
  `Config`'s fields. `NewService` refuses a configuration that could not serve
  with an error wrapping `ErrConfig`; the Go doc of `Config` and `NewService`
  states what a host must set and implement.

These carry no promise between minor versions either; they are the part of the
module that a release changes deliberately and records in the changelog.

The packages `agentcredential`, `childstore`, `creatediag`, `mcpapi`,
`mcpbroker`, `resourceurl`, `sessionretention` and `sysprincipal` are public so
that a host can name the types `Config` uses and implement the MCP broker
contract (`mcpbroker`). They follow the same rule as `server`.

`server/servertest` and `server/servertest/brokerfake` are test support for
the module's own tests and for hosts' tests. They have no compatibility promise
and can change or disappear in any release.

## Wire API

The Harness API follows the
[wire API compatibility policy](../docs/architecture/api-surface.md#wire-api-compatibility).
Its version is `server.APIMajor`, reported by the compatibility endpoints, and
its optional features are discovered through stable feature identifiers. The
wire contract is independent of the module version: a minor release of the
module can change the Go API without changing the wire, and a wire break
raises `APIMajor` whatever the module version.

## Modules it pairs with

`serverkit/go.mod` pins exact versions of the `engine`, `contracts` and
`identitybroker` modules. A host builds its engine from the `engine` module and
hands it to `Config`, so use the `engine` version this module pins, or a later
one that its own policy says is compatible. When the module needs an `engine`
or `contracts` API that is not published yet, it is published in the same
publication run as those modules, which raises its pins first.

The module writes session snapshots and the event log through the engine ports
(`port.SessionStore`, `port.EventLog`, `port.SessionLease`) and adds no stored
format of its own.

## Releases

Publish through the bounded module workflow described in
[Publish selected Go modules](../docs/module-publication.md). Before tagging:

1. `task test:serverkit-standalone` builds, vets and tests the module with
   `GOWORK=off` against the versions `serverkit/go.mod` pins. The publication
   run does the same after raising the pins to the versions it publishes in
   the same batch.
2. The reference host (`serverkit/testdata/consumer`) runs from a module outside
   `github.com/stacklok/` against the published pins
   (`task test:serverkit-consumer`, in its published-pins mode) and prints
   `PASS`.

After the adoption PR merges onto `main` (with `origin/main` and tags
fetched), `task test:module-publication MODULE=session VERSION=vX.Y.Z`
checks that the tag is on `main` and compiles `serverkit/server` from it through
the public Go proxy, in a module with no workspace or `replace`. Run before
the merge, it fails with `is not on origin/main`, because a release that
creates a metadata commit leaves the tag on the temporary release branch until
then. The task and
the CI publication check also require the root module and `integration/microvm`
to pin the same session tag, on `main`, and compile that pinned tag the same
way.

Move the `Unreleased` section of the changelog under the new version when the
adoption PR of the release merges.
