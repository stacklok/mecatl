#!/bin/sh
set -eu

root=$(git rev-parse --show-toplevel)
work=$(mktemp -d "${TMPDIR:-/tmp}/module-publication-fixture.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
repo=$work/repo
mkdir -p "$repo/agentdef" "$repo/engine" "$repo/internal/adaptersupport" "$repo/contracts/gen/go/mecatl/driver" "$repo/adapters" "$repo/identitybroker" "$repo/serverkit" "$repo/integration/microvm" "$work/bin" "$work/home"
export HOME=$work/home GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=Fixture GIT_AUTHOR_EMAIL=fixture@example.com
export GIT_COMMITTER_NAME=Fixture GIT_COMMITTER_EMAIL=fixture@example.com
export GOWORK=off GOTOOLCHAIN=local
unset MODULE_PUBLICATION_VERSION MODULE_PUBLICATION_MODULE
real_go=$(command -v go)
export REAL_GO=$real_go PUBLIC_LOG=$work/public-log FIXTURE_PUBLISHED_MOD=$work/published.mod
export FIXTURE_PUBLISHED_SERVERKIT_MOD=$work/published-serverkit.mod
# Mock only the public Go download/build boundary, not parsing or Git ancestry.
# Each line of the log names the consumer's module (its directory's parent).
cat > "$work/bin/go" <<'EOF'
#!/bin/sh
set -eu
if [ "$1 $2" = 'mod edit' ]; then exec "$REAL_GO" "$@"; fi
[ "$GOWORK" = off ] && [ "$GOPROXY" = https://proxy.golang.org ]
[ "$GOSUMDB" = sum.golang.org ] && [ "$GOPRIVATE" = none ]
[ "$GONOPROXY" = none ] && [ "$GONOSUMDB" = none ]
[ -d "$GOMODCACHE" ] && [ -z "$(ls -A "$GOMODCACHE")" ]
consumer=$(basename "$(dirname "$PWD")")
printf '%s %s\n' "$consumer" "$*" >> "$PUBLIC_LOG"
case "$1 $2" in
  'mod tidy')
    [ "$GOFLAGS" = -mod=mod ]
    grep '^require ' go.mod | sed "s/^/$consumer /" >> "$PUBLIC_LOG"
    if [ "${FAIL_PUBLIC:-0}" != 0 ]; then echo 'mock public download failure' >&2; exit 1; fi ;;
  'list -m')
    [ "$GOFLAGS" = -mod=readonly ]
    case "$*" in
      *' github.com/stacklok/mecatl/serverkit') printf '%s\n' "$FIXTURE_PUBLISHED_SERVERKIT_MOD" ;;
      *' github.com/stacklok/mecatl/adapters') printf '%s\n' "$FIXTURE_PUBLISHED_MOD" ;;
      *) echo "unexpected module in: $*" >&2; exit 1 ;;
    esac ;;
  'test ./...')
    [ "$GOFLAGS" = -mod=readonly ]
    # The generated smoke test imports exactly the listed packages, each under its module.
    case "$consumer" in
      adapters) suffixes='/grpcdriver /jsonlstore /redisstore' ;;
      serverkit) suffixes='/server' ;;
      *) echo "unexpected consumer: $consumer" >&2; exit 1 ;;
    esac
    want=0
    for suffix in $suffixes; do
      want=$((want + 1))
      grep -Fxq "    _ \"github.com/stacklok/mecatl/$consumer$suffix\"" smoke_test.go || {
        echo "smoke_test.go does not import $consumer$suffix" >&2; exit 1
      }
    done
    [ "$(grep -c '^    _ "' smoke_test.go)" = "$want" ] || { echo "smoke_test.go imports the wrong packages" >&2; exit 1; } ;;
  *) echo "unexpected public Go command: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/go"
export PATH=$work/bin:$PATH

git -C "$repo" init -q
manifest() {
  printf 'module %s\n\ngo 1.27.2\n' "$2" > "$repo/$1"
  if [ "$#" -eq 4 ]; then printf '\nrequire %s %s\n' "$3" "$4" >> "$repo/$1"; fi
}
# consumer_manifest FILE MODULE ADAPTERS SESSION: a root or integration manifest.
consumer_manifest() {
  printf 'module %s\n\ngo 1.27.2\n\nrequire (\n\tgithub.com/stacklok/mecatl/adapters %s\n\tgithub.com/stacklok/mecatl/serverkit %s\n)\n' "$2" "$3" "$4" > "$repo/$1"
}
# pins ADAPTERS [SERVERKIT [INTEGRATION_SERVERKIT]]; serverkit defaults to its published v0.1.0.
pins() {
  consumer_manifest go.mod example.com/root "$1" "${2:-v0.1.0}"
  consumer_manifest integration/microvm/go.mod example.com/microvm "$1" "${3:-${2:-v0.1.0}}"
}
manifest agentdef/go.mod github.com/stacklok/mecatl/agentdef
manifest engine/go.mod github.com/stacklok/mecatl/engine github.com/stacklok/mecatl/agentdef v0.1.0
manifest internal/adaptersupport/go.mod github.com/stacklok/mecatl/internal/adaptersupport
manifest contracts/go.mod github.com/stacklok/mecatl/contracts
manifest contracts/gen/go/mecatl/driver/go.mod github.com/stacklok/mecatl/contracts/gen/go/mecatl/driver
manifest adapters/go.mod github.com/stacklok/mecatl/adapters
manifest identitybroker/go.mod github.com/stacklok/mecatl/identitybroker github.com/stacklok/mecatl/agentdef v0.1.0
manifest serverkit/go.mod github.com/stacklok/mecatl/serverkit github.com/stacklok/mecatl/engine v0.1.0
cp "$repo/serverkit/go.mod" "$FIXTURE_PUBLISHED_SERVERKIT_MOD"
pins v0.1.0
git -C "$repo" add .
tree=$(git -C "$repo" write-tree)
commit() { git -C "$repo" commit-tree "$tree" -m "$@"; }
base=$(commit base)
main=$(commit main -p "$base")
git -C "$repo" update-ref refs/remotes/origin/main "$main"
git -C "$repo" tag v0.2.0 "$base"
git -C "$repo" tag agentdef/v0.1.0 "$base"
# The serverkit module was published earlier, on main, against an older engine.
git -C "$repo" tag engine/v0.1.0 "$base"
git -C "$repo" tag serverkit/v0.1.0 "$base"
git -C "$repo" tag serverkit/v0.1.1 "$base"
pins v0.2.0
manifest adapters/go.mod github.com/stacklok/mecatl/adapters github.com/stacklok/mecatl/engine v0.2.0
git -C "$repo" add .
tree=$(git -C "$repo" write-tree)
engine=$(commit engine-release -p "$base")
adapters=$(commit adapters-release -p "$engine")
head=$(commit adoption-head -p "$adapters")
merge=$(commit prospective-merge -p "$main" -p "$head")
git -C "$repo" tag engine/v0.2.0 "$engine"
git -C "$repo" tag adapters/v0.2.0 "$adapters"
cp "$repo/adapters/go.mod" "$FIXTURE_PUBLISHED_MOD"
git -C "$repo" update-ref HEAD "$merge"

check() { (cd "$repo" && sh "$root/.github/scripts/check-module-publication.sh" "$@"); }
accept() {
  label=$1; shift
  : > "$PUBLIC_LOG"
  if ! check "$@" > "$work/result" 2>&1; then
    printf 'FAIL: %s\n' "$label" >&2; cat "$work/result" >&2; exit 1
  fi
  for consumer in adapters serverkit; do
    grep -q "^$consumer test ./\.\.\.$" "$PUBLIC_LOG" || { echo "$label: $consumer public smoke skipped" >&2; exit 1; }
  done
}
# with NAME=VALUE... COMMAND...: some sh implementations keep an assignment
# written before a function call after the call returns, so scope it here.
with() {
  (
    while [ "$#" -gt 0 ]; do
      case "$1" in
        *=*) export "${1%%=*}=${1#*=}"; shift ;;
        *) break ;;
      esac
    done
    "$@"
  )
}
reject() {
  label=$1; expected=$2; shift 2
  : > "$PUBLIC_LOG"
  if check "$@" > "$work/result" 2>&1; then echo "FAIL: accepted $label" >&2; exit 1; fi
  if [ -n "$expected" ] && ! grep -q "$expected" "$work/result"; then
    printf 'FAIL: %s (wrong failure)\n' "$label" >&2; cat "$work/result" >&2; exit 1
  fi
}
prospective() { "$@" --prospective-main "$merge" --pr-head "$head"; }

prospective accept 'release-branch tags in prospective main'
manifest engine/go.mod github.com/stacklok/mecatl/engine github.com/stacklok/mecatl/agentdef v0.9.9
prospective reject 'unpublished agentdef dependency' 'agentdef@v0.9.9 has no published nested tag'
outside_agentdef=$(commit outside-agentdef -p "$base")
git -C "$repo" tag agentdef/v0.9.9 "$outside_agentdef"
prospective reject 'agentdef outside adoption history' 'agentdef@v0.9.9 is not on'
manifest engine/go.mod github.com/stacklok/mecatl/engine github.com/stacklok/mecatl/agentdef v0.1.0
prospective accept 'published agentdef dependency'
# The contracts module is checked like every other published module's manifest.
manifest contracts/go.mod github.com/stacklok/mecatl/contracts github.com/stacklok/mecatl/engine v0.9.9
prospective reject 'unpublished contracts dependency' 'engine@v0.9.9 has no published nested tag'
manifest contracts/go.mod github.com/stacklok/mecatl/contracts
prospective accept 'contracts manifest without sibling requirements'
# Main can advance after GitHub constructs the event's test merge.
advanced_main=$(commit advanced-main -p "$main")
git -C "$repo" update-ref refs/remotes/origin/main "$advanced_main"
prospective accept 'main advanced since prospective merge creation'
# GitHub can also regenerate the merge while the event's base.sha stays older.
regenerated=$(commit regenerated-merge -p "$advanced_main" -p "$head")
git -C "$repo" update-ref HEAD "$regenerated"
with PR_BASE="$main" accept 'regenerated merge with older event base' --prospective-main "$regenerated" --pr-head "$head"
git -C "$repo" update-ref HEAD "$merge"
git -C "$repo" update-ref refs/remotes/origin/main "$main"
reject 'release-branch tags before adoption' 'not on origin/main'
# Both the direct adapters tag check and nested manifest checks enforce ancestry.
manifest adapters/go.mod github.com/stacklok/mecatl/adapters
reject 'adapters tag before adoption' 'adapters/v0.2.0 is not on origin/main'
manifest adapters/go.mod github.com/stacklok/mecatl/adapters github.com/stacklok/mecatl/engine v0.2.0

# A real merge preserves the exact tagged commits; squash/rebase do not.
git -C "$repo" update-ref refs/remotes/origin/main "$merge"
accept 'actual main merge adoption'
squash=$(commit squash-adoption -p "$main")
rebased_engine=$(commit rebased-engine -p "$main")
rebased_adapters=$(commit rebased-adapters -p "$rebased_engine")
for rewritten in "$squash" "$rebased_adapters"; do
  git -C "$repo" update-ref refs/remotes/origin/main "$rewritten"
  git -C "$repo" update-ref HEAD "$rewritten"
  reject 'squash/rebase adoption' 'not on origin/main'
done
git -C "$repo" update-ref refs/remotes/origin/main "$main"
git -C "$repo" update-ref HEAD "$merge"

reject 'missing PR head' 'prospective main must' --prospective-main "$merge"
reject 'missing prospective main' 'prospective main must' --pr-head "$head"
reject 'wrong reviewed PR head' 'prospective main must' --prospective-main "$merge" --pr-head "$adapters"
reject 'revision expression' 'requires a full commit SHA' --prospective-main HEAD --pr-head "$head"
reject 'head revision expression' 'requires a full commit SHA' --prospective-main "$merge" --pr-head HEAD
reject 'missing CLI value' 'missing value' --pr-head
reject 'unknown option' 'unknown argument' --base "$base"
# Reject non-main first parents, incorrect second parents and non-two-parent merges.
outside_base=$(commit outside-base -p "$base")
wrong_base=$(commit wrong-base -p "$outside_base" -p "$head")
reversed=$(commit reversed-parents -p "$head" -p "$main")
octopus=$(commit octopus -p "$main" -p "$head" -p "$base")
for forged in "$base" "$head" "$wrong_base" "$reversed" "$octopus"; do
  git -C "$repo" update-ref HEAD "$forged"
  reject 'forged prospective merge' 'prospective main must' --prospective-main "$forged" --pr-head "$head"
done
reject 'prospective merge not checked out' 'prospective main must' --prospective-main "$merge" --pr-head "$head"
git -C "$repo" update-ref HEAD "$merge"
git -C "$repo" update-ref refs/remotes/origin/main "$base"
prospective reject 'main does not contain merge base' 'prospective main must'
unrelated=$(commit unrelated-main)
git -C "$repo" update-ref refs/remotes/origin/main "$unrelated"
prospective reject 'main history unrelated to merge base' 'prospective main must'
git -C "$repo" update-ref refs/remotes/origin/main "$main"

# A pseudo-version on the PR branch is still forbidden even in a valid merge.
short=$(git -C "$repo" rev-parse --short=12 "$engine")
manifest adapters/go.mod github.com/stacklok/mecatl/adapters github.com/stacklok/mecatl/engine "v0.0.0-20260929205240-$short"
prospective reject 'PR-only pseudo-version' 'not on origin/main'
short=$(git -C "$repo" rev-parse --short=12 "$base")
manifest adapters/go.mod github.com/stacklok/mecatl/adapters github.com/stacklok/mecatl/engine "v0.0.0-20260929205240-$short"
prospective accept 'actual main pseudo-version'
manifest adapters/go.mod github.com/stacklok/mecatl/adapters github.com/stacklok/mecatl/engine v0.2.0

git -C "$repo" tag -d engine/v0.2.0 >/dev/null
prospective reject 'root tag substituted for nested tag' 'no published nested tag'
git -C "$repo" tag engine/v0.2.0 "$engine"
git -C "$repo" tag -d adapters/v0.2.0 >/dev/null
prospective reject 'missing adapters tag' 'no published nested tag'
outside=$(commit outside-release -p "$base")
git -C "$repo" tag adapters/v0.2.0 "$outside"
prospective reject 'tag outside prospective history' 'adapters/v0.2.0 is not on origin/main'
git -C "$repo" tag -d adapters/v0.2.0 >/dev/null
git -C "$repo" tag adapters/v0.2.0 "$adapters"
consumer_manifest integration/microvm/go.mod example.com/microvm v0.1.0 v0.1.0
prospective reject 'root/integration pin mismatch' 'must pin the same published adapters version'
pins v0.2.0
with MODULE_PUBLICATION_VERSION=v9.9.9 prospective reject 'override missing tag' 'adapters/v9.9.9 has no published nested tag'
with FAIL_PUBLIC=1 prospective reject 'public download failure' 'mock public download failure'
# Published metadata must pass the same ancestry policy, not only local metadata.
printf '\nrequire github.com/stacklok/mecatl/provider/openai v0.9.9\n' >> "$FIXTURE_PUBLISHED_MOD"
prospective reject 'unpublished dependency in public manifest' 'no published nested tag'
cp "$repo/adapters/go.mod" "$FIXTURE_PUBLISHED_MOD"

# The serverkit module: same pin, tag and public-proxy rules as the adapters.
prospective accept 'serverkit at its pinned tag'
grep -q '^serverkit require github.com/stacklok/mecatl/serverkit v0.1.0$' "$PUBLIC_LOG" ||
  { echo 'serverkit consumer did not require the pinned serverkit tag' >&2; exit 1; }
pins v0.2.0 v0.1.0 v0.1.1
prospective reject 'root/integration serverkit pin mismatch' 'must pin the same published serverkit version'
manifest go.mod example.com/root github.com/stacklok/mecatl/adapters v0.2.0
prospective reject 'root without a serverkit pin' 'must pin the same published serverkit version'
pins v0.2.0
git -C "$repo" tag -d serverkit/v0.1.0 >/dev/null
prospective reject 'missing serverkit tag' 'serverkit/v0.1.0 has no published nested tag'
outside_serverkit=$(commit outside-session -p "$base")
git -C "$repo" tag serverkit/v0.1.0 "$outside_serverkit"
prospective reject 'serverkit tag outside main' 'serverkit/v0.1.0 is not on'
git -C "$repo" tag -d serverkit/v0.1.0 >/dev/null
git -C "$repo" tag serverkit/v0.1.0 "$base"
with MODULE_PUBLICATION_MODULE=serverkit MODULE_PUBLICATION_VERSION=v9.9.9 \
  prospective reject 'serverkit override missing tag' 'serverkit/v9.9.9 has no published nested tag'
with MODULE_PUBLICATION_MODULE=serverkit MODULE_PUBLICATION_VERSION=v0.1.1 prospective accept 'serverkit override'
grep -q '^serverkit require github.com/stacklok/mecatl/serverkit v0.1.1$' "$PUBLIC_LOG" &&
  grep -q '^adapters require github.com/stacklok/mecatl/adapters v0.2.0$' "$PUBLIC_LOG" ||
  { echo 'serverkit override did not select the serverkit tag alone' >&2; exit 1; }
# The default module is adapters: its override must not reach the serverkit pin.
git -C "$repo" tag adapters/v0.1.5 "$base"
with MODULE_PUBLICATION_VERSION=v0.1.5 prospective accept 'adapters override without a module'
grep -q '^adapters require github.com/stacklok/mecatl/adapters v0.1.5$' "$PUBLIC_LOG" &&
  grep -q '^serverkit require github.com/stacklok/mecatl/serverkit v0.1.0$' "$PUBLIC_LOG" ||
  { echo 'adapters override did not select the adapters tag alone' >&2; exit 1; }
# An empty override keeps the pin.
with MODULE_PUBLICATION_MODULE=serverkit MODULE_PUBLICATION_VERSION= prospective accept 'serverkit with an empty override'
grep -q '^serverkit require github.com/stacklok/mecatl/serverkit v0.1.0$' "$PUBLIC_LOG" ||
  { echo 'empty override did not keep the serverkit pin' >&2; exit 1; }
# The override tag is checked against main on its own, apart from the pin.
git -C "$repo" tag serverkit/v0.1.2 "$outside_serverkit"
with MODULE_PUBLICATION_MODULE=serverkit MODULE_PUBLICATION_VERSION=v0.1.2 \
  prospective reject 'serverkit override tag outside main' 'serverkit/v0.1.2 is not on'
git -C "$repo" tag adapters/v0.1.6 "$outside"
with MODULE_PUBLICATION_VERSION=v0.1.6 prospective reject 'adapters override tag outside main' 'adapters/v0.1.6 is not on'
git -C "$repo" tag -d serverkit/v0.1.2 adapters/v0.1.6 >/dev/null
# No serverkit pin in either manifest: both are empty and equal, so only the
# empty-pin test rejects it.
manifest go.mod example.com/root github.com/stacklok/mecatl/adapters v0.2.0
manifest integration/microvm/go.mod example.com/microvm github.com/stacklok/mecatl/adapters v0.2.0
prospective reject 'serverkit pin absent from root and integration' 'must pin the same published serverkit version'
pins v0.2.0
with MODULE_PUBLICATION_MODULE=engine MODULE_PUBLICATION_VERSION=v0.2.0 \
  prospective reject 'unsupported override module' 'MODULE_PUBLICATION_MODULE must be adapters or serverkit'
manifest serverkit/go.mod github.com/stacklok/mecatl/serverkit github.com/stacklok/mecatl/engine v0.9.9
prospective reject 'unpublished serverkit dependency' 'serverkit/go.mod: github.com/stacklok/mecatl/engine@v0.9.9 has no published nested tag'
manifest serverkit/go.mod github.com/stacklok/mecatl/serverkit github.com/stacklok/mecatl/engine v0.1.0
manifest identitybroker/go.mod github.com/stacklok/mecatl/identitybroker github.com/stacklok/mecatl/agentdef v0.9.8
prospective reject 'unpublished identitybroker dependency' 'identitybroker/go.mod: github.com/stacklok/mecatl/agentdef@v0.9.8 has no published nested tag'
manifest identitybroker/go.mod github.com/stacklok/mecatl/identitybroker github.com/stacklok/mecatl/agentdef v0.1.0
printf '\nrequire github.com/stacklok/mecatl/provider/openai v0.9.9\n' >> "$FIXTURE_PUBLISHED_SERVERKIT_MOD"
prospective reject 'unpublished dependency in public serverkit manifest' 'provider/openai@v0.9.9 has no published nested tag'
cp "$repo/serverkit/go.mod" "$FIXTURE_PUBLISHED_SERVERKIT_MOD"
prospective accept 'serverkit restored'

# Before its first publication the module is pinned at the v0.0.0 placeholder
# and has no tag: its public proof is skipped, the adapters proof still runs.
serverkit_tags=$(git -C "$repo" tag -l 'serverkit/v*')
for tag in $serverkit_tags; do git -C "$repo" tag -d "$tag" >/dev/null; done
pins v0.2.0 v0.0.0
: > "$PUBLIC_LOG"
if ! prospective check > "$work/result" 2>&1; then
  echo 'FAIL: unpublished placeholder rejected' >&2; cat "$work/result" >&2; exit 1
fi
grep -q '^adapters test ./\.\.\.$' "$PUBLIC_LOG" && ! grep -q '^serverkit ' "$PUBLIC_LOG" &&
  grep -q 'serverkit is not published yet' "$work/result" ||
  { echo 'unpublished placeholder: wrong public proof' >&2; cat "$work/result" >&2; exit 1; }
pins v0.2.0 v0.0.0 v0.1.0
prospective reject 'placeholder pin mismatch' 'must pin the same published serverkit version'
pins v0.2.0 v0.0.0
with MODULE_PUBLICATION_MODULE=serverkit MODULE_PUBLICATION_VERSION=v0.1.0 \
  prospective reject 'placeholder with a version to check' 'serverkit/v0.0.0 has no published nested tag'
# Once any tag exists, the placeholder is an untagged pin like any other.
git -C "$repo" tag serverkit/v0.1.0 "$base"
prospective reject 'placeholder after the first tag' 'serverkit/v0.0.0 has no published nested tag'
for tag in $serverkit_tags; do git -C "$repo" tag -f "$tag" "$base" >/dev/null; done
pins v0.2.0
prospective accept 'serverkit published again'
short=$(git -C "$repo" rev-parse --short=12 "$engine")
printf 'module github.com/stacklok/mecatl/adapters\n\ngo 1.27.2\n\nrequire github.com/stacklok/mecatl/engine v0.0.0-20260929205240-%s\n' "$short" > "$FIXTURE_PUBLISHED_MOD"
prospective reject 'PR-only pseudo-version in public manifest' 'not on origin/main (squash-merge risk)'
cp "$repo/adapters/go.mod" "$FIXTURE_PUBLISHED_MOD"
git -C "$repo" update-ref -d refs/remotes/origin/main
reject 'missing fetched main' 'requires a fetched origin/main'
git -C "$repo" update-ref refs/remotes/origin/main "$main"

# Parser failures must not silently turn into an empty requirements list.
mkdir "$work/failing-jq"
printf '#!/bin/sh\nexit 42\n' > "$work/failing-jq/jq"
chmod +x "$work/failing-jq/jq"
set +e
(PATH="$work/failing-jq:$PATH" check) > "$work/result" 2>&1
status=$?
set -e
[ "$status" -eq 42 ] || { echo "jq failure produced status $status, want 42" >&2; exit 1; }

echo 'module publication ancestry and public-boundary controls: passed'
