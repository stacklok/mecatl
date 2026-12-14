# GitHub Actions workflows

The workflow YAML files in this directory are the source of truth for CI and
release behavior. This page is only a stable index to operational guidance.

- [Live end-to-end testing](../../e2e/README.md)
- [Performance tracking rationale](../../docs/perf-tracking.md)
- [Deslop advisory duplication analysis](deslop.yml) (not a required CI gate)
- [CodeQL code scanning](codeql.yml) (Go, JavaScript/TypeScript, Python, and
  Actions; alerts appear in the repository's Security tab)
- [Mecatequi CI adoption](../../user-docs/building/ci/mecatequi.md)
- [microVM environment operations](../../user-docs/operating/microvm-environments.md)

## Continuous builds from main

[Continuous main build](continuous.yml) publishes signed `mecak8s` and Studio images
and their charts after [CI](ci.yml) passes on a push to `main`. Its header comment
describes the version scheme and publication order.

- **Packages:** images at `ghcr.io/stacklok/mecatl/main/{mecak8s,studio}` and charts
  at `oci://ghcr.io/stacklok/mecatl/main/charts`, each pinning its image by digest.
  Follow the newest build with a prerelease range such as `>=0.0.0-0`. GitHub creates
  these packages as private; pull them with a GHCR credential or make them public.
  Main builds ship without the product-metrics ingest key.
- **Verification:** signatures and attestations name
  `.github/workflows/continuous.yml@refs/heads/main`. Have followers verify charts
  with that identity (for Flux, `verify.provider: cosign`), so they never deploy a
  chart whose signing failed.
- **Publishing by hand:** dispatch the workflow from `main` once CI has passed on its
  commit. Dispatch while no run is in progress and check that it published, because
  a later automatic run replaces a pending dispatch. Dispatching again republishes a
  commit whose chart was pushed but not signed and attested.
- **Rolling back:** dispatch with `force` and an older `commit_sha`. Followers move to
  it until the next main build publishes; to hold a version, pin it on the follower.
- **Partial failures:** the `mecak8s` chart publishes before `mecatl-studio`, so a run
  that fails between them leaves followers on the new daemon with the previous Studio
  until the next build publishes.

[Prune main builds](prune-main-builds.yml) deletes old main builds daily. Each image
package keeps every build younger than 7 days plus the newest 30 older ones; each chart
package keeps 20. Every kept chart still resolves its images unless more than 10 older
runs failed between pushing an image and pushing the charts. A follower more than 7
days and 20 builds behind loses its images. Deleting an image also deletes its platform
manifests, signatures, SBOMs, and attestations, and untagged leftovers of failed runs go
too. A package that doesn't exist or that this repository can't access fails its job.
Dispatch it by hand for a dry run, which is the default for manual runs.

## Cutting a root release

Releases go through a pull request; nothing pushes a commit to `main`.

1. A maintainer dispatches [Create Release PR](create-release-pr.yml) and picks
   `patch`, `minor`, or `major`. It refuses the release while root `go.mod`
   requires a sibling module at a version without a published module tag, such as
   a `v0.0.0` placeholder. Otherwise a bot opens `Release vX.Y.Z` on branch
   `release/vX.Y.Z`, bumping [`VERSION`](../../VERSION), the `mecak8s` and
   `mecatl-studio` chart versions and app versions, and the `mecak8s` chart's
   default image tag.
2. A maintainer reviews and squash-merges that PR.
3. [Create Release Tag](create-release-tag.yml) sees `VERSION` change on `main`,
   re-verifies the commit is a merged release PR, and pushes the annotated tag.
4. [Release](release.yml) publishes images, the Helm charts, the GitHub Release,
   and the Homebrew formula bump.

Both release workflows draw the release GitHub App from a `release` GitHub Environment
restricted to `main`, so the credential is not reachable from a branch. The full procedure,
including post-release verification, is in the
[cut-release skill](../../.claude/skills/cut-release/SKILL.md).

`VERSION` is the source of truth for the release version. The release PR propagates it
to `deploy/helm/mecak8s/Chart.yaml`, `deploy/helm/mecak8s/values.yaml`, and
`deploy/helm/mecatl-studio/Chart.yaml`, and both release workflows verify the synchronized
values without relying on a fixed list of files.
Mecatequi's sibling actions use `$/` self-repository refs, which resolve to this repository
at the ref the workflow is running from, so they need no version pin.

## Cutting a TypeScript SDK release

The SDK uses the same release GitHub App and keeps its version independent from
the root binaries:

1. Dispatch [Create TypeScript SDK Release PR](create-sdk-typescript-release-pr.yml)
   from `main` and select `patch`, `minor`, or `major`.
2. Review and merge the bot-authored PR. Its entire diff contains the generated
   [`sdk/typescript/CHANGELOG.md`](../../sdk/typescript/CHANGELOG.md) entry,
   [`sdk/typescript/VERSION`](../../sdk/typescript/VERSION), and the matching
   `package.json` version. The changelog lists package changes since the previous
   SDK tag.
3. [Create TypeScript SDK Release Tag](create-sdk-typescript-release-tag.yml)
   verifies the merged PR and pushes `sdk/typescript/vX.Y.Z` with the release App.
4. [Release TypeScript SDK](release-sdk-typescript.yml) builds and inspects the
   npm artifact, waits for GitHub Environment approval, and stages it on npm.
5. An npm maintainer reviews the candidate, approves it with 2FA, and verifies
   its public integrity and provenance.

The App-authored tag means a maintainer who merged the release PR can approve the
`npm-publish` environment even when prevent-self-review is enabled. The workflow
and npm approvals remain separate gates.
