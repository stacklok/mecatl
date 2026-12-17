#!/bin/sh
# Builds and runs session/testdata/consumer, the reference host of the session
# module, as an outside service: a throwaway module whose path is not under
# github.com/stacklok/ (so it cannot import internal/ packages), with GOWORK=off.
# The session module comes from the checkout through a replace, because it has no
# tag yet (#3197); every other module, the engine included, comes from the module
# proxy at the version session/go.mod pins.
#
# Fails when:
# - a repository module the session module requires (engine, contracts,
#   identitybroker) is selected at another version than session/go.mod pins, or is
#   replaced;
# - the module graph holds the root module, or the build closure holds a forbidden
#   module (the root module, ngrok, gopsutil, k8s.io, redis, the MCP SDK, toolhive,
#   toolhive-core);
# - the program does not build or vet, or its last output line is not PASS.
#
# Needs network access to the Go module proxy.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd -P)
prefix=github.com/stacklok/mecatl
# Third-party module path prefixes the host's build closure must not reach. The
# root module is checked by exact path below: its prefix covers every sibling.
forbidden="
github.com/ngrok
github.com/shirou/gopsutil
k8s.io
github.com/redis
github.com/modelcontextprotocol
github.com/stacklok/toolhive
github.com/stacklok/toolhive-core
"

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
export GOWORK=off GOFLAGS=

# The repository modules session/go.mod requires, as "path version", single-line
# or block form, indirect or not. Each producer writes a file first: POSIX sh has
# no pipefail, and a failing go command at the head of a pipeline would leave an
# empty list unnoticed.
(cd "$root/session" && go mod edit -print) >"$dir/session.mod"
if grep -q '^replace' "$dir/session.mod"; then
	echo "session consumer: session/go.mod has a replace directive; the publication tool rejects it" >&2
	exit 1
fi
awk -v p="$prefix/" '
	{ sub(/\/\/.*/, "") }
	NF == 0 { next }
	block && $1 == ")" { block = 0; next }
	block { if (index($1, p) == 1) print $1, $2; next }
	$1 == "require" && $2 == "(" { block = 1; next }
	$1 == "require" && index($2, p) == 1 { print $2, $3 }
' "$dir/session.mod" >"$dir/pins"
if ! grep -q "^$prefix/engine " "$dir/pins"; then
	echo "session consumer: session/go.mod does not require $prefix/engine" >&2
	exit 1
fi

work=$dir/host
mkdir "$work"
cp "$root/session/testdata/consumer/main.go" "$work/"
cd "$work"
go mod init example.test/sessionhost >/dev/null 2>&1
go mod edit \
	-require="$prefix/session@v0.0.0" \
	-replace="$prefix/session=$root/session"
if ! go mod tidy; then
	echo "session consumer: go mod tidy failed; the session module or its pins do not resolve for an outside host" >&2
	exit 1
fi

# The root module must not be in the module graph at all.
if go list -m "$prefix" >/dev/null 2>&1; then
	echo "session consumer: the host's module graph holds the root module $prefix" >&2
	exit 1
fi

# Every repository module the session module pins is selected at that version and
# taken from the proxy, never replaced.
while read -r module required; do
	selected=$(go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}}{{end}}' "$module")
	echo "session consumer: selected $module $selected (session/go.mod: $required)" >&2
	if [ "$selected" != "$required" ]; then
		echo "session consumer: the host selected $module $selected; session/go.mod requires $required" >&2
		exit 1
	fi
done <"$dir/pins"

go build ./...
go vet ./...

go list -m all >"$dir/graph"
go list -deps -f '{{with .Module}}{{.Path}}{{end}}' . >"$dir/closure-raw"
sort -u "$dir/closure-raw" >"$dir/closure"
while read -r module; do
	[ -n "$module" ] || continue
	if [ "$module" = "$prefix" ]; then
		echo "session consumer: the host's build closure holds the root module $prefix" >&2
		exit 1
	fi
	for bad in $forbidden; do
		case "$module" in
		"$bad" | "$bad"/*)
			echo "session consumer: the host's build closure holds the forbidden module $module" >&2
			exit 1
			;;
		esac
	done
done <"$dir/closure"
echo "session consumer: $(grep -c . "$dir/graph") modules in the graph, $(grep -c . "$dir/closure") in the build closure" >&2

go build -o "$dir/sessionhost" .
status=0
"$dir/sessionhost" >"$dir/out" 2>&1 || status=$?
cat "$dir/out"
last=$(tail -n 1 "$dir/out")
if [ "$status" -ne 0 ] || [ "$last" != PASS ]; then
	echo "session consumer: the reference host failed (exit $status, last line: $last)" >&2
	exit 1
fi
