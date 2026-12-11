#!/bin/sh
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
script="$script_dir/check-release-sibling-pins.sh"
if [ -n "${TEST_TMPDIR:-}" ]; then
  mkdir -p "$TEST_TMPDIR"
  work=$(mktemp -d "$TEST_TMPDIR/release-sibling-pins.XXXXXX")
else
  work=$(mktemp -d)
fi
trap 'rm -rf -- "$work"' EXIT

repo="$work/repo"
mkdir "$repo"
git -C "$repo" init -q -b main
git -C "$repo" config user.name test
git -C "$repo" config user.email test@example.com
git -C "$repo" config commit.gpgSign false
git -C "$repo" config tag.gpgSign false
printf 'base\n' >"$repo/file"
git -C "$repo" add file
git -C "$repo" commit -qm base
base=$(git -C "$repo" rev-parse HEAD)
printf 'main\n' >>"$repo/file"
git -C "$repo" commit -qam main
main=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" update-ref refs/remotes/origin/main "$main"
# A commit that never reached main, as a PR branch or release branch would leave.
git -C "$repo" switch -q -c side "$base"
printf 'side\n' >>"$repo/file"
git -C "$repo" commit -qam side
side=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" switch -q main

# The tags a published root release pins, including a nested module path.
git -C "$repo" tag engine/v0.19.0 "$base"
git -C "$repo" tag contracts/gen/go/mecatl/driver/v0.1.1 "$base"
git -C "$repo" tag provider/ssefilter/v0.1.0 "$base"
# Peeled like an annotated tag, the form a release-cut tag can take.
git -C "$repo" tag -a contracts/v0.1.0 -m annotated "$base"

gomod() { cat >"$repo/go.mod"; }
check() { (cd "$repo" && sh "$script"); }
accept() {
  label=$1
  if ! check >"$work/result" 2>&1; then
    printf 'FAIL: rejected %s\n' "$label" >&2
    cat "$work/result" >&2
    exit 1
  fi
}
reject() {
  label=$1
  expected=$2
  if check >"$work/result" 2>&1; then
    printf 'FAIL: accepted %s\n' "$label" >&2
    exit 1
  fi
  if ! grep -Fq -- "$expected" "$work/result"; then
    printf 'FAIL: %s failed for the wrong reason\n' "$label" >&2
    cat "$work/result" >&2
    exit 1
  fi
}

# Every sibling pinned at a published tag, in block and single-line form.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require (
	example.com/other v0.0.0
	github.com/stacklok/mecatl/contracts v0.1.0
	github.com/stacklok/mecatl/contracts/gen/go/mecatl/driver v0.1.1
	github.com/stacklok/mecatl/engine v0.19.0
)

require github.com/stacklok/mecatl/provider/ssefilter v0.1.0 // indirect

replace github.com/stacklok/mecatl/contracts => ./contracts
EOF
accept 'published sibling pins'
grep -Fq '4 checked' "$work/result"

# The placeholder pin the contracts module carries until its first tag: the failure
# this guard exists for. The local replace beside it must not excuse it.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require (
	github.com/stacklok/mecatl/contracts v0.0.0
	github.com/stacklok/mecatl/engine v0.19.0
)

replace github.com/stacklok/mecatl/contracts => ./contracts
EOF
reject 'v0.0.0 sibling pin' 'github.com/stacklok/mecatl/contracts@v0.0.0 is the unpublished placeholder'

# The same pin in a single-line require and as an indirect requirement.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/contracts v0.0.0
EOF
reject 'single-line v0.0.0 pin' 'contracts@v0.0.0'
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.0

require (
	github.com/stacklok/mecatl/provider/ssefilter v0.0.0 // indirect
)
EOF
reject 'indirect v0.0.0 pin' 'ssefilter@v0.0.0'

# A version that looks real but has no nested tag, and a sibling whose only tag
# belongs to another module path.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require (
	github.com/stacklok/mecatl/contracts v0.2.0
	github.com/stacklok/mecatl/engine v0.19.0
)
EOF
reject 'untagged version' 'contracts@v0.2.0 has no nested tag contracts/v0.2.0'
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.1.0
EOF
reject 'tag of another version' 'engine@v0.1.0 has no nested tag engine/v0.1.0'

# One bad pin fails the release even when the others are fine, and every bad pin is named.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require (
	github.com/stacklok/mecatl/contracts v0.0.0
	github.com/stacklok/mecatl/engine v0.19.0
	github.com/stacklok/mecatl/provider/openai v0.3.1
)
EOF
reject 'one bad pin among published ones' 'provider/openai@v0.3.1 has no nested tag'
grep -Fq 'contracts@v0.0.0' "$work/result"

# A clone without tags cannot prove anything: it fails closed.
git -C "$repo" tag -l | while read -r t; do git -C "$repo" tag -d "$t" >/dev/null; done
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.0
EOF
reject 'clone without tags' 'the release checkout must fetch tags'
git -C "$repo" tag engine/v0.19.0 "$base"

# Pseudo-versions have no tag: they pass only for a commit that is on origin/main.
short() { git -C "$repo" rev-parse --short=12 "$1"; }
gomod <<EOF
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.1-0.20260101000000-$(short "$main")
EOF
accept 'pseudo-version on origin/main'
gomod <<EOF
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.1-0.20260101000000-$(short "$side")
EOF
reject 'pseudo-version off origin/main' 'is not a commit on origin/main'
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.1-0.20260101000000-0123456789ab
EOF
reject 'pseudo-version with an unknown revision' 'is not a commit on origin/main'

# Not parsed as requirements: replace and exclude lines (even versioned ones), module
# paths that only share a prefix, other modules at v0.0.0, and comments.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

// require github.com/stacklok/mecatl/contracts v0.0.0
require (
	example.com/other v0.0.0
	github.com/stacklok/mecatl-other/x v0.0.0
	github.com/stacklok/mecatl/engine v0.19.0
)

replace github.com/stacklok/mecatl/contracts v0.0.0 => ./contracts

replace (
	github.com/stacklok/mecatl/driver v0.0.0 => ./driver
)

exclude github.com/stacklok/mecatl/engine v0.0.0
EOF
accept 'replace, exclude, comments and foreign modules'
grep -Fq '1 checked' "$work/result"

# Fail closed on a manifest that gives nothing to check.
gomod <<'EOF'
module github.com/stacklok/mecatl

go 1.27.3

require example.com/other v0.0.0
EOF
reject 'no sibling requirement' 'lists no github.com/stacklok/mecatl/* requirement'
rm "$repo/go.mod"
reject 'missing go.mod' 'no go.mod in the current directory'

printf 'release sibling pin guard tests passed\n'
