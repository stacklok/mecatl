#!/bin/sh
# Builds the session server's import closure as an outside host: a throwaway
# module requires the root module and selects engine and agentdef at the
# published versions from the module proxy, never at the checkout. Fails when the
# server uses an engine API that exists only in this checkout (skew).
#
# Sibling modules of this repository that the root requires at a version with no
# tag yet (a module before its first release, or an untagged placeholder) are
# replaced with their checkout, so the module graph resolves. engine and agentdef
# are never replaced: they are the subject of the check. A tag is looked up in the
# local clone, then on the remote named by SERVER_CONSUMER_REMOTE (default
# origin), so a shallow CI checkout without tags works.
#
# Needs network access to the Go module proxy. Delete this check, its task, and
# the server_skew category of relevant-changes.sh when the session module (#3093)
# builds under GOWORK=off against published pins and replaces it.
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd -P)
prefix=github.com/stacklok/mecatl/
engine=${prefix}engine
agentdef=${prefix}agentdef
remote=${SERVER_CONSUMER_REMOTE:-origin}
server=github.com/stacklok/mecatl/internal/adapter/server

# Emit "path version" for every require directive of the root go.mod, single-line
# or block form, indirect or not. Replace, exclude, and retract are ignored.
requirements=$(awk '
	{ sub(/\/\/.*/, "") }
	NF == 0 { next }
	block && $1 == ")" { block = 0; next }
	block { print $1, $2; next }
	$1 == "require" && $2 == "(" { block = 1; next }
	$1 == "require" { print $2, $3 }
' "$root/go.mod")

required=$(printf '%s\n' "$requirements" | awk -v m="$engine" '$1 == m { print $2 }')
if [ -z "$required" ]; then
	echo "root go.mod does not require $engine" >&2
	exit 1
fi

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT INT TERM

# Sibling modules the root requires at an unpublished version, as "path dir".
printf '%s\n' "$requirements" | while read -r module version; do
	case "$module" in
	"$engine" | "$agentdef") continue ;;
	"$prefix"?*) ;;
	*) continue ;;
	esac
	nested=${module#"$prefix"}
	[ -f "$root/$nested/go.mod" ] || continue
	tag=refs/tags/$nested/$version
	if git -C "$root" rev-parse -q --verify "$tag" >/dev/null 2>&1 ||
		git -C "$root" ls-remote --exit-code --tags "$remote" "$tag" >/dev/null 2>&1; then
		continue
	fi
	echo "$module $nested"
done >"$dir/unpublished"

cat >"$dir/main.go" <<MAIN
package main

import _ "$server"

func main() {}
MAIN

cd "$dir"
export GOWORK=off GOFLAGS=
go mod init github.com/stacklok/mecatl/serverconsumer >/dev/null 2>&1
go mod edit \
	-require=github.com/stacklok/mecatl@v0.0.0 \
	-replace=github.com/stacklok/mecatl="$root"
while read -r module nested; do
	echo "server consumer: replacing unpublished $module with the checkout" >&2
	go mod edit -replace="$module=$root/$nested"
done <"$dir/unpublished"
go mod tidy

for module in "$engine" "$agentdef"; do
	selected=$(go list -m -f '{{.Version}}{{with .Replace}} => {{.Path}}{{end}}' "$module")
	echo "server consumer: selected $module $selected" >&2
	case "$selected" in
	*"=>"*)
		echo "consumer replaced $module ($selected); it must come from the proxy" >&2
		exit 1
		;;
	esac
	if [ "$module" = "$engine" ] && [ "$selected" != "$required" ]; then
		echo "consumer selected $engine $selected; root go.mod requires $required" >&2
		exit 1
	fi
done

go build ./...
go vet ./...
