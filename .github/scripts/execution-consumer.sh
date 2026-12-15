#!/bin/sh
# Builds execution/testdata/consumer as an outside host: engine resolves to the
# published version the root go.mod requires.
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
	[ "$module" = github.com/stacklok/mecatl ] || continue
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
