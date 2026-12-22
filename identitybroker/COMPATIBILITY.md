# Identity broker compatibility policy

This policy covers `github.com/stacklok/mecatl/identitybroker`, the identity
broker module. The module is **experimental**. It is published so that hosts
importing a tagged root module can resolve it, not because its Go API is ready
for independent consumers.

## No compatibility promise

The module is tagged independently as `identitybroker/vX.Y.Z` and stays at v0.x.
Any minor release (`v0.Y+1.0`) can add, change, or remove exported identifiers
without a deprecation period. Patch releases carry fixes. Pin an exact version
and expect to adapt when you upgrade.

No public-API snapshot gate covers this module, unlike the
[engine](../engine/COMPATIBILITY.md). Review exported changes explicitly when
preparing a release.

## Unstable contract

Package `contract` defines the broker's `Service` interface, its requests,
results, errors, reasons, definition references, and ceilings. The contract
is still changing with the broker design (#2546, #2559, #2561, #2849), so it
carries the same lack of promise as the rest of the module. Changes to it can
also change behavior that remote callers observe; assess those under
[wire API compatibility](../docs/architecture/api-surface.md#wire-api-compatibility).

## Test support and migration aliases

These packages exist to test the broker and its hosts. They have no
compatibility promise and can change or disappear in any release:

- `testutil/...`
- `adapter/as1server/as1servertest`
- `adapter/brokerconfig/brokerconfigtest`
- `conformance`

The aliases and forwarding functions in `contract_aliases.go` give every
contract name a second spelling in package `identitybroker`. They are a
migration bridge while callers move to package `contract` (#3192). Import
package `contract` directly; a future release removes the aliases.

## Releases

Publish through the bounded module workflow described in
[Publish selected Go modules](../docs/module-publication.md). The module keeps
no changelog while it is experimental; the publication PR and release tag
record each version.
