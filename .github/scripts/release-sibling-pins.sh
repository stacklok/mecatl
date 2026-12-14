#!/bin/sh
# Refuse a root application release whose go.mod requires a sibling
# github.com/stacklok/mecatl/... module at a version that has no published
# nested tag (for example the v0.0.0 placeholder of an unpublished module).
# Local replace directives satisfy those requirements in this checkout, but a
# host importing the tagged root ignores them: its `go list -m all` would fail
# with "unknown revision". Publish the module and merge its adoption PR first.
#
# Usage: release-sibling-pins.sh [GO_MOD]   (default: go.mod at the repo root)
# RELEASE_PINS_REMOTE selects the remote holding published tags (default origin).
# Tags are read with ls-remote, so shallow tagless checkouts work; any lookup
# failure refuses the release.
set -eu

root=$(git rev-parse --show-toplevel)
manifest=${1:-$root/go.mod}
remote=${RELEASE_PINS_REMOTE:-origin}
prefix=github.com/stacklok/mecatl/
guide=docs/module-publication.md

[ -f "$manifest" ] || { echo "release sibling pins: missing $manifest" >&2; exit 1; }

# Emit "path version" for every require directive, single-line or block form,
# indirect or not. Replace, exclude, and retract directives are ignored.
requirements=$(awk '
  { sub(/\/\/.*/, "") }
  NF == 0 { next }
  block && $1 == ")" { block = 0; next }
  block { print $1, $2; next }
  $1 == "require" && $2 == "(" { block = 1; next }
  $1 == "require" { print $2, $3 }
' "$manifest")

failed=0
for_each() {
  while read -r module version; do
    case "$module" in
      "$prefix"?*) ;;
      *) continue ;;
    esac
    nested=${module#"$prefix"}
    tag=refs/tags/$nested/$version
    if [ "$version" = v0.0.0 ]; then
      reason="v0.0.0 is the unpublished-module placeholder"
    elif ! printf '%s\n' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$'; then
      reason="not a module version"
    elif ! git -C "$root" ls-remote --exit-code --tags "$remote" "$tag" >/dev/null 2>&1; then
      reason="no published tag $nested/$version found on $remote"
    else
      continue
    fi
    echo "release refused: ${manifest#"$root/"} requires $module@$version: $reason." >&2
    echo "  Hosts importing the tagged root cannot resolve it. Publish $nested and merge its" >&2
    echo "  adoption PR before releasing; see $guide." >&2
    failed=1
  done
  [ "$failed" -eq 0 ]
}
printf '%s\n' "$requirements" | for_each
echo "release sibling pins: every $prefix* requirement is a published tag"
