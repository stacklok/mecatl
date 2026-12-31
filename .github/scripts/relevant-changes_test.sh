#!/usr/bin/env bash
# Offline tests for relevant-changes.sh. Fixtures are NUL-delimited exactly like
# `git diff --name-only -z --no-renames` in ci.yml. Recall the inverted sense
# versus docs-only-changes.sh: here "true" means RUN the job family and "false"
# means it can be SKIPPED.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
classifier="$here/relevant-changes.sh"
fails=0

run() {
  local name="$1" category="$2" want="$3"; shift 3
  local got
  got="$(printf '%s\0' "$@" | bash "$classifier" "$category")"
  if [[ "$got" != "$want" ]]; then
    printf 'FAIL: %s — expected %q, got %q\n' "$name" "$want" "$got"
    fails=$((fails + 1))
  else
    printf 'ok: %s\n' "$name"
  fi
}

run_raw() {
  local name="$1" category="$2" want="$3" input="$4" got
  got="$(printf '%s' "$input" | bash "$classifier" "$category")"
  if [[ "$got" != "$want" ]]; then
    printf 'FAIL: %s — expected %q, got %q\n' "$name" "$want" "$got"
    fails=$((fails + 1))
  else
    printf 'ok: %s\n' "$name"
  fi
}

# --- go category: the Go build/test matrix -------------------------------------
# Provably irrelevant: docs, the site, user-docs, and the TS SDK frontend.
run "go: docs-only skips" go false README.md docs/intro.md docs/architecture/providers.md docs/design/notes.mdx
run "go: user-docs + website skip" go false user-docs/intro.md user-docs/building/_category_.json website/package.json website/src/pages/index.tsx
run "go: SDK frontend skips (cannot affect a Go binary/test)" go false sdk/typescript/src/client.ts sdk/typescript/pnpm-lock.yaml
run "go: mixed irrelevant skips" go false docs/x.md sdk/typescript/src/a.ts website/b.md

# Any path in the Linux go test / task build closure RUNS — unlike the macOS
# closure, this includes cmd/, examples/, perf/, e2e/, deploy/, and contracts/.
run "go: Go source runs" go true engine/agent/loop.go
run "go: go.mod/go.sum run" go true go.mod engine/go.sum
run "go: contracts (proto codegen source) runs" go true contracts/proto/mecatl/v1/agent.proto
run "go: other command binaries run (in the Linux closure)" go true cmd/mecademo/main.go
run "go: examples run (in the Linux closure)" go true examples/first-agent/main.go
run "go: perf harness runs (in the Linux closure)" go true perf/scenarios/loop_bench_test.go
run "go: e2e + deploy run (in the Linux closure)" go true e2e/k8s/suite_test.go deploy/helm/mecak8s/values_test.go
run "go: Go code under docs/ runs" go true docs/tool/main.go
run "go: docs non-Markdown assets run" go true docs/architecture/mecatl.modelith.yaml
run "go: Taskfile + workflow run (self-validation)" go true Taskfile.yml .github/workflows/ci.yml
run "go: mixed docs + Go runs" go true user-docs/intro.md internal/adapter/osfs/osfs.go
run "go: Studio apps/ workspace skips" go false apps/web/src/main.tsx apps/server/src/app.ts apps/pnpm-lock.yaml apps/Dockerfile
run "go: Studio apps/ + Go runs" go true apps/server/src/app.ts internal/app/build.go
run "go: Studio apps/ + CI control runs" go true apps/web/src/main.tsx .github/workflows/ci.yml

# --- kernel vs. non-kernel separation -------------------------------------------
# kernel/ is isolated: it skips the non-kernel go family and runs only the kernel
# family. Non-kernel Go does the reverse. Cross-cutting files run both.
run "go: kernel Go source skips" go false kernel/id/id.go kernel/session/session.go
run "go: kernel module files skip" go false kernel/go.mod kernel/go.sum kernel/README.md
run "go: kernel-local Taskfile + lint config skip" go false kernel/Taskfile.yml kernel/.golangci.yml
run "go: kernel + non-kernel Go runs" go true kernel/id/id.go engine/foo.go
run "kernel: kernel Go source runs" kernel true kernel/id/id.go
run "kernel: kernel module files run" kernel true kernel/go.mod kernel/go.sum kernel/README.md
run "kernel: kernel-local Taskfile + lint config run" kernel true kernel/Taskfile.yml kernel/.golangci.yml
for path in engine/agent/loop.go cmd/mecated/main.go internal/app/build.go serverkit/server/server.go \
  go.mod go.sum provider/openai/client.go adapters/jsonlstore/store.go agentdef/go.mod \
  authn/oidc/main.go contracts/proto/mecatl/v1/agent.proto deploy/helm/mecak8s/values.yaml \
  e2e/k8s/suite_test.go environment/microvm/go.mod examples/first-agent/main.go \
  execution/execution.go identitybroker/go.mod integration/microvm/go.mod mcp/oauthlogin/login.go \
  perf/scenarios/loop_bench_test.go build/Dockerfile .goreleaser.yaml .ko.yaml VERSION buf.yaml buf.gen.yaml; do
  run "go: non-kernel $path runs" go true "$path"
  run "kernel: non-kernel $path skips" kernel false "$path"
done
for path in go.work Taskfile.yml .golangci.yml .github/workflows/ci.yml .github/scripts/relevant-changes.sh \
  scripts/install-golangci-lint.sh internal/apicheck/golangci_parity_test.go \
  testdata/session_header_values.json; do
  run "go: cross-cutting $path runs" go true "$path"
  run "kernel: cross-cutting $path runs" kernel true "$path"
done
run "kernel: mixed kernel + non-kernel runs" kernel true kernel/id/id.go engine/foo.go
run "kernel: non-kernel + cross-cutting runs" kernel true engine/foo.go go.work
run "kernel: internal/ skips except apicheck" kernel false internal/app/build.go internal/adapter/osfs/osfs.go
run "kernel: unknown top-level paths fail closed to RUN" kernel true CLAUDE.md
run "kernel: AGENTS.md fails closed to RUN" kernel true AGENTS.md
run "kernel: unlisted scripts/ path fails closed to RUN" kernel true scripts/something.sh
run "kernel: unlisted testdata/ path fails closed to RUN" kernel true testdata/other.json
run "kernel: new top-level dir fails closed to RUN" kernel true new-top-dir/foo.go
run "kernel: unknown path among skips runs" kernel true engine/foo.go docs/x.md new-top-dir/foo.go
run "go: look-alike kernel prefix runs (no fail-open glob)" go true kernelfoo/x.go
run "kernel: look-alike kernel prefix fails closed to RUN" kernel true kernelfoo/x.go
run "kernel: docs and frontend skip" kernel false README.md docs/foo.md docs/architecture/nested.mdx sdk/typescript/foo.ts apps/studio/foo.ts website/foo.md user-docs/intro.md

# --- sdk category: the pure-TS SDK unit job (`sdk`) -----------------------------
# Relevant only to the SDK frontend and the proto contracts its committed bindings
# are generated from; a Go-internal or site change cannot alter the committed TS.
run "sdk: SDK frontend runs" sdk true sdk/typescript/src/client.ts
run "sdk: contracts (proto → committed gen) runs" sdk true contracts/proto/mecatl/v1/agent.proto
run "sdk: Go engine change skips (cannot change committed TS)" sdk false engine/agent/loop.go
run "sdk: cmd change skips" sdk false cmd/mecated/main.go
run "sdk: website + user-docs skip" sdk false website/a.tsx user-docs/intro.md
run "sdk: docs skip" sdk false docs/x.md
run "sdk: mixed SDK + Go runs" sdk true sdk/typescript/src/a.ts engine/b.go
# CI-control files that DEFINE the sdk job / its task recipes must RUN it, even
# with no frontend change (the false-SKIP a positive allowlist would otherwise
# introduce for orchestration-only changes).
run "sdk: ci.yml (job definition) runs" sdk true .github/workflows/ci.yml
run "sdk: Taskfile (task recipes) runs" sdk true Taskfile.yml
run "sdk: .github/scripts change runs" sdk true .github/scripts/relevant-changes.sh

# --- site category: the Docusaurus build (`user-docs`) --------------------------
# Relevant to website/ and user-docs/ (site content) and sdk/typescript/ (the
# SDK reference pages the job checks are generated from the TS declarations).
run "site: website runs" site true website/src/pages/index.tsx
run "site: user-docs runs" site true user-docs/reference/configuration.md
run "site: SDK declarations run (task sdk:docs:check)" site true sdk/typescript/src/client.ts
run "site: Go engine change skips" site false engine/agent/loop.go
run "site: internal docs (matlatl corpus) skip" site false docs/architecture/providers.md
run "site: mixed site + Go runs" site true website/a.tsx internal/b.go
# CI-control files that DEFINE the user-docs job / its task recipes must RUN it.
run "site: ci.yml (job definition) runs" site true .github/workflows/ci.yml
run "site: Taskfile (task recipes) runs" site true Taskfile.yml

# --- studio category: the Mecatl Studio job (`studio`) ---------------------------
# Relevant to apps/, the SDK source built for Studio, and CI-control files.
# A Go or site change alone cannot alter its frontend.
run "studio: apps server runs" studio true apps/server/src/index.ts
run "studio: apps web runs" studio true apps/web/src/main.tsx
run "studio: apps lockfile runs" studio true apps/pnpm-lock.yaml
run "studio: apps Dockerfile + compose run" studio true apps/Dockerfile apps/docker-compose.yml
run "studio: apps Taskfile runs" studio true apps/Taskfile.yml
run "studio: Go engine change skips" studio false engine/agent/loop.go
run "studio: checked-out SDK source change runs" studio true sdk/typescript/src/client.ts
run "studio: contracts (proto) change skips (no in-tree codegen reaches apps/)" studio false contracts/proto/mecatl/v1/agent.proto
run "studio: website + user-docs skip" studio false website/a.tsx user-docs/intro.md
run "studio: docs skip" studio false docs/architecture/api-surface.md
run "studio: mixed apps + Go runs" studio true apps/server/src/app.ts engine/b.go
# CI-control files that DEFINE the studio job / its task recipes must RUN it.
run "studio: ci.yml (job definition) runs" studio true .github/workflows/ci.yml
run "studio: Taskfile (task recipes) runs" studio true Taskfile.yml
run "studio: .github/scripts change runs" studio true .github/scripts/relevant-changes.sh

# --- module publication: immutable adapter dependency closure -----------------
run "module publication: agentdef manifest runs" module_publication true agentdef/go.mod
run "module publication: agentdef sums run" module_publication true agentdef/go.sum
run "module publication: engine manifest runs" module_publication true engine/go.mod
run "module publication: engine sums run" module_publication true engine/go.sum
run "module publication: adapter manifest runs" module_publication true adapters/go.mod adapters/go.sum
run "module publication: root and integration pins run" module_publication true go.mod integration/microvm/go.mod
run "module publication: support and driver manifests run" module_publication true internal/adaptersupport/go.mod contracts/gen/go/mecatl/driver/go.mod
run "module publication: contracts manifest runs" module_publication true contracts/go.mod
run "module publication: contracts sums run" module_publication true contracts/go.sum
run "module publication: identitybroker manifest runs" module_publication true identitybroker/go.mod
run "module publication: identitybroker sums run" module_publication true identitybroker/go.sum
run "module publication: session manifest runs" module_publication true serverkit/go.mod
run "module publication: session sums run" module_publication true serverkit/go.sum
run "module publication: check recipe and CI wiring run" module_publication true Taskfile.yml .github/workflows/ci.yml .github/scripts/check-module-publication.sh .github/scripts/relevant-changes.sh
run "module publication: Go source alone skips" module_publication false engine/agent/loop.go adapters/jsonlstore/store.go serverkit/server/service.go
run "module publication: docs and site skip" module_publication false docs/intro.md user-docs/building/extension-points/session-store.md website/src/index.tsx
run "module publication: unrelated module metadata skips" module_publication false provider/openai/go.mod environment/microvm/go.sum
run "module publication: mixed manifest and code runs" module_publication true cmd/mecated/main.go adapters/go.mod

# --- microvm category: opt-in runtime jobs -------------------------------------
# The nested module, its direct root integration closure, and the exact execution
# control files run MicroVM CI; unrelated established component trees skip.
run "microvm: nested module runs" microvm true environment/microvm/internal/runtime/runtime.go
run "microvm: integration module runs" microvm true integration/microvm/multibuild_test.go integration/microvm/go.mod
run "microvm: engine replacement runs" microvm true engine/session/session.go
run "microvm: root integration runs" microvm true internal/adapter/microvm/production_e2e_test.go internal/app/build.go cmd/mecated/main.go cmd/mecatui/main.go
run "microvm: workspace and CI control run" microvm true go.mod go.sum go.work Taskfile.yml .golangci.yml .github/workflows/ci.yml .github/workflows/microvm-e2e.yml .github/scripts/install-microvm-release.sh
run "microvm: unrelated components skip" microvm false docs/intro.md user-docs/intro.md website/src/index.tsx sdk/typescript/src/client.ts apps/web/src/main.tsx authn/oidc/main.go provider/openai/client.go contracts/proto/mecatl/v1/agent.proto deploy/helm/mecak8s/values.yaml examples/first-agent/main.go perf/scenarios/loop_bench_test.go cmd/mecademo/main.go cmd/mecak8s/main.go cmd/mecatequi/main.go internal/adapter/osfs/osfs.go internal/apicheck/check.go
run "microvm: serverkit module skips" microvm false serverkit/server/service.go serverkit/mcpbroker/broker.go serverkit/go.mod
run "microvm: kernel module skips" microvm false kernel/session/session.go kernel/adapter/provider/openai/invoker.go kernel/go.mod
run "microvm: mixed change runs" microvm true docs/intro.md internal/adapter/microvm/production_e2e_test.go
run "microvm: unknown path fails closed to run" microvm true new-component/entry.go

# --- execution_shim category: host build against the published engine -------
for path in execution/execution.go internal/adapter/kubernetes/types.go \
  internal/adapter/kubernetes/client/client.go internal/executor/client/runner.go \
  contracts/gen/go/mecatl/execution/v1/execution.pb.go \
  contracts/gen/go/mecatl/executor/v1/executor.pb.go contracts/go.mod contracts/go.sum \
  go.mod go.sum Taskfile.yml \
  .github/workflows/ci.yml .github/scripts/execution-consumer.sh \
  .github/scripts/relevant-changes.sh; do
  run "execution shim: $path runs" execution_shim true "$path"
done
run "execution shim: engine source alone skips" execution_shim false engine/tool/tool.go
run "execution shim: unrelated code and docs skip" execution_shim false \
  internal/app/build.go cmd/mecated/main.go docs/intro.md

# --- server_skew category: server closure build against the published engine ---
for path in serverkit/server/server.go serverkit/childstore/childstore.go \
  serverkit/agentcredential/holder.go serverkit/go.mod contracts/gen/go/mecatl/v1/mecatl.pb.go \
  mcp/oauthlogin/login.go go.mod go.sum go.work Taskfile.yml \
  .github/workflows/ci.yml .github/scripts/server-consumer.sh \
  .github/scripts/server-consumer_test.sh .github/scripts/relevant-changes.sh; do
  run "server skew: $path runs" server_skew true "$path"
done
# The check builds against the published engine, so engine source cannot change it.
run "server skew: engine source alone skips" server_skew false engine/session/session.go
run "server skew: engine files alone skip" server_skew false \
  engine/port/port.go engine/go.mod engine/CHANGELOG.md
run "server skew: engine plus a server file runs" server_skew true \
  engine/port/port.go serverkit/server/server.go
run "server skew: unrelated code and docs skip" server_skew false \
  cmd/mecated/main.go execution/execution.go docs/intro.md sdk/typescript/src/client.ts

# --- fail-closed / safety across categories ------------------------------------
for cat in go kernel sdk site studio module_publication microvm execution_shim server_skew; do
  run_raw "$cat: empty input fails closed to RUN" "$cat" true ''
  run_raw "$cat: unterminated input fails closed to RUN" "$cat" true 'docs/x.md'
  run "$cat: empty NUL record fails closed to RUN" "$cat" true ''
done

# An unknown category is fail-closed: nothing is provably irrelevant, so RUN.
run "unknown category fails closed to RUN" bogus true docs/x.md

# CI disables rename detection, so both sides of a rename are classified. A rename
# crossing the relevance boundary runs the family.
run "go: rename out of SDK into Go runs" go true sdk/typescript/old.ts internal/new.go
run "sdk: rename out of Go into SDK runs" sdk true internal/old.go sdk/typescript/new.ts
run "studio: rename out of Go into apps runs" studio true internal/old.go apps/server/src/new.ts

# Paths are records, never shell fragments: metacharacters remain one NUL-delimited
# filename and cannot execute anything.
sentinel="$here/relevant-changes-sentinel"
rm -f "$sentinel"
run "go: NUL-delimited unusual filename is safe" go false $'docs/a name;$(touch .github/scripts/relevant-changes-sentinel)\n.md'
if [[ -e "$sentinel" ]]; then
  printf 'FAIL: filename was evaluated as shell code\n'
  fails=$((fails + 1))
else
  printf 'ok: filename was not evaluated as shell code\n'
fi

if [[ "$fails" -ne 0 ]]; then
  printf 'relevant classifier tests: %d failure(s)\n' "$fails"
  exit 1
fi
printf 'relevant classifier tests: all checks passed\n'
