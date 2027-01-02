#!/bin/sh
# Builds execution/testdata/consumer as an outside host: a throwaway module whose
# path is not under github.com/stacklok/ (so it cannot import internal/ packages),
# with GOWORK=off, that requires the root module through a replace to the checkout.
# Go ignores the root's own replace directives when the root is a dependency, so
# where the other repository modules come from is decided here.
#
# EXECUTION_CONSUMER_SIBLINGS picks where those modules come from:
# - checkout (the default, and what pull-request CI runs): every
#   github.com/stacklok/mecatl/* module the root go.mod pins, and every one their
#   go.mod files bring in, is replaced with the checkout before anything is
#   resolved, so a new engine or contracts package, or an unpublished sibling pin,
#   still builds. The skew against the published versions is caught at release.
# - published: no sibling is replaced. Every repository module in the host's graph
#   comes from the module proxy at the version the root go.mod pins. Run it on the
#   release path (create-release-pr.yml, create-release-tag.yml): the tagged root is
#   what an outside host imports.
#
# Fails when:
# - the root go.mod does not pin both the engine and contracts modules;
# - (published) a repository module the root pins is selected at another version
#   than root go.mod pins, is pinned at the unpublished placeholder v0.0.0, or any
#   repository sibling module is replaced (the root module itself always is);
# - the program does not build or vet, or its import closure reaches a package
#   outside the execution shim (relevant-changes.sh execution_shim lists it).
#
# Needs network access to the Go module proxy (third-party modules, and the
# repository modules in published mode).
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd -P)
prefix=github.com/stacklok/mecatl
engine=$prefix/engine
contracts=$prefix/contracts

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
export GOWORK=off GOFLAGS=
siblings=${EXECUTION_CONSUMER_SIBLINGS:-checkout}
case "$siblings" in
checkout | published) ;;
*)
	echo "execution consumer: EXECUTION_CONSUMER_SIBLINGS must be checkout or published, not $siblings" >&2
	exit 2
	;;
esac

# The repository modules the root go.mod requires, as "path version", single-line
# or block form, indirect or not. Each producer writes a file first: POSIX sh has
# no pipefail, and a failing go command at the head of a pipeline would leave an
# empty list unnoticed. The root's own replace directives are ignored.
(cd "$root" && go mod edit -print) >"$dir/root.mod"
awk -v p="$prefix/" '
	{ sub(/\/\/.*/, "") }
	NF == 0 { next }
	block && $1 == ")" { block = 0; next }
	block { if (index($1, p) == 1) print $1, $2; next }
	$1 == "require" && $2 == "(" { block = 1; next }
	$1 == "require" && index($2, p) == 1 { print $2, $3 }
' "$dir/root.mod" >"$dir/pins"
for module in "$engine" "$contracts"; do
	if ! grep -q "^$module " "$dir/pins"; then
		echo "execution consumer: the root go.mod does not require $module" >&2
		exit 1
	fi
done
if [ "$siblings" = published ]; then
	while read -r module required; do
		if [ "$required" = v0.0.0 ]; then
			echo "execution consumer: the root go.mod pins $module at the unpublished placeholder v0.0.0; publish it first" >&2
			exit 1
		fi
	done <"$dir/pins"
fi

work=$dir/host
mkdir "$work"
cp "$root/execution/testdata/consumer/main.go" "$work/"
cd "$work"
go mod init example.test/consumer >/dev/null 2>&1
go mod edit \
	-require="$prefix@v0.0.0" \
	-replace="$prefix=$root"

if [ "$siblings" = checkout ]; then
	# Replace before the tidy so the published pins are never resolved: first the
	# root's pins, then whatever their go.mod files bring in, until nothing changes.
	while read -r module required; do
		go mod edit -replace="$module=$root/${module#"$prefix"/}"
	done <"$dir/pins"
	pass=0
	while :; do
		pass=$((pass + 1))
		if ! go list -mod=mod -m -f '{{.Path}}{{if .Replace}} replaced{{end}}' all >"$dir/graph-siblings"; then
			echo "execution consumer: the module graph does not resolve with the repository modules from the checkout" >&2
			exit 1
		fi
		awk -v p="$prefix/" -v s="$prefix" 'index($1, p) == 1 && $1 != s && $2 != "replaced" { print $1 }' \
			"$dir/graph-siblings" >"$dir/to-replace"
		[ -s "$dir/to-replace" ] || break
		if [ "$pass" -gt 5 ]; then
			echo "execution consumer: replacing the repository modules with the checkout did not settle" >&2
			exit 1
		fi
		while read -r module; do
			go mod edit -replace="$module=$root/${module#"$prefix"/}"
		done <"$dir/to-replace"
	done
fi
if ! go mod tidy; then
	echo "execution consumer: go mod tidy failed; the root go.mod or its pins do not resolve for an outside host" >&2
	exit 1
fi
# A host loads the root's whole requirement graph, so in published mode an
# untagged sibling pin (such as v0.0.0) fails here even if the build never needs it.
go list -m all >/dev/null

if [ "$siblings" = published ]; then
	# The slash-ended prefix excludes the root module, which is replaced on purpose.
	# A pin absent from the host's pruned graph is skipped, except engine and contracts.
	go list -m -f '{{.Path}} {{.Version}}{{with .Replace}} => {{.Path}}{{end}}' all >"$dir/graph"
	awk -v p="$prefix/" 'index($1, p) == 1 && $3 == "=>" { print $1, $2, $3, $4 }' "$dir/graph" >"$dir/replaced"
	if [ -s "$dir/replaced" ]; then
		while read -r line; do
			echo "execution consumer: the host replaced a repository sibling: $line" >&2
		done <"$dir/replaced"
		exit 1
	fi
	while read -r module required; do
		selected=$(awk -v m="$module" '$1 == m { print $2 }' "$dir/graph")
		if [ -z "$selected" ]; then
			if [ "$module" = "$engine" ] || [ "$module" = "$contracts" ]; then
				echo "execution consumer: the host's module graph does not hold $module" >&2
				exit 1
			fi
			continue
		fi
		echo "execution consumer: selected $module $selected (go.mod: $required)" >&2
		if [ "$selected" != "$required" ]; then
			echo "execution consumer: the host selected $module $selected; the root go.mod requires $required" >&2
			exit 1
		fi
	done <"$dir/pins"
else
	go list -m -f '{{.Path}}{{with .Replace}} => {{.Path}}{{end}}' all >"$dir/replaced"
	grep "^$prefix/.* => " "$dir/replaced" | sed 's/^/execution consumer: checkout /' >&2 || true
fi

go build ./...
go vet ./...

# relevant-changes.sh execution_shim lists this closure.
go list -deps -f '{{with .Module}}{{.Path}} {{end}}{{.ImportPath}}' . >"$dir/deps"
while read -r module pkg; do
	# The root module and the contracts module, whose packages used to be the root's.
	case "$module" in
	"$prefix" | "$contracts") ;;
	*) continue ;;
	esac
	case "${pkg#"$prefix"/}" in
	execution | internal/adapter/kubernetes | internal/adapter/kubernetes/client) ;;
	internal/executor/client) ;;
	contracts/gen/go/mecatl/execution/v1 | contracts/gen/go/mecatl/executor/v1) ;;
	*)
		echo "execution shim closure reaches $pkg; widen execution_shim" >&2
		exit 1
		;;
	esac
done <"$dir/deps"
