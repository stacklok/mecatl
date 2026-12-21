#!/bin/sh
# Builds and runs serverkit/testdata/consumer, the reference host of the serverkit
# module, as an outside service: a throwaway module whose path is not under
# github.com/stacklok/ (so it cannot import internal/ packages), with GOWORK=off.
# The serverkit module comes from the checkout through a replace, because it has no
# tag yet (#3197).
#
# SERVERKIT_CONSUMER_SIBLINGS picks where the other repository modules come from:
# - checkout (the default, and what CI runs): every repository module in the
#   host's graph (engine, contracts, identitybroker, agentdef) is replaced with the
#   checkout before anything is resolved, as server-tests-standalone.sh does, so
#   a new engine or contracts package or an unpublished sibling pin still builds. A pull request that adds an
#   engine or contracts API and uses it in the server stays green; the skew against
#   the published versions is caught at publication.
# - published: every repository module serverkit/go.mod pins comes from the module
#   proxy at that version and is never replaced. Run it when publishing the serverkit
#   module (#3197): the publication run first raises serverkit/go.mod's pins to the
#   engine and contracts versions it publishes in the same batch.
#
# Fails when:
# - (published) a repository module the serverkit module requires is selected at
#   another version than serverkit/go.mod pins, or is replaced;
# - the reference host imports anything but the serverkit, engine and contracts
#   modules, gRPC, protobuf and the standard library;
# - the module graph holds the root module, or the build closure holds a forbidden
#   module (the root module, ngrok, gopsutil, k8s.io, redis, the MCP SDK, toolhive,
#   toolhive-core);
# - the program does not build or vet, or its last output line is not PASS.
#
# Needs network access to the Go module proxy (third-party modules, and the
# repository modules in published mode).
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
siblings=${SERVERKIT_CONSUMER_SIBLINGS:-checkout}
case "$siblings" in
checkout | published) ;;
*)
	echo "serverkit consumer: SERVERKIT_CONSUMER_SIBLINGS must be checkout or published, not $siblings" >&2
	exit 2
	;;
esac

# The repository modules serverkit/go.mod requires, as "path version", single-line
# or block form, indirect or not. Each producer writes a file first: POSIX sh has
# no pipefail, and a failing go command at the head of a pipeline would leave an
# empty list unnoticed.
(cd "$root/serverkit" && go mod edit -print) >"$dir/serverkit.mod"
if grep -q '^replace' "$dir/serverkit.mod"; then
	echo "serverkit consumer: serverkit/go.mod has a replace directive; the publication tool rejects it" >&2
	exit 1
fi
awk -v p="$prefix/" '
	{ sub(/\/\/.*/, "") }
	NF == 0 { next }
	block && $1 == ")" { block = 0; next }
	block { if (index($1, p) == 1) print $1, $2; next }
	$1 == "require" && $2 == "(" { block = 1; next }
	$1 == "require" && index($2, p) == 1 { print $2, $3 }
' "$dir/serverkit.mod" >"$dir/pins"
if ! grep -q "^$prefix/engine " "$dir/pins"; then
	echo "serverkit consumer: serverkit/go.mod does not require $prefix/engine" >&2
	exit 1
fi

work=$dir/host
mkdir "$work"
cp "$root/serverkit/testdata/consumer/main.go" "$work/"
cd "$work"
go mod init example.test/sessionhost >/dev/null 2>&1
go mod edit \
	-require="$prefix/serverkit@v0.0.0" \
	-replace="$prefix/serverkit=$root/serverkit"

if [ "$siblings" = checkout ]; then
	# Replace the repository modules with the checkout BEFORE the first tidy, so the
	# published pins are never resolved: a change that adds an engine or contracts
	# package, or pins a sibling version that is not published yet, still builds.
	# Start from the modules serverkit/go.mod pins, then add any repository module
	# their go.mod files bring in (engine brings agentdef) until nothing changes.
	while read -r module required; do
		go mod edit -replace="$module=$root/${module#"$prefix"/}"
	done <"$dir/pins"
	pass=0
	while :; do
		pass=$((pass + 1))
		if ! go list -mod=mod -m -f '{{.Path}}{{if .Replace}} replaced{{end}}' all >"$dir/graph-siblings"; then
			echo "serverkit consumer: the module graph does not resolve with the repository modules from the checkout" >&2
			exit 1
		fi
		awk -v p="$prefix/" -v s="$prefix/serverkit" 'index($1, p) == 1 && $1 != s && $2 != "replaced" { print $1 }' \
			"$dir/graph-siblings" >"$dir/to-replace"
		[ -s "$dir/to-replace" ] || break
		if [ "$pass" -gt 5 ]; then
			echo "serverkit consumer: replacing the repository modules with the checkout did not settle" >&2
			exit 1
		fi
		while read -r module; do
			go mod edit -replace="$module=$root/${module#"$prefix"/}"
		done <"$dir/to-replace"
	done
fi
if ! go mod tidy; then
	echo "serverkit consumer: go mod tidy failed; the serverkit module or its pins do not resolve for an outside host" >&2
	exit 1
fi

# The root module must not be in the module graph at all.
if go list -m "$prefix" >/dev/null 2>&1; then
	echo "serverkit consumer: the host's module graph holds the root module $prefix" >&2
	exit 1
fi

if [ "$siblings" = published ]; then
	# Every repository module the serverkit module pins is selected at that version
	# and taken from the proxy, never replaced.
	while read -r module required; do
		selected=$(go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}}{{end}}' "$module")
		echo "serverkit consumer: selected $module $selected (serverkit/go.mod: $required)" >&2
		if [ "$selected" != "$required" ]; then
			echo "serverkit consumer: the host selected $module $selected; serverkit/go.mod requires $required" >&2
			exit 1
		fi
	done <"$dir/pins"
else
	go list -m -f '{{.Path}}{{with .Replace}} => {{.Path}}{{end}}' all >"$dir/replaced"
	grep "^$prefix/.* => " "$dir/replaced" | sed 's/^/serverkit consumer: checkout /' >&2 || true
fi

# The reference host imports only the serverkit, engine and contracts modules,
# gRPC, protobuf and the standard library (it sits under testdata, so depguard
# never sees it). A standard-library path has no dot in its first element.
go list -f '{{join .Imports "\n"}}' . >"$dir/imports"
while read -r imported; do
	case "$imported" in
	"$prefix/serverkit" | "$prefix/serverkit/"* | "$prefix/engine" | "$prefix/engine/"* | \
		"$prefix/contracts" | "$prefix/contracts/"* | \
		google.golang.org/grpc | google.golang.org/grpc/* | \
		google.golang.org/protobuf | google.golang.org/protobuf/*) ;;
	*)
		case "${imported%%/*}" in
		*.*)
			echo "serverkit consumer: the reference host imports $imported; it may import only the serverkit, engine and contracts modules, gRPC, protobuf and the standard library" >&2
			exit 1
			;;
		esac
		;;
	esac
done <"$dir/imports"

go vet ./...

go list -m all >"$dir/graph"
go list -deps -f '{{with .Module}}{{.Path}}{{end}}' . >"$dir/closure-raw"
sort -u "$dir/closure-raw" >"$dir/closure"
while read -r module; do
	[ -n "$module" ] || continue
	if [ "$module" = "$prefix" ]; then
		echo "serverkit consumer: the host's build closure holds the root module $prefix" >&2
		exit 1
	fi
	for bad in $forbidden; do
		case "$module" in
		"$bad" | "$bad"/*)
			echo "serverkit consumer: the host's build closure holds the forbidden module $module" >&2
			exit 1
			;;
		esac
	done
done <"$dir/closure"
echo "serverkit consumer: $(grep -c . "$dir/graph") modules in the graph, $(grep -c . "$dir/closure") in the build closure" >&2

go build -o "$dir/sessionhost" .
status=0
"$dir/sessionhost" >"$dir/out" 2>&1 || status=$?
cat "$dir/out"
last=$(tail -n 1 "$dir/out")
if [ "$status" -ne 0 ] || [ "$last" != PASS ]; then
	echo "serverkit consumer: the reference host failed (exit $status, last line: $last)" >&2
	exit 1
fi
