#!/bin/sh
set -eu

root=$(git rev-parse --show-toplevel)
cd "$root"
command -v jq >/dev/null 2>&1 || { echo 'module publication check requires jq' >&2; exit 1; }
git rev-parse --verify refs/remotes/origin/main >/dev/null 2>&1 || {
  echo 'module publication check requires a fetched origin/main' >&2
  exit 1
}

actual_main=$(git rev-parse refs/remotes/origin/main)
tag_main=$actual_main
tag_main_name=origin/main
prospective_main=
pr_head=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --prospective-main|--pr-head)
      [ "$#" -ge 2 ] || { echo "missing value for $1" >&2; exit 1; }
      case "$2" in
        *[!0-9a-f]*|'') echo "$1 requires a full commit SHA" >&2; exit 1 ;;
      esac
      [ "${#2}" -eq 40 ] || { echo "$1 requires a full commit SHA" >&2; exit 1; }
      case "$1" in
        --prospective-main) prospective_main=$2 ;;
        --pr-head) pr_head=$2 ;;
      esac
      shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 1 ;;
  esac
done
if [ -n "$prospective_main$pr_head" ]; then
  # The event merge SHA is authoritative; base.sha may lag a regenerated merge.
  [ -n "$prospective_main" ] && [ -n "$pr_head" ] &&
    [ "$(git rev-parse HEAD)" = "$prospective_main" ] &&
    parents=$(git show -s --format=%P "$prospective_main") &&
    merge_base=${parents%% *} &&
    [ "$parents" = "$merge_base $pr_head" ] &&
    git merge-base --is-ancestor "$merge_base" "$actual_main" || {
    echo 'prospective main must be the checked-out two-parent merge of fetched main history and reviewed PR head' >&2
    exit 1
  }
  tag_main=$prospective_main
  tag_main_name="origin/main's validated prospective merge"
fi

# Canonical tags may enter main through the reviewed PR merge. Untagged
# pseudo-versions must already belong to actual main, never just a PR head.
check_requirements() {
  manifest=$1
  manifest_json=$(go mod edit -json "$manifest")
  requirements=$(printf '%s\n' "$manifest_json" | jq -r '.Require[]? | select(.Path | startswith("github.com/stacklok/mecatl/")) | [.Path, .Version] | @tsv')
  [ -n "$requirements" ] || return 0
  printf '%s\n' "$requirements" | while IFS="$(printf '\t')" read -r module version; do
    nested=${module#github.com/stacklok/mecatl/}
    ancestry=$tag_main
    ancestry_name=$tag_main_name
    if commit=$(git -C "$root" rev-parse -q --verify "refs/tags/$nested/$version^{commit}" 2>/dev/null); then
      :
    else
      ancestry=$actual_main
      ancestry_name=origin/main
      case "$version" in
        v*.*.*-*-*) revision=${version##*-} ;;
        *) echo "$manifest: $module@$version has no published nested tag" >&2; exit 1 ;;
      esac
      commit=$(git -C "$root" rev-parse -q --verify "$revision^{commit}" 2>/dev/null) || {
        echo "$manifest: $module@$version is neither a published nested tag nor a known commit" >&2
        exit 1
      }
    fi
    git -C "$root" merge-base --is-ancestor "$commit" "$ancestry" || {
      echo "$manifest: $module@$version is not on $ancestry_name (squash-merge risk)" >&2
      exit 1
    }
  done
}
check_requirements engine/go.mod
check_requirements internal/adaptersupport/go.mod
check_requirements contracts/go.mod
check_requirements contracts/gen/go/mecatl/driver/go.mod
check_requirements adapters/go.mod
check_requirements identitybroker/go.mod
check_requirements serverkit/go.mod

# MODULE_PUBLICATION_VERSION checks that tag of one module instead of its pin.
selected=${MODULE_PUBLICATION_MODULE:-adapters}
case "$selected" in
  adapters|serverkit) ;;
  *) echo "MODULE_PUBLICATION_MODULE must be adapters or serverkit, not $selected" >&2; exit 1 ;;
esac

# A checkout's go.work, replace directives, and warmed cache must not provide
# evidence for a published module. Go may fetch only from the public proxy.
work=$(mktemp -d "${TMPDIR:-/tmp}/module-publication.XXXXXXXX")
# Extracted module files are read-only; restore owner write before cleanup.
trap 'chmod -R u+w "$work"; rm -rf "$work"' EXIT

pinned_version() {
  go mod edit -json "$1" | jq -r --arg path "github.com/stacklok/mecatl/$2" '.Require[]? | select(.Path == $path) | .Version'
}

# Root and integration/microvm consume the module at the same tag on main, and an
# outside module compiles the listed packages of that tag from the public proxy.
check_published() {
  published=$1
  shift
  pin=$(pinned_version go.mod "$published")
  integration=$(pinned_version integration/microvm/go.mod "$published")
  [ -n "$pin" ] && [ "$pin" = "$integration" ] || {
    echo "root and microVM integration must pin the same published $published version" >&2
    exit 1
  }
  # Before its first publication a module is pinned at the v0.0.0 placeholder
  # with a local replace, and has no tag; the publication run raises the pins.
  # Once any tag of the module exists, v0.0.0 fails below like any untagged pin.
  if [ "$pin" = v0.0.0 ] && [ -z "$(git -C "$root" tag -l "$published/v*")" ]; then
    if [ "$published" != "$selected" ] || [ -z "${MODULE_PUBLICATION_VERSION:-}" ]; then
      echo "$published is not published yet (v0.0.0 placeholder, no $published/v* tag): public proof skipped" >&2
      return 0
    fi
  fi
  want=$pin
  if [ "$published" = "$selected" ]; then
    want=${MODULE_PUBLICATION_VERSION:-$pin}
  fi
  for candidate in "$pin" "$want"; do
    commit=$(git -C "$root" rev-parse -q --verify "refs/tags/$published/$candidate^{commit}" 2>/dev/null) || {
      echo "$published/$candidate has no published nested tag" >&2
      exit 1
    }
    git -C "$root" merge-base --is-ancestor "$commit" "$tag_main" || {
      echo "$published/$candidate is not on $tag_main_name (squash-merge risk)" >&2
      exit 1
    }
  done
  consumer=$work/$published/consumer
  mkdir -p "$consumer" "$work/$published/cache"
  cat > "$consumer/go.mod" <<EOF
module example.com/mecatl-module-publication-check

go 1.27

require github.com/stacklok/mecatl/$published $want
EOF
  {
    printf 'package publicationcheck\n\nimport (\n'
    for suffix in "$@"; do
      printf '    _ "github.com/stacklok/mecatl/%s%s"\n' "$published" "$suffix"
    done
    printf ')\n'
  } > "$consumer/smoke_test.go"
  (
    cd "$consumer"
    export GOWORK=off GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
    export GOPRIVATE=none GONOPROXY=none GONOSUMDB=none GOMODCACHE="$work/$published/cache"
    GOFLAGS=-mod=mod go mod tidy
    published_mod=$(GOFLAGS=-mod=readonly go list -m -f '{{.GoMod}}' "github.com/stacklok/mecatl/$published")
    check_requirements "$published_mod"
    GOFLAGS=-mod=readonly go test ./...
  )
}
check_published adapters /grpcdriver /jsonlstore /redisstore
check_published serverkit /server
