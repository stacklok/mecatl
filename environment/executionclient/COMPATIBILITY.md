# Execution client compatibility and release policy

This policy covers `github.com/stacklok/mecatl/environment/executionclient`, the
client of an independently deployed execution provider such as
`mecatl-execution-provider`. A host builds a `tool.Environment` from it with
`Client.RunWorkspace` and `Client.RunCommands`; see `Example` in
[`example_test.go`](example_test.go).

## Public Go API

All exported identifiers in `executionclient`, `executorclient`, `executionenv`,
`executionclienttest`, and the generated `gen/mecatl/execution/v1` and
`gen/mecatl/executor/v1` packages are public API.

While the module is pre-v1:

- Minor releases (`v0.Y+1.0`) carry additive or breaking API changes. Record every
  exported API change in [CHANGELOG.md](CHANGELOG.md): `Added` is additive;
  `Changed`, `Deprecated`, and `Removed` entries identify breaks.
- Patch releases (`v0.Y.Z+1`) carry fixes without API additions or breaks.
- At v1, breaking Go API changes require a major version and the corresponding
  Go module import-path change.

The engine's API snapshot gate does not cover this module.

## Wire protocol and version pairing

|Protocol|Proto source|Go package|
|-|-|-|
|`mecatl.execution.v1`|`contracts/proto/mecatl/execution/v1/`|`gen/mecatl/execution/v1`|
|`mecatl.executor.v1`|`contracts/proto/mecatl/executor/v1/`|`gen/mecatl/executor/v1`|

The protobuf package version is the protocol major; `v1` in the Go path names it,
not the module major. Module and provider versions are independent of each other
and of the protocol, and follow the
[wire API policy](../../docs/architecture/api-surface.md#wire-api-compatibility):

- Within `v1`, the provider only gains backward-compatible additions, so a provider
  serves every older `v1` client. `task lint:proto` runs `buf breaking` on both
  trees.
- A client release supports providers from the first Mecatl release that contains
  its source revision onwards. Upgrade the provider before the clients.
- The root module builds `mecatl-execution-provider` and `mecak8s` from this
  module's source through a `replace` directive, not from its tagged release. An
  application release therefore pairs its provider with the client source at the
  same commit, whatever version the root `go.mod` requires.
- Capability names and error codes are closed vocabularies. The client refuses an
  admitted capability set with an unknown name and decodes an unknown error code as
  `internal`. A provider admits a new capability only to clients that request it:
  an empty request receives the template's declared set.
- A client that relies on a later addition detects it and fails with an actionable
  error instead of misbehaving, as `Client.CheckExecutorServices` does for
  providers without the executor services.
- A breaking protocol change needs a new package, such as `mecatl.execution.v2`,
  served alongside `v1` during the transition, and a new module major.

Each changelog release entry records the minimum provider release.

## Module tests

From `environment/executionclient/`, run:

```sh
GOWORK=off go mod tidy -diff
GOWORK=off go test ./...
```

The module tests use local gRPC fixtures. In the workspace,
`internal/adapter/executionplacement/published_client_test.go` uses only this module
and `engine` on the client side. It ensures and attaches an environment, acquires,
renews and releases a run claim, and runs `fsconformance` through
`Client.RunWorkspace` and `commandconformance` through `Client` as the gRPC
connection, against the in-repository provider and executor services.

## Release

Publish through [module publication](../../docs/module-publication.md) with the
version map `{"environment/executionclient":"vX.Y.Z"}`. The workflow creates the
`environment/executionclient/vX.Y.Z` tag. Edit protobuf sources only under
`contracts/proto/` and regenerate through `task generate`.
