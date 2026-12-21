#!/bin/sh
# Builds execution/testdata/consumer as an outside host: engine resolves to the
# published version the root go.mod requires. A sibling module the root pins at the
# untagged placeholder v0.0.0 (contracts or serverkit, before their first tag) resolves
# to the checkout instead, because no proxy can serve it. Any other sibling pinned at
# v0.0.0 still fails the `go list -m all` below.
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd -P)
engine=github.com/stacklok/mecatl/engine
required=$(cd "$root" && GOWORK=off go list -m -f '{{.Version}}' "$engine")
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT INT TERM
cp "$root/execution/testdata/consumer/main.go" "$dir/"
cd "$dir"
export GOWORK=off GOFLAGS=
go mod init example.test/consumer >/dev/null 2>&1
go mod edit \
	-require=github.com/stacklok/mecatl@v0.0.0 \
	-replace=github.com/stacklok/mecatl="$root"
# Go ignores the root's own replace directives when the root is a dependency, so the
# contracts and serverkit modules, which the root pins at the placeholder v0.0.0 until
# their first tag, have to be replaced here. Only these two: a different sibling at
# v0.0.0 must fail the `go list -m all` below. Once the root pins a real version of a
# module this adds nothing for it.
for nested in contracts serverkit; do
	placeholder=github.com/stacklok/mecatl/$nested
	if [ "$(cd "$root" && GOWORK=off go list -m -f '{{.Version}}' "$placeholder")" = v0.0.0 ]; then
		go mod edit -replace="$placeholder=$root/$nested"
	fi
done
go mod tidy
# A host loads the root's whole requirement graph. A sibling module the root
# still requires at an untagged version (such as v0.0.0) fails here, even when
# the build never needs it, because the host ignores the root's replaces.
go list -m all >/dev/null
selected=$(go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}}{{end}}' "$engine")
if [ "$selected" != "$required" ]; then
	echo "consumer selected $engine $selected; root go.mod requires $required" >&2
	exit 1
fi
go build ./...
go vet ./...

# relevant-changes.sh execution_shim lists this closure.
go list -deps -f '{{with .Module}}{{.Path}} {{end}}{{.ImportPath}}' . >"$dir/deps"
while read -r module pkg; do
	# The root module and the contracts module, whose packages used to be the root's.
	case "$module" in
	github.com/stacklok/mecatl | github.com/stacklok/mecatl/contracts) ;;
	*) continue ;;
	esac
	case "${pkg#github.com/stacklok/mecatl/}" in
	execution | internal/adapter/kubernetes | internal/adapter/kubernetes/client) ;;
	internal/executor/client) ;;
	contracts/gen/go/mecatl/execution/v1 | contracts/gen/go/mecatl/executor/v1) ;;
	*)
		echo "execution shim closure reaches $pkg; widen execution_shim" >&2
		exit 1
		;;
	esac
done <"$dir/deps"
