#!/bin/sh
# Builds the serverkit module (serverkit/: the session server and the packages that
# moved with it, #3196), tests included, with GOWORK=off on its own go.mod, in a
# throwaway copy where the sibling modules of this repository are replaced with
# their checkout.
#
# task test:serverkit-standalone runs the same build on serverkit/ itself, against the
# published sibling versions serverkit/go.mod pins; it fails until the engine API the
# server uses is released (#3190, #3197). This check stays green before that: it
# proves that the module's packages and tests build without a workspace, that the
# module graph holds neither the root module nor a sibling the serverkit module may
# not require, and takes the siblings' unreleased APIs from the checkout. The copy
# has the replace lines; serverkit/go.mod never does.
#
# A sibling module outside the allowed set below fails the check. The allowed set is
# what the serverkit module may require: the modules its non-test build reaches
# (engine, contracts, identitybroker), with the modules they bring. The tests that
# need a real store backend (the adapters module) live in internal/serverintegration,
# and the OIDC startup test lives in authn/oidc.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd -P)
prefix=github.com/stacklok/mecatl
allowed_siblings="
$prefix/agentdef
$prefix/contracts
$prefix/engine
$prefix/identitybroker
"

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
work=$dir/serverkit

cp -R "$root/serverkit" "$work"
cd "$work"
export GOWORK=off GOFLAGS=-mod=mod

# The module graph serverkit/go.mod declares, one "path" per line. Each producer
# writes a file first: POSIX sh has no pipefail, and a failing go command at the
# head of a pipeline would leave an empty list unnoticed.
replace_siblings() {
	go list -m -f '{{.Path}}' all >"$dir/graph"
	while read -r path; do
		case "$path" in
		"$prefix/serverkit") ;;
		"$prefix")
			echo "the serverkit module graph holds the root module $prefix; the serverkit module must never require it" >&2
			exit 1
			;;
		"$prefix"/*)
			if ! printf '%s\n' "$allowed_siblings" | grep -Fqx -- "$path"; then
				echo "the serverkit module graph holds $path, which the serverkit module may not require" >&2
				exit 1
			fi
			go mod edit -replace="$path=$root/${path#"$prefix"/}"
			;;
		esac
	done <"$dir/graph"
}

# The direct requirements go.mod declares, one path per line, sorted, written to
# "$dir/$1". GOFLAGS=-mod=mod lets go vet and go test -c add a missing requirement to
# the copy's go.mod and carry on, which would hide a module serverkit/go.mod does not
# declare; the snapshot before the build and the one after it expose that. Indirect
# requirements are left out, so the siblings the graph brings in do not trip it. The
# file is written first for the same pipefail reason as above.
direct_requires() {
	go mod edit -print >"$dir/$1.mod"
	awk '
		/^require \(/ { block = 1; next }
		block && /^\)/ { block = 0; next }
		block && NF >= 2 && $1 !~ /^\/\// && !/\/\/ indirect/ { print $1 }
		!block && /^require / && !/\/\/ indirect/ { print $2 }
	' "$dir/$1.mod" | sort >"$dir/$1"
}
direct_requires direct-before
replace_siblings

hint="the serverkit module's packages or tests need a module serverkit/go.mod does not declare, or one it may not require (run task deps:sync, or move the test that needs a root package to internal/serverintegration)"
if ! go vet ./...; then
	echo "serverkit standalone (checkout siblings): go vet failed; $hint" >&2
	exit 1
fi
if ! go test -count=1 -c -o "$dir/bin/" ./...; then
	echo "serverkit standalone (checkout siblings): the test build failed; $hint" >&2
	exit 1
fi
# The build may have added requirements; check the declared direct ones and the
# graph again.
direct_requires direct-after
if [ -n "$(comm -13 "$dir/direct-before" "$dir/direct-after")" ]; then
	echo "the build added requirements to the copy's go.mod that serverkit/go.mod does not declare: $(comm -13 "$dir/direct-before" "$dir/direct-after" | tr '\n' ' '); $hint" >&2
	exit 1
fi
replace_siblings

modules=$(grep -c . "$dir/graph" || true)
echo "serverkit standalone (checkout siblings): the serverkit module and its tests build with GOWORK=off from a graph of $modules modules" >&2
