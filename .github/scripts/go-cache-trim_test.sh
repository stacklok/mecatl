#!/bin/sh
# Offline test for go-cache-trim.sh: sh .github/scripts/go-cache-trim_test.sh
# Proves the property the CI caches rely on: after mark, a job that uses only
# package a and the cmd executable, and trim, both are still served from the
# cache while package b's entries are gone.
set -eu
command -v go >/dev/null 2>&1 || { echo "go-cache-trim: go not on PATH, skipped"; exit 0; }
script="$(cd "$(dirname "$0")" && pwd -P)/go-cache-trim.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/go-cache-trim.XXXXXX")"
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

module="$work/module"
for package in a b; do
	mkdir -p "$module/$package"
	printf 'package %s\n\nfunc Value() int { return 1 }\n' "$package" >"$module/$package/$package.go"
	printf 'package %s\n\nimport "testing"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 1 {\n\t\tt.Fatal("value")\n\t}\n}\n' \
		"$package" >"$module/$package/${package}_test.go"
done
mkdir -p "$module/cmd"
printf 'package main\n\nfunc main() { println("ok") }\n' >"$module/cmd/main.go"
printf 'module fixture.invalid/m\n\ngo 1.21\n' >"$module/go.mod"

export GOCACHE="$work/gocache" GOFLAGS=-mod=mod GOWORK=off GOTOOLCHAIN=local GOPROXY=off
marker="$work/marker"
gotest() { (cd "$module" && go test "$@"); }
# go run reuses a cached executable (a <hash>-d directory) instead of linking.
links() { (cd "$module" && go run -x ./cmd 2>&1 | grep -c '/link ' || true); }

gotest ./a ./b >/dev/null
links >/dev/null
mkdir -p "$GOCACHE/fuzz/keep"
: >"$GOCACHE/fuzz/keep/corpus-d"
sh "$script" mark "$GOCACHE" "$marker" >/dev/null
gotest ./a | grep -q '(cached)' || fail "package a was not cached before the trim"
[ "$(links)" = 0 ] || fail "the executable was not cached before the trim"
sh "$script" trim "$GOCACHE" "$marker" >/dev/null
[ -f "$GOCACHE/trim.txt" ] || fail "trim.txt was removed"
[ -f "$GOCACHE/fuzz/keep/corpus-d" ] || fail "fuzz/ was trimmed"
gotest ./a | grep -q '(cached)' || fail "used package a lost its cached result"
[ "$(links)" = 0 ] || fail "used executable was trimmed"
if gotest ./b | grep -q '(cached)'; then fail "unused package b kept its cached result"; fi

# Cold start: a restore miss leaves no cache; mark, a build, and trim keep it all.
export GOCACHE="$work/cold-cache"
sh "$script" mark "$GOCACHE" "$work/cold-marker" >/dev/null
gotest ./a >/dev/null
sh "$script" trim "$GOCACHE" "$work/cold-marker" >/dev/null || fail "trim failed after a cold start"
gotest ./a | grep -q '(cached)' || fail "cold-start build lost its cached result"

# Trimming an absent cache is not an error; a missing marker is.
sh "$script" trim "$work/absent" "$marker" >/dev/null || fail "missing cache failed"
if sh "$script" trim "$GOCACHE" "$work/no-marker" 2>/dev/null; then fail "missing marker passed"; fi
echo "go-cache-trim: ok"
