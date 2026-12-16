#!/bin/sh
# Builds the session server's test packages the way they will build in a module of
# their own (#3195): with GOWORK=off, in a throwaway module that holds only
# internal/adapter/server and the root-module packages its non-test build reaches,
# and that requires only the modules those test packages use.
#
# The root-module packages copied are the "repo" lines of
# internal/apicheck/testdata/server_test_closure.txt. TestServerTestImportClosure
# keeps that file equal to what the server's tests reach, and every line in it is
# also reached by the non-test build, so these packages move with the server at
# the cut (#3196). A server test that needs any other root-module package does not
# build here.
#
# The throwaway module keeps the root module's path, so the copied internal/
# imports stay legal and no import line changes; the cut gives the module its own
# path (#3196). The sibling modules of this repository are replaced with their
# checkout, because the server builds against their unreleased APIs until the
# release steps of #3190; the published-tag build is #3196's. Third-party modules
# are required at the versions the workspace selects, from the module cache or the
# proxy GOPROXY names.
#
# A sibling module outside the allowed set below fails the check. The allowed set is
# what the session module may require: the modules its non-test build reaches
# (engine, contracts, identitybroker) and the test-only requirements #3195 decided
# (adapters for jsonlstore and redisstore, authn/oidc), with the modules they bring.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd -P)
module=github.com/stacklok/mecatl
server=internal/adapter/server
closure=$root/internal/apicheck/testdata/server_test_closure.txt
allowed_siblings="
$module/adapters
$module/authn/oidc
$module/contracts
$module/contracts/gen/go/mecatl/driver
$module/engine
$module/identitybroker
$module/internal/adaptersupport
"

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
work=$dir/module

# The modules the server's test packages use, with the versions the workspace
# selects. Modules of this repository are workspace modules and carry no version.
# Each producer writes a file first: POSIX sh has no pipefail, and a failing
# go list or awk at the head of a pipeline would leave an empty list unnoticed.
(cd "$root" && go list -deps -test -f '{{with .Module}}{{.Path}} {{.Version}}{{end}}' "./$server/...") >"$dir/modules.raw"
sort -u "$dir/modules.raw" >"$dir/modules"

# The server, everything below it, and the files of each listed root package
# (not its tests, nor the packages below it, which are not listed).
mkdir -p "$work/$server"
cp -R "$root/$server/." "$work/$server/"
awk '$1 == "repo" { print $2 }' "$closure" >"$dir/packages"
while read -r pkg; do
	mkdir -p "$work/$pkg"
	for file in "$root/$pkg"/*; do
		[ -f "$file" ] || continue
		case "$file" in
		*_test.go) continue ;;
		esac
		cp "$file" "$work/$pkg/"
	done
	echo "server tests standalone: copied root package $pkg" >&2
done <"$dir/packages"

cd "$work"
export GOWORK=off GOFLAGS=-mod=mod
go_version=$(awk '$1 == "go" { print $2; exit }' "$root/go.mod")
printf 'module %s\n\ngo %s\n' "$module" "$go_version" >go.mod
cp "$root/go.sum" go.sum
while read -r path version; do
	[ "$path" = "$module" ] && continue
	case "$path" in
	"$module"/*)
		nested=${path#"$module"/}
		if ! printf '%s\n' "$allowed_siblings" | grep -Fqx -- "$path"; then
			echo "the server's test packages use $path, which the session module may not require" >&2
			exit 1
		fi
		go mod edit -require="$path@v0.0.0" -replace="$path=$root/$nested"
		;;
	*)
		go mod edit -require="$path@$version"
		;;
	esac
done <"$dir/modules"

hint="a server test needs a package this module does not hold: a root-module package that does not move with the server (move the test to internal/serverintegration, or use a module-side fake), or a module the session module may not require"
if ! go vet "./$server/..."; then
	echo "server tests standalone: go vet failed; $hint" >&2
	exit 1
fi
if ! go test -count=1 -c -o "$dir/bin/" "./$server/..."; then
	echo "server tests standalone: the test build failed; $hint" >&2
	exit 1
fi

# The build may add requirements to go.mod; none may be a sibling outside the
# allowed set. (The module graph also holds what the allowed siblings require
# themselves, such as agentdef; those are not the session module's requirements.)
awk '
	{ sub(/\/\/.*/, "") }
	NF == 0 { next }
	block && $1 == ")" { block = 0; next }
	block { print $1; next }
	$1 == "require" && $2 == "(" { block = 1; next }
	$1 == "require" { print $2 }
' go.mod >"$dir/requires"
while read -r path; do
	case "$path" in
	"$module") ;;
	"$module"/*)
		if ! printf '%s\n' "$allowed_siblings" | grep -Fqx -- "$path"; then
			echo "the throwaway go.mod requires $path, which the session module may not require" >&2
			exit 1
		fi
		;;
	esac
done <"$dir/requires"

modules=$(grep -cv "^$module " "$dir/modules" || true)
packages=$(grep -c . "$dir/packages" || true)
echo "server tests standalone: the test packages of $server build with GOWORK=off from $modules required modules and $packages copied root packages" >&2
