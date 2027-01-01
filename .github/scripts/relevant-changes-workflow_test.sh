#!/usr/bin/env bash
# Offline contract test for the Linux job-family cost gating in ci.yml. Each Go /
# SDK-frontend / Docusaurus-site job family must be gated on its path-relevance
# flag, the flags must be computed fail-closed from the trusted base-ref
# classifier, and the required-check aggregators (test, lint) must tolerate the
# legitimate skips those flags introduce — otherwise a non-Go PR is blocked.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
workflow="$root/.github/workflows/ci.yml"
failures=0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  failures=$((failures + 1))
}

require() {
  local text="$1" message="$2"
  if ! grep -Fq "$text" "$workflow"; then
    fail "$message"
  fi
}

# Print the single-line `if:` of a named job (from its `  <name>:` header down to
# the next top-level job header). Every gated job here uses a single-line `if:`.
job_if() {
  awk -v header="  $1:" '
    $0 == header { inj = 1; next }
    inj && /^  [a-zA-Z0-9_-]+:$/ { exit }
    inj && /^    if:/ { print; exit }
  ' "$workflow"
}

# Print a job's whole body (from its `  <name>:` header to the next top-level job
# header). Used to scope an assertion to ONE job when the text it greps for also
# appears in a sibling job (e.g. the identical GO_RELEVANT early-exit in both the
# `test` and `lint` aggregators).
job_block() {
  awk -v header="  $1:" '
    $0 == header { inj = 1; print; next }
    inj && /^  [a-zA-Z0-9_-]+:$/ { exit }
    inj { print }
  ' "$workflow"
}

# Assert a job's `if:` contains (or, with "!", does not contain) a substring.
assert_if() {
  local job="$1" mode="$2" needle="$3" line
  line="$(job_if "$job")"
  if [[ -z "$line" ]]; then
    fail "job '$job' has no single-line if: to classify"
    return
  fi
  case "$mode" in
    has)
      if ! grep -Fq "$needle" <<<"$line"; then
        fail "job '$job' if: must contain \"$needle\" (got: $line)"
      fi
      ;;
    hasnot)
      if grep -Fq "$needle" <<<"$line"; then
        fail "job '$job' if: must NOT contain \"$needle\" (got: $line)"
      fi
      ;;
  esac
  return 0
}

# --- classifier script exists --------------------------------------------------
if [[ ! -f "$root/.github/scripts/relevant-changes.sh" ]]; then
  fail 'relevant-changes.sh must exist'
fi

# --- changes job wiring --------------------------------------------------------
require 'go_relevant=true' 'go_relevant must start fail-closed to RUN'
require 'sdk_relevant=true' 'sdk_relevant must start fail-closed to RUN'
require 'site_relevant=true' 'site_relevant must start fail-closed to RUN'
require 'studio_relevant=true' 'studio_relevant must start fail-closed to RUN'
require 'microvm_relevant=true' 'microvm_relevant must start fail-closed to RUN'
require 'go_relevant: ${{ steps.classify.outputs.go_relevant }}' 'go_relevant must be a changes-job output'
require 'sdk_relevant: ${{ steps.classify.outputs.sdk_relevant }}' 'sdk_relevant must be a changes-job output'
require 'site_relevant: ${{ steps.classify.outputs.site_relevant }}' 'site_relevant must be a changes-job output'
require 'studio_relevant: ${{ steps.classify.outputs.studio_relevant }}' 'studio_relevant must be a changes-job output'
require 'microvm_relevant: ${{ steps.classify.outputs.microvm_relevant }}' 'microvm_relevant must be a changes-job output'
require 'relevant_classifier="$RUNNER_TEMP/relevant-changes.sh"' 'trusted classifier must be extracted outside the candidate checkout'
require 'if git show "$base:.github/scripts/relevant-changes.sh" > "$relevant_classifier"; then' 'classifier extraction must read the trusted base ref and stay fail-closed'
require 'git diff --name-only --no-renames -z "$compare_base" "$head" | bash "$relevant_classifier" go)" || go_relevant=true' 'go relevance must use merge-base-to-head no-renames NUL paths and fail closed to RUN'
require 'git diff --name-only --no-renames -z "$compare_base" "$head" | bash "$relevant_classifier" sdk)" || sdk_relevant=true' 'sdk relevance must use merge-base-to-head no-renames NUL paths and fail closed to RUN'
require 'git diff --name-only --no-renames -z "$compare_base" "$head" | bash "$relevant_classifier" site)" || site_relevant=true' 'site relevance must use merge-base-to-head no-renames NUL paths and fail closed to RUN'
require 'git diff --name-only --no-renames -z "$compare_base" "$head" | bash "$relevant_classifier" studio)" || studio_relevant=true' 'studio relevance must use merge-base-to-head no-renames NUL paths and fail closed to RUN'
require 'git diff --name-only --no-renames -z "$compare_base" "$head" | bash "$relevant_classifier" microvm)" || microvm_relevant=true' 'microvm relevance must use merge-base-to-head no-renames NUL paths and fail closed to RUN'
require 'echo "go_relevant=$go_relevant"' 'go_relevant must be written to GITHUB_OUTPUT'
require 'echo "sdk_relevant=$sdk_relevant"' 'sdk_relevant must be written to GITHUB_OUTPUT'
require 'echo "site_relevant=$site_relevant"' 'site_relevant must be written to GITHUB_OUTPUT'
require 'echo "studio_relevant=$studio_relevant"' 'studio_relevant must be written to GITHUB_OUTPUT'
require 'echo "microvm_relevant=$microvm_relevant"' 'microvm_relevant must be written to GITHUB_OUTPUT'
require 'kernel_relevant=true' 'kernel_relevant must start fail-closed to RUN'
require 'kernel_relevant: ${{ steps.classify.outputs.kernel_relevant }}' 'kernel_relevant must be a changes-job output'
require 'git diff --name-only --no-renames -z "$compare_base" "$head" | bash "$relevant_classifier" kernel)" || kernel_relevant=true' 'kernel relevance must use merge-base-to-head no-renames NUL paths and fail closed to RUN'
require 'echo "kernel_relevant=$kernel_relevant"' 'kernel_relevant must be written to GITHUB_OUTPUT'

require 'execution_shim_relevant=true' \
  'execution_shim_relevant must start fail-closed to RUN'
require 'execution_shim_relevant: ${{ steps.classify.outputs.execution_shim_relevant }}' \
  'execution_shim_relevant must be a changes-job output'
require 'execution_shim_relevant="$(git diff --name-only --no-renames -z \' \
  'execution_shim relevance must use no-renames NUL paths'
require '"$compare_base" "$head" | bash "$relevant_classifier" execution_shim)" \' \
  'execution_shim relevance must diff merge-base to head with the trusted classifier'
require '|| execution_shim_relevant=true' 'execution_shim relevance must fail closed to RUN'
require 'echo "execution_shim_relevant=$execution_shim_relevant"' \
  'execution_shim_relevant must be written to GITHUB_OUTPUT'

require 'server_skew_relevant=true' \
  'server_skew_relevant must start fail-closed to RUN'
require 'server_skew_relevant: ${{ steps.classify.outputs.server_skew_relevant }}' \
  'server_skew_relevant must be a changes-job output'
require 'server_skew_relevant="$(git diff --name-only --no-renames -z \' \
  'server_skew relevance must use no-renames NUL paths'
require '"$compare_base" "$head" | bash "$relevant_classifier" server_skew)" \' \
  'server_skew relevance must diff merge-base to head with the trusted classifier'
require '|| server_skew_relevant=true' 'server_skew relevance must fail closed to RUN'
require 'echo "server_skew_relevant=$server_skew_relevant"' \
  'server_skew_relevant must be written to GITHUB_OUTPUT'

# The candidate checkout's classifier must never run (a PR could tamper with it).
if grep -Fq 'bash .github/scripts/relevant-changes.sh' "$workflow" \
  || grep -Fq 'bash "$GITHUB_WORKSPACE/.github/scripts/relevant-changes.sh"' "$workflow"; then
  fail 'candidate-checkout classifier must never execute for path classification'
fi

# Extraction must follow base/head commit validation (reuse of the docs-only gate).
validate_line="$(grep -nF 'git cat-file -e "$head^{commit}"' "$workflow" | head -n 1 | cut -d: -f1 || true)"
extract_line="$(grep -nF 'git show "$base:.github/scripts/relevant-changes.sh" > "$relevant_classifier"' "$workflow" | head -n 1 | cut -d: -f1 || true)"
if [[ -z "$validate_line" || -z "$extract_line" || "$extract_line" -le "$validate_line" ]]; then
  fail 'classifier extraction must follow base/head commit validation'
fi

# --- per-job gating ------------------------------------------------------------
# The remaining Go build/analysis jobs gate on go_relevant; the required test
# context checks changes.result itself, even when no Go tests need running.
for job in build analysis module-lint action-scripts fuzz-smoke api-compat vuln; do
  assert_if "$job" has "needs.changes.outputs.go_relevant == 'true'"
done

# The isolated kernel module's work runs only in the Kernel job and the kernel
# race shards, gated on kernel_relevant; the Go jobs no longer repeat it.
assert_if kernel has "needs.changes.outputs.docs_only != 'true' && needs.changes.outputs.kernel_relevant == 'true'"
assert_if kernel hasnot "go_relevant"
kernel_block="$(job_block kernel)"
for command in 'cd kernel && golangci-lint run --allow-parallel-runners --timeout=10m ./...' 'task kernel:test:standalone' \
  'task kernel:generate:check' 'task kernel:lint:cgo' \
  "go test -count=1 ./internal/apicheck -run '^(TestKernel|TestNoWorkspaceModule|TestSessionHeaderVectorCopiesMatchCanonical|TestGolangciKernelConfigParity)'" \
  'go test -count=1 ./internal/yamlguard' \
  'task test:workspace-sync' \
  'cd kernel && GOWORK=off govulncheck -format json ./...'; do
  grep -Fq "$command" <<<"$kernel_block" || fail "the Kernel job must run: $command"
done
if grep -E 'golangci-lint run.*--config' <<<"$kernel_block" >/dev/null; then
  fail 'the Kernel job must auto-discover kernel/.golangci.yml without --config'
fi
for prefix in TestKernel TestNoWorkspaceModule TestSessionHeaderVectorCopiesMatchCanonical TestGolangciKernelConfigParity; do
  if ! grep -Eq "^func ${prefix}[A-Za-z0-9_]*\\(" "$root"/internal/apicheck/*_test.go; then
    fail "Kernel apicheck -run prefix $prefix matches no test in internal/apicheck/"
  fi
done
# perf.yml must ignore kernel/** on both push and pull_request triggers.
perf_workflow="$root/.github/workflows/perf.yml"
for trigger in push pull_request; do
  trigger_block="$(awk -v t="$trigger" '$0 == "  " t ":" { f=1; next } f && /^  [a-z_]+:/ { exit } f' "$perf_workflow")"
  grep -Fq "      - 'kernel/**'" <<<"$trigger_block" \
    || fail "perf.yml $trigger.paths-ignore must include 'kernel/**'"
done
for job in build module-lint vuln analysis sdk-integration; do
  block="$(job_block "$job")"
  if grep -Eq 'cd kernel|test:kernel-standalone|task lint:cgo$|generate:data' <<<"$block"; then
    fail "$job must leave kernel module work to the Kernel job"
  fi
done
grep -Fq 'run: task test:workspace-sync' <<<"$(job_block build)" \
  || fail 'Build must keep the cross-module workspace-sync check'

# The Test matrix runs the kernel shard for kernel_relevant, the others for
# go_relevant, and one skip shard otherwise (including docs-only).
matrix_expr="shard: \${{ fromJSON(needs.changes.outputs.docs_only != 'true' && (needs.changes.outputs.go_relevant == 'true' && needs.changes.outputs.kernel_relevant == 'true' && '[\"kernel\",\"tui1\",\"tui2\",\"tui3\",\"app\",\"server\",\"root\",\"modules\"]' || needs.changes.outputs.go_relevant == 'true' && '[\"tui1\",\"tui2\",\"tui3\",\"app\",\"server\",\"root\",\"modules\"]' || needs.changes.outputs.kernel_relevant == 'true' && '[\"kernel\"]') || '[\"skip\"]') }}"
test_block="$(job_block test)"
grep -Fq "$matrix_expr" <<<"$test_block" \
  || fail 'the Test matrix must select shards from docs_only, go_relevant, and kernel_relevant'
awk "/name: Download kernel modules for dtogen's offline builds/{getline; if (\$0 ~ /if: matrix\\.shard == 'kernel'/) found=1} END{exit !found}" <<<"$test_block" \
  || fail "Test must download kernel modules on matrix.shard == 'kernel'"
if grep -Fq 'outputs.go_relevant' <<<"$(grep -F 'if:' <<<"$test_block")"; then
  fail 'Test steps must gate on matrix.shard, not go_relevant'
fi

# Publication is a conditional step in Build, not another runner on every PR.
build_block="$(job_block build)"
grep -Fq "if: needs.changes.outputs.module_publication_relevant == 'true'" <<<"$build_block" \
  || fail 'Build must gate the publication step on module_publication_relevant'
grep -Fq "if: needs.changes.outputs.execution_shim_relevant == 'true'" <<<"$build_block" \
  || fail 'Build must gate the execution shim host build on execution_shim_relevant'
grep -Fq 'task test:execution-consumer' <<<"$build_block" \
  || fail 'Build must run the execution shim host build'
grep -Fq "if: needs.changes.outputs.server_skew_relevant == 'true'" <<<"$build_block" \
  || fail 'Build must gate the server consumer check on server_skew_relevant'
grep -Fq 'task test:server-consumer' <<<"$build_block" \
  || fail 'Build must run the server consumer check'
server_step="$(awk '/- name: Build the session server against the published engine/{f=1} f&&/^$/{exit} f' <<<"$build_block")"
grep -Fq 'continue-on-error: true' <<<"$server_step" \
  || fail 'the server consumer check must be advisory (continue-on-error: true)'
# The serverkit module's reference host gates the job: no path classifier, never
# advisory (#3196).
session_step="$(awk '/- name: Run the serverkit module.s reference host/{f=1} f&&/^$/{exit} f' <<<"$build_block")"
grep -Fq 'run: task test:serverkit-consumer' <<<"$session_step" \
  || fail 'Build must run the serverkit module reference host (task test:serverkit-consumer)'
if grep -Eq 'continue-on-error|^        if:' <<<"$session_step"; then
  fail 'the session reference host step must be unconditional and fail the Build job'
fi
grep -Fq 'sh .github/scripts/check-module-publication.sh' <<<"$build_block" \
  || fail 'Build must run the publication checker'
grep -Fq 'sh .github/scripts/check-module-publication_test.sh' <<<"$build_block" \
  || fail 'Build must run the offline publication controls'
grep -Fq 'git fetch --unshallow --tags origin +refs/heads/main:refs/remotes/origin/main' <<<"$build_block" \
  || fail 'Build must fetch actual main ancestry and nested tags before checking pins'
for binding in 'EVENT_NAME: ${{ github.event_name }}' 'PROSPECTIVE_MAIN: ${{ github.sha }}' 'PR_HEAD: ${{ github.event.pull_request.head.sha }}'; do
  grep -Fq "$binding" <<<"$build_block" || fail "publication caller must bind $binding as data"
done
if grep -Eq '^          ref:' <<<"$build_block"; then
  fail 'Build checkout must retain the default GitHub prospective merge ref'
fi

# Execute the actual caller body with inert Git/Go boundaries. Check PR/push
# argument selection and ensure expression-shaped data never becomes shell code.
publication_work=$(mktemp -d "${TMPDIR:-/tmp}/module-publication-caller.XXXXXXXX")
trap 'rm -rf "$publication_work"' EXIT
awk '
  $0 == "      - name: Verify nested module publication" { inpub = 1; next }
  inpub && /^      - / { exit }
  inpub && $0 == "        run: |" { inrun = 1; next }
  inpub && inrun && /^          / { sub(/^          /, ""); print }
' "$workflow" > "$publication_work/run.sh"
[[ -s "$publication_work/run.sh" ]] || fail 'publication caller body must be extractable'
if grep -Fq '${{' "$publication_work/run.sh"; then
  fail 'publication shell must use env, never inline GitHub expressions'
fi
mkdir -p "$publication_work/.github/scripts" "$publication_work/bin"
cat > "$publication_work/.github/scripts/check-module-publication.sh" <<'EOF'
#!/bin/sh
printf 'checker\n' >> "$CALLS"
for arg do printf '<%s>\n' "$arg" >> "$CALLS"; done
EOF
printf '#!/bin/sh\nprintf "controls\\n" >> "$CALLS"\n' > "$publication_work/.github/scripts/check-module-publication_test.sh"
printf '#!/bin/sh\nprintf "fetch\\n" >> "$CALLS"\n' > "$publication_work/bin/git"
chmod +x "$publication_work/bin/git"
for event in pull_request push; do
  calls="$publication_work/$event.calls"
  # These strings are intentionally NOT evaluated by the test shell.
  prospective='$(touch injected-merge)'
  # A stale event base must not be passed as the merge's expected first parent.
  pr_base='$(touch injected-base)'
  pr_head='"; touch injected-head; #'
  if ! (cd "$publication_work" && PATH="$publication_work/bin:$PATH" CALLS="$calls" \
    EVENT_NAME="$event" PROSPECTIVE_MAIN="$prospective" PR_BASE="$pr_base" PR_HEAD="$pr_head" bash run.sh); then
    fail "publication caller failed for $event"
  fi
  printf 'fetch\ncontrols\nchecker\n' > "$publication_work/expected"
  if [[ "$event" == pull_request ]]; then
    printf '<%s>\n' --prospective-main "$prospective" --pr-head "$pr_head" >> "$publication_work/expected"
  fi
  cmp -s "$publication_work/expected" "$calls" || fail "wrong publication arguments for $event"
done
if [[ -e "$publication_work/injected-merge" || -e "$publication_work/injected-base" || -e "$publication_work/injected-head" ]]; then
  fail 'publication caller evaluated untrusted env as shell code'
fi

# The pure-TypeScript SDK unit job gates on sdk_relevant ALONE (no go, no
# docs_only — sdk_relevant already implies a non-docs, TS/contract change).
assert_if sdk has "needs.changes.outputs.sdk_relevant == 'true'"
assert_if sdk hasnot "go_relevant"
assert_if sdk hasnot "docs_only"

# The SDK jobs that build/spawn mecated gate on go OR sdk relevance.
for job in sdk-integration sdk-deno sdk-browser slack-bot-example; do
  assert_if "$job" has "needs.changes.outputs.go_relevant == 'true' || needs.changes.outputs.sdk_relevant == 'true'"
done

# The shared mecated job feeds every Linux suite that spawns the daemon, so its
# gate must cover each consumer's gate; a narrower one would skip a consumer.
assert_if mecated has "needs.changes.outputs.go_relevant == 'true' || needs.changes.outputs.sdk_relevant == 'true' || needs.changes.outputs.studio_relevant == 'true'"
assert_if mecated has "needs.changes.outputs.docs_only != 'true'"
for job in sdk-integration sdk-deno sdk-browser slack-bot-example studio studio-browser; do
  block="$(job_block "$job")"
  grep -Fq 'needs: [changes, mecated]' <<<"$block" || fail "$job must need the shared mecated job"
  grep -Fq "MECATL_PREBUILT_MECATED: '1'" <<<"$block" || fail "$job must use the shared mecated binary"
  grep -Fq 'name: mecated-linux-amd64' <<<"$block" || fail "$job must download the shared mecated binary"
done

# The Docusaurus build gates on site_relevant ALONE — deliberately no docs_only
# guard, so a user-docs/ content change (which IS docs-only) still rebuilds it.
assert_if user-docs has "needs.changes.outputs.site_relevant == 'true'"
assert_if user-docs hasnot "docs_only"

# The Mecatl Studio job gates on studio_relevant OR go_relevant (plus the
# docs_only guard — an apps/README.md-only change is docs-only and needs no Node
# run): its integration suite drives the BFF against the current bin/mecated,
# so a daemon change can break it. Studio builds the checked-out SDK, but
# studio_relevant already covers sdk/typescript/*, so the job needs no separate
# sdk_relevant term.
# The browser journeys are split into a sibling job on the same gate.
for job in studio studio-browser; do
  assert_if "$job" has "needs.changes.outputs.studio_relevant == 'true' || needs.changes.outputs.go_relevant == 'true'"
  assert_if "$job" has "needs.changes.outputs.docs_only != 'true'"
  assert_if "$job" hasnot "sdk_relevant"
done

# The Studio jobs are aggregated so a wrongly skipped or failed one turns the
# gate red, the same way lint and user-docs-gate guard their jobs.
sg="$(job_block studio-gate)"
if [[ -z "$sg" ]]; then
  fail 'a studio-gate aggregator must exist for the split Studio jobs'
else
  grep -Fq 'if: always()' <<<"$sg" || fail 'studio-gate must run with if: always()'
  grep -Fq 'needs: [changes, studio, studio-browser]' <<<"$sg" \
    || fail 'studio-gate must need every Studio job'
  sg_results="$(sed -n '/results=(/,/)/p' <<<"$sg")"
  for result in STUDIO_RESULT STUDIO_BROWSER_RESULT; do
    grep -Fq "$result" <<<"$sg_results" \
      || fail "studio-gate must check $result"
  done
fi

# The opt-in MicroVM build and lint steps still use the dedicated relevance
# output; its standalone tests run in the Test job's per-module GOWORK=off suite.
for job in build module-lint; do
  grep -Fq "if: needs.changes.outputs.microvm_relevant == 'true'" <<<"$(job_block "$job")" \
    || fail "$job must gate its microVM step on microvm_relevant"
done

# --- lint aggregator tolerates non-Go skips ------------------------------------
lint_block="$(job_block lint)"
if ! grep -Fq 'if [[ "$GO_RELEVANT" != true ]]; then' <<<"$lint_block"; then
  fail 'the lint aggregator must branch on go_relevant for a non-Go change'
fi
grep -Fq 'needs: [changes, analysis, module-lint, action-scripts]' <<<"$lint_block" \
  || fail 'the lint aggregator must need every analysis job'
lint_results="$(sed -n '/results=(/,/)/p' <<<"$lint_block")"
for result in ANALYSIS_RESULT MODULE_LINT_RESULT ACTION_SCRIPTS_RESULT; do
  grep -Fq "$result" <<<"$lint_results" || fail "the lint aggregator must check $result"
done

# The Docusaurus build is a required check gated directly on site_relevant, and a
# job skipped via `if:` reports as success for branch protection. It therefore
# needs an always() aggregator (like test/lint) so a classifier bug that wrongly
# marks a content change site-irrelevant cannot let the gate go green unbuilt.
udg="$(job_block user-docs-gate)"
if [[ -z "$udg" ]]; then
  fail 'a user-docs-gate aggregator must exist to protect the site build required check'
else
  grep -Fq 'if: always()' <<<"$udg" || fail 'user-docs-gate must run with if: always()'
  grep -Fq 'needs: [changes, user-docs]' <<<"$udg" || fail 'user-docs-gate must need [changes, user-docs]'
  grep -Fq 'SITE_RELEVANT: ${{ needs.changes.outputs.site_relevant }}' <<<"$udg" \
    || fail 'user-docs-gate must read site_relevant'
  grep -Fq 'non-site-relevant user-docs job was not skipped' <<<"$udg" \
    || fail 'user-docs-gate must require user-docs skipped for a non-site change'
  grep -Fq 'USER_DOCS_RESULT" != success' <<<"$udg" \
    || fail 'user-docs-gate must require user-docs success for a site-relevant change'
fi

# The path classifiers decide which jobs run, so their self-tests must live in the
# always-run `changes` job, not a flag-gated Go job.
changes_block="$(job_block changes)"
grep -Fq 'bash .github/scripts/relevant-changes_test.sh' <<<"$changes_block" \
  || fail 'the changes job must run relevant-changes_test.sh (always-run, not flag-gated)'
grep -Fq 'bash .github/scripts/relevant-changes-workflow_test.sh' <<<"$changes_block" \
  || fail 'the changes job must run relevant-changes-workflow_test.sh (always-run, not flag-gated)'

if [[ "$failures" -ne 0 ]]; then
  exit 1
fi
printf 'Linux job-family cost-gating workflow wiring: all checks passed\n'
