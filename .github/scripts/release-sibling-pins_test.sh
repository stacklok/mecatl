#!/bin/sh
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
script="$script_dir/release-sibling-pins.sh"
if [ -n "${TEST_TMPDIR:-}" ]; then
  mkdir -p "$TEST_TMPDIR"
  work=$(mktemp -d "$TEST_TMPDIR/release-sibling-pins.XXXXXX")
else
  work=$(mktemp -d)
fi
trap 'rm -rf -- "$work"' EXIT

export HOME="$work/home" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
mkdir "$HOME"
published="$work/published"
repo="$work/repo"
git init -q -b main "$published"
git -C "$published" -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m base
for tag in agentdef/v0.1.0 engine/v0.19.0 engine/v0.20.0-rc.1 identitybroker/v0.1.0 v0.0.52; do
  git -C "$published" tag "$tag"
done
# The candidate checkout is shallow and has no local tags, like the release preflight.
git clone -q --depth 1 --no-tags "file://$published" "$repo"
[ -z "$(git -C "$repo" tag)" ]

manifest() {
  cat >"$repo/go.mod"
}
output="$work/output"
run_ok() {
  (cd "$repo" && sh "$script") >"$output" 2>&1 || {
    echo "unexpectedly refused: $1" >&2
    cat "$output" >&2
    exit 1
  }
}
run_fail() {
  if (cd "$repo" && sh "$script") >"$output" 2>&1; then
    echo "unexpectedly accepted: $1" >&2
    exit 1
  fi
  shift
  for expected in "$@"; do
    grep -F -- "$expected" "$output" >/dev/null || {
      echo "missing '$expected' in refusal:" >&2
      cat "$output" >&2
      exit 1
    }
  done
}

manifest <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.0 // single-line form

require (
	example.com/thirdparty v0.0.0
	github.com/stacklok/mecatl-lookalike v0.0.0
	github.com/stacklok/mecatl/identitybroker v0.1.0
)

require (
	github.com/stacklok/mecatl/agentdef v0.1.0 // indirect
)

// require github.com/stacklok/mecatl/commented v0.0.0
replace github.com/stacklok/mecatl/identitybroker v0.0.0 => ./identitybroker

replace github.com/stacklok/mecatl/engine => ./engine
EOF
run_ok 'published sibling tags, third-party and lookalike placeholders, replacements'
grep -F 'every github.com/stacklok/mecatl/* requirement is a published tag' "$output" >/dev/null

# The unpublished-module placeholder is refused even though a replace satisfies it locally.
sed 's|mecatl/identitybroker v0.1.0|mecatl/identitybroker v0.0.0|' "$repo/go.mod" >"$work/go.mod"
mv "$work/go.mod" "$repo/go.mod"
run_fail 'v0.0.0 placeholder' \
  'requires github.com/stacklok/mecatl/identitybroker@v0.0.0' \
  'unpublished-module placeholder' 'docs/module-publication.md'

# An indirect requirement breaks an importing host just the same.
manifest <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/agentdef v0.0.0 // indirect
EOF
run_fail 'indirect v0.0.0 placeholder' 'github.com/stacklok/mecatl/agentdef@v0.0.0'

# Versions with no published nested tag are refused, including a root-level tag
# that only collides with the nested version.
for version in v0.9.9 v0.0.52; do
  manifest <<EOF
module github.com/stacklok/mecatl

require github.com/stacklok/mecatl/engine $version
EOF
  run_fail "untagged $version" "github.com/stacklok/mecatl/engine@$version" "no published tag engine/$version found on origin"
done

# Pseudo-versions and untagged prereleases never name a published tag.
for version in v0.0.0-20260101000000-aaaaaaaaaaaa v0.19.1-0.20260101000000-aaaaaaaaaaaa v0.20.0-rc.2; do
  manifest <<EOF
module github.com/stacklok/mecatl

require (
	github.com/stacklok/mecatl/engine $version
)
EOF
  run_fail "untagged $version" "github.com/stacklok/mecatl/engine@$version" "no published tag engine/$version found on origin"
done

# A published prerelease tag is a published tag.
manifest <<'EOF'
module github.com/stacklok/mecatl

require github.com/stacklok/mecatl/engine v0.20.0-rc.1
EOF
run_ok 'published prerelease tag'

# Text that is not a module version is refused before any tag lookup.
manifest <<'EOF'
module github.com/stacklok/mecatl

require github.com/stacklok/mecatl/engine v0.*
EOF
run_fail 'glob-shaped version' 'github.com/stacklok/mecatl/engine@v0.*' 'not a module version'

# Every offending requirement is reported, not only the first.
manifest <<'EOF'
module github.com/stacklok/mecatl

require (
	github.com/stacklok/mecatl/identitybroker v0.0.0
	github.com/stacklok/mecatl/engine v0.19.0
	github.com/stacklok/mecatl/adapters v0.9.9
)
EOF
run_fail 'multiple offenders' 'identitybroker@v0.0.0' 'adapters@v0.9.9'

# A tag lookup that cannot reach the remote fails closed.
manifest <<'EOF'
module github.com/stacklok/mecatl

require github.com/stacklok/mecatl/engine v0.19.0
EOF
git -C "$repo" remote set-url origin "file://$work/missing"
run_fail 'unreachable remote' 'no published tag engine/v0.19.0 found on origin'
git -C "$repo" remote set-url origin "file://$published"
run_ok 'restored remote'

# An explicit manifest path and remote are honored.
cp "$repo/go.mod" "$work/explicit.mod"
git -C "$repo" remote add mirror "file://$work/missing"
if (cd "$repo" && RELEASE_PINS_REMOTE=mirror sh "$script" "$work/explicit.mod") >"$output" 2>&1; then
  echo 'unexpectedly accepted: explicit remote without tags' >&2
  exit 1
fi
(cd "$repo" && sh "$script" "$work/explicit.mod") >/dev/null 2>&1
run_fail_missing() {
  if (cd "$repo" && sh "$script" "$work/absent.mod") >/dev/null 2>&1; then
    echo 'unexpectedly accepted: missing manifest' >&2
    exit 1
  fi
}
run_fail_missing

echo "release-sibling-pins tests passed"
