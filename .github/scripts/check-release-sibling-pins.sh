#!/bin/sh
# Fails a root release while the root go.mod requires a github.com/stacklok/mecatl/*
# module that an outside host cannot resolve.
#
# Go ignores a dependency's replace directives, so a root release that requires a
# sibling at the placeholder v0.0.0 (kept resolvable here by a local replace) breaks
# `go get github.com/stacklok/mecatl@<tag>` for every outside host. A requirement is
# resolvable when its nested tag <dir>/<version> exists in this clone, or, for a
# pseudo-version, when its revision is a commit on origin/main (the same rule
# check-module-publication.sh applies to the nested manifests).
#
# Run from the root of a checkout of the release commit with its tags fetched: the
# release workflow's guard job clones with fetch-depth 0 and release-tag-guard.sh has
# already read refs/tags/<release tag> from that clone. A missing tag fails closed;
# the script never reaches the network.
set -eu

[ -f go.mod ] || { echo 'check-release-sibling-pins: no go.mod in the current directory' >&2; exit 1; }

# Direct and indirect requirements only. replace/exclude/retract blocks never match.
requirements=$(awk '
  /^[[:space:]]*\/\// { next }
  /^require[[:space:]]*\(/ { inreq = 1; next }
  inreq && /^[[:space:]]*\)/ { inreq = 0; next }
  inreq { path = $1; version = $2 }
  !inreq && /^require[[:space:]]+[^([:space:]]/ { path = $2; version = $3 }
  (inreq || /^require[[:space:]]+[^([:space:]]/) && path ~ /^github\.com\/stacklok\/mecatl\// { print path, version }
' go.mod)

# A root that requires no sibling would mean this parse failed, not that all is well.
[ -n "$requirements" ] || {
  echo 'check-release-sibling-pins: go.mod lists no github.com/stacklok/mecatl/* requirement; refusing to pass' >&2
  exit 1
}

status=0
while read -r module version; do
  nested=${module#github.com/stacklok/mecatl/}
  if [ "$version" = v0.0.0 ]; then
    echo "go.mod: $module@v0.0.0 is the unpublished placeholder; tag $nested/vX.Y.Z and pin it before releasing the root" >&2
    status=1
  elif git rev-parse -q --verify "refs/tags/$nested/$version^{commit}" >/dev/null 2>&1; then
    :
  else
    case "$version" in
      v*.*.*-*-*)
        revision=${version##*-}
        if commit=$(git rev-parse -q --verify "$revision^{commit}" 2>/dev/null) &&
          git merge-base --is-ancestor "$commit" origin/main 2>/dev/null; then
          continue
        fi
        echo "go.mod: $module@$version is not a commit on origin/main and has no nested tag $nested/$version" >&2 ;;
      *)
        echo "go.mod: $module@$version has no nested tag $nested/$version in this clone (the release checkout must fetch tags)" >&2 ;;
    esac
    status=1
  fi
done <<EOF
$requirements
EOF

[ "$status" -eq 0 ] || exit 1
echo "root go.mod pins only published sibling versions ($(printf '%s\n' "$requirements" | wc -l | tr -d ' ') checked)"
