#!/usr/bin/env bash
# Classify a NUL-delimited list of changed repository-relative paths for the CI
# job families in ci.yml, so a change that provably cannot affect a family skips
# that family's runners. It answers ONE question per category: could any changed
# path affect this category of job?
#
# Usage:  ... | bash relevant-changes.sh <go|kernel|sdk|site|studio|microvm|execution_shim|server_skew>
#
#   go   — the Go build/test matrix (build, test-race-*, analysis/lint, vuln,
#          fuzz-smoke, api-compat).
#          Irrelevant paths are documentation, the docs/user-facing site, the
#          TypeScript SDK frontend (pure TS cannot change a Go binary or Go test),
#          and the isolated kernel/ module (owned by the `kernel` category).
#          EVERYTHING else — including contracts/ (proto is the codegen source for
#          the Go bindings), cmd/, examples/, perf/, e2e/, and .github/ — is
#          relevant, because the Linux `go test ./...` / `task build` closure
#          covers them. (This is why this script is SEPARATE from
#          macos-relevant-changes.sh, whose `go` category excludes leaf dirs that
#          are outside the darwin build closure but INSIDE this one.)
#   kernel — the isolated kernel/ Go module's jobs. Relevant to kernel/ and the
#          cross-cutting files that define or feed them (go.work, Taskfile.yml,
#          .golangci.yml, .github/, the golangci-lint installer, internal/apicheck/,
#          testdata/session_header_values.json). Established non-kernel trees skip;
#          unknown top-level paths RUN (fail closed).
#   sdk  — the pure-TypeScript SDK unit job (the `sdk` Node matrix). It runs
#          against the COMMITTED sdk/typescript/src/gen, so it is relevant to
#          sdk/typescript/ changes, to contracts/ (the proto that gen is generated
#          from), and to the CI-control files that DEFINE the job and the task
#          recipes it runs (.github/, Taskfile.yml) — a change there can alter the
#          job with no frontend change, so it fails closed and RUNs. The SDK jobs
#          that spawn/build mecated (sdk-integration, sdk-deno, sdk-browser,
#          slack-bot-example) are gated on go OR sdk in the workflow, not on this
#          category alone.
#   site — the Docusaurus build (the `user-docs` job). Relevant to website/ and
#          user-docs/ (the site content), to sdk/typescript/ (the job's
#          `task sdk:docs:check` verifies committed SDK reference pages generated
#          from the TS declarations), and to the CI-control files that define the
#          job and its task recipes (.github/, Taskfile.yml). Everything else is
#          irrelevant.
#   studio — the Mecatl Studio job (`studio`: apps/ lint, typecheck, test, the
#          generated-artifact drift check, and a no-push image build of
#          apps/Dockerfile). Studio builds the checked-out SDK alongside
#          apps/, so a change under sdk/typescript/ also requires Studio gates;
#          Go runtime changes are covered by go_relevant.
#   microvm — the opt-in nested runtime's build, test, lint, standalone, and live
#          hypervisor jobs. It runs for that runtime's direct root integration
#          closure and the exact workflow/scripts that execute those jobs. Other
#          known component trees skip; unknown paths run fail-closed.
#   execution_shim — the shim's import closure, checked by execution-consumer.sh.
#   server_skew — the session server's import closure, checked by
#          server-consumer.sh against the PUBLISHED engine. Engine source is not
#          relevant: the check never compiles the checkout's engine, so a PR that
#          changes only engine/ skips it. Delete this category with the script
#          when the serverkit module (#3093) replaces the check.
#
# The classification is fail-closed. Any malformed, empty, or unterminated input
# prints "true" (RUN the family) regardless of category, and an unknown category
# treats nothing as provably irrelevant. For the `go` category, any path outside
# the small irrelevant allowlist also prints "true" (RUN) — the expensive/critical
# path defaults to running. The `sdk`, `site`, and `studio` categories use small
# positive allowlists covering both their content directories AND the CI-control
# files (.github/, Taskfile.yml) that define the job and its task recipes, so a
# well-formed path outside the allowlist cannot affect them. `microvm` uses known
# unrelated component trees to skip while unknown paths remain fail-closed. The
# category-independent malformed-input backstop always runs.
# The script prints "false" (SKIP) only when the input is well-formed, non-empty,
# and EVERY path is irrelevant. It never evaluates a path as shell code.
#
# Note on matching: POSIX `case` globs treat `*` as matching any string INCLUDING
# `/`, so `docs/*.md` matches `docs/architecture/nested.md` too and `sdk/typescript/*`
# matches every path under it (same convention as docs-only-changes.sh and
# macos-relevant-changes.sh).
set -euo pipefail

category="${1:-}"

irrelevant() {
  case "$category" in
    go)
      # Documentation, the docs/user-facing site, the TypeScript SDK frontend, and
      # the Mecatl Studio workspace cannot affect a Go binary or Go test. apps/ is
      # a self-contained pnpm workspace with no Go package, no go.mod, and nothing
      # a Go build or test reads; the `studio` category owns its checks. Anything
      # else RUNs.
      case "$1" in
        README.md|docs/*.md|docs/*.mdx|user-docs/*|website/*|sdk/typescript/*|apps/*|kernel/*)
          return 0 ;;
      esac
      return 1
      ;;
    kernel)
      # The kernel module is isolated from the rest of the repo. Cross-cutting
      # control files (workspace, task recipes, lint config, CI, the shared
      # fixtures/parity checks) must RUN it. internal/apicheck/* is listed before
      # the internal/* skip below so the parity checks still run. Only established
      # non-kernel trees skip; any unknown path RUNs (fail closed).
      case "$1" in
        kernel/*|go.work|Taskfile.yml|.golangci.yml|.github/*|scripts/install-golangci-lint.sh|internal/apicheck/*|testdata/session_header_values.json)
          return 1 ;;
        README.md|docs/*|user-docs/*|website/*|sdk/*|apps/*|engine/*|adapters/*|agentdef/*|authn/*|build/*|cmd/*|contracts/*|deploy/*|e2e/*|environment/*|examples/*|execution/*|identitybroker/*|integration/*|internal/*|mcp/*|perf/*|provider/*|serverkit/*|go.mod|go.sum|.goreleaser.yaml|.ko.yaml|VERSION|buf.*)
          return 0 ;;
      esac
      return 1
      ;;
    sdk)
      # Pure-TS unit suite: relevant to the SDK frontend, the proto contracts its
      # committed bindings are generated from, and the CI-control files that define
      # the job and the task recipes it runs (a change there can alter the job with
      # no frontend change — fail closed and RUN).
      case "$1" in
        sdk/typescript/*|contracts/*|.github/*|Taskfile.yml) return 1 ;;
      esac
      return 0
      ;;
    site)
      # Docusaurus build: relevant to the site content, the SDK declarations its
      # generated reference pages are checked against, and the CI-control files
      # that define the job and the task recipes it runs.
      case "$1" in
        website/*|user-docs/*|sdk/typescript/*|.github/*|Taskfile.yml) return 1 ;;
      esac
      return 0
      ;;
    studio)
      # Mecatl Studio: relevant to apps/ and the checked-out SDK it builds,
      # plus the CI-control files defining this job and task recipes.
      case "$1" in
        apps/*|sdk/typescript/*|.github/*|Taskfile.yml) return 1 ;;
      esac
      return 0
      ;;
    module_publication)
      # The published adapters and serverkit closures change only when their module
      # pins or this proof's own recipe/classifier changes. A Go source edit alone
      # cannot alter an existing immutable tag.
      case "$1" in
        go.mod|go.sum|agentdef/go.mod|agentdef/go.sum|engine/go.mod|engine/go.sum|adapters/go.mod|adapters/go.sum|internal/adaptersupport/go.mod|internal/adaptersupport/go.sum|contracts/go.mod|contracts/go.sum|contracts/gen/go/mecatl/driver/go.mod|contracts/gen/go/mecatl/driver/go.sum|identitybroker/go.mod|identitybroker/go.sum|serverkit/go.mod|serverkit/go.sum|integration/microvm/go.mod|integration/microvm/go.sum|Taskfile.yml|.github/workflows/ci.yml|.github/scripts/check-module-publication*.sh|.github/scripts/relevant-changes*.sh)
          return 1 ;;
      esac
      return 0
      ;;
    microvm)
      # The runtime's nested module and direct root integration closure must run.
      # Known separate components cannot alter it; unknown paths remain fail-closed.
      case "$1" in
        environment/microvm/*|integration/microvm/*|engine/*|internal/adapter/microvm/*|internal/adapter/microvmmanager/*|internal/app/*|cmd/mecated/*|cmd/mecatui/*|go.mod|go.sum|go.work|Taskfile.yml|.golangci.yml|.github/workflows/ci.yml|.github/workflows/microvm-e2e.yml|.github/scripts/relevant-changes.sh|.github/scripts/relevant-changes_test.sh|.github/scripts/relevant-changes-workflow_test.sh|.github/scripts/microvm-ci-release_test.sh|.github/scripts/install-microvm-release.sh)
          return 1 ;;
        README.md|docs/*|user-docs/*|website/*|sdk/*|apps/*|authn/*|provider/*|contracts/*|deploy/*|examples/*|perf/*|cmd/mecademo/*|cmd/mecak8s/*|cmd/mecatequi/*|internal/adapter/*|serverkit/*|kernel/*|internal/apicheck/*|internal/buildinfo/*|internal/codex/*|internal/fixture/*|internal/test/*)
          return 0 ;;
      esac
      return 1
      ;;
    execution_shim)
      case "$1" in
        execution/*|internal/adapter/kubernetes/*|internal/executor/client/*|\
        contracts/gen/go/mecatl/execution/*|contracts/gen/go/mecatl/executor/*|\
        contracts/go.mod|contracts/go.sum|go.mod|go.sum|Taskfile.yml|.github/workflows/ci.yml|\
        .github/scripts/execution-consumer.sh|.github/scripts/relevant-changes.sh)
          return 1 ;;
      esac
      return 0
      ;;
    server_skew)
      case "$1" in
        internal/*|serverkit/*|contracts/*|mcp/*|\
        go.mod|go.sum|go.work|Taskfile.yml|.github/workflows/ci.yml|\
        .github/scripts/server-consumer.sh|.github/scripts/server-consumer_test.sh|\
        .github/scripts/relevant-changes.sh)
          return 1 ;;
      esac
      return 0
      ;;
    *)
      # Unknown category: nothing is provably irrelevant, so fail closed to RUN.
      return 1
      ;;
  esac
}

count=0
path=""
while IFS= read -r -d '' path; do
  # A relevant path — or an empty record, which cannot name a repository path and
  # indicates malformed input — means the family must RUN.
  if [[ -z "$path" ]] || ! irrelevant "$path"; then
    printf 'true\n'
    exit 0
  fi
  count=$((count + 1))
done

# read returns non-zero at EOF. A non-empty remainder means the producer omitted
# the required NUL delimiter; an empty stream must not vacuously SKIP the family.
if [[ "$count" -eq 0 ]] || [[ -n "$path" ]]; then
  printf 'true\n'
  exit 0
fi

printf 'false\n'
