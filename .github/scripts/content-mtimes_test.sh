#!/bin/sh
# Offline test for content-mtimes.sh: sh .github/scripts/content-mtimes_test.sh
# Proves the property CI relies on: after a fresh checkout at the same path, a
# `go test` result recorded in an earlier checkout is served from the cache, while
# a content change still re-runs the test.
set -eu
script="$(cd "$(dirname "$0")" && pwd -P)/content-mtimes.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/content-mtimes.XXXXXX")"
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

git_() { git -c user.name=test -c user.email=test@example.invalid -c init.defaultBranch=main "$@"; }
mtime() { perl -e 'print +(stat($ARGV[0]))[9]' "$1"; }

origin="$work/origin"
mkdir -p "$origin/pkg/testdata" "$origin/dir with space"
printf 'module fixture.invalid/m\n\ngo 1.21\n' >"$origin/go.mod"
printf 'package pkg\n' >"$origin/pkg/pkg.go"
cat >"$origin/pkg/pkg_test.go" <<'EOF'
package pkg

import (
	"os"
	"testing"
)

func TestReadsTestdata(t *testing.T) {
	if _, err := os.ReadFile("testdata/input.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir("testdata"); err != nil {
		t.Fatal(err)
	}
}
EOF
printf 'one\n' >"$origin/pkg/testdata/input.txt"
printf 'x\n' >"$origin/dir with space/file name.txt"
ln -s pkg/pkg.go "$origin/link"
git_ -C "$origin" init -q
git_ -C "$origin" add -A
git_ -C "$origin" commit -qm one

checkout="$work/checkout"
fresh() { rm -rf "$checkout"; git_ clone -q "$origin" "$checkout"; sh "$script" "$checkout"; }

# Equal content gets an equal mtime in every checkout, files and directories alike.
fresh
first_file=$(mtime "$checkout/pkg/testdata/input.txt")
first_dir=$(mtime "$checkout/pkg/testdata")
first_spaced=$(mtime "$checkout/dir with space/file name.txt")
sleep 1
fresh
[ "$(mtime "$checkout/pkg/testdata/input.txt")" = "$first_file" ] || fail "file mtime differs across checkouts"
[ "$(mtime "$checkout/pkg/testdata")" = "$first_dir" ] || fail "directory mtime differs across checkouts"
[ "$(mtime "$checkout/dir with space/file name.txt")" = "$first_spaced" ] || fail "spaced path not normalized"
[ "$first_file" -lt "$(($(date +%s) - 86400))" ] || fail "mtime is not in the past"

# Changed content gets a new mtime.
printf 'two\n' >"$origin/pkg/testdata/input.txt"
git_ -C "$origin" commit -qam two
fresh
[ "$(mtime "$checkout/pkg/testdata/input.txt")" != "$first_file" ] || fail "changed content kept its mtime"

# go test serves an unchanged package from the cache across fresh checkouts.
if command -v go >/dev/null 2>&1; then
	export GOCACHE="$work/gocache" GOFLAGS=-mod=mod GOWORK=off GOTOOLCHAIN=local GOPROXY=off
	gotest() { (cd "$checkout" && go test ./pkg); }
	gotest >/dev/null
	fresh
	gotest | grep -q '(cached)' || fail "unchanged package re-ran after a fresh checkout"
	printf 'three\n' >"$origin/pkg/testdata/input.txt"
	git_ -C "$origin" commit -qam three
	fresh
	if gotest | grep -q '(cached)'; then fail "changed testdata was served from the cache"; fi
fi
echo "content-mtimes: ok"
