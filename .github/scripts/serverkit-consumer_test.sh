#!/bin/sh
# Offline tests for serverkit-consumer.sh: a stub `go` records the commands the
# script issues and answers its queries, so no proxy or toolchain is needed. They
# pin which repository modules each mode replaces with the checkout, that checkout
# mode replaces them before the first tidy, and every refusal, in both modes.
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
script="$script_dir/serverkit-consumer.sh"
if [ -n "${TEST_TMPDIR:-}" ]; then
  mkdir -p "$TEST_TMPDIR"
  work=$(mktemp -d "$TEST_TMPDIR/serverkit-consumer.XXXXXX")
else
  work=$(mktemp -d)
fi
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT

prefix=github.com/stacklok/mecatl
repo="$work/repo"
mkdir -p "$repo/.github/scripts" "$repo/serverkit/testdata/consumer" "$work/bin" "$work/tmp"
cp "$script" "$repo/.github/scripts/serverkit-consumer.sh"
echo 'package main' >"$repo/serverkit/testdata/consumer/main.go"

# Single-line and block requires, an indirect one, a lookalike, a third-party
# path and a commented-out require: only engine, contracts and identitybroker pin.
cat >"$repo/serverkit/go.mod" <<'GOMOD'
module github.com/stacklok/mecatl/serverkit

go 1.27.3

require github.com/stacklok/mecatl/engine v0.21.0 // single-line form

require (
	example.com/thirdparty v1.0.0
	github.com/stacklok/mecatl-lookalike v0.0.0
	github.com/stacklok/mecatl/contracts v0.2.0
	google.golang.org/grpc v1.70.0
)

require github.com/stacklok/mecatl/identitybroker v0.1.0 // indirect

// require github.com/stacklok/mecatl/commented v0.0.0
GOMOD
cp "$repo/serverkit/go.mod" "$work/go.mod.orig"

# The stub go logs every call with the environment the script exported, fails the
# call matching STUB_FAIL_ON, and answers:
# - the sibling graph from STUB_GRAPH, marking a module replaced once the log
#   holds its -replace (STUB_STUCK never is);
# - the selected version of a module from the STUB_SELECTED file;
# - the root-module lookup when STUB_ROOT_IN_GRAPH is set;
# - the host's imports from STUB_IMPORTS and its build closure from STUB_CLOSURE;
# - go build -o with a host that prints STUB_HOST_LAST and exits STUB_HOST_EXIT.
cat >"$work/bin/go" <<'STUB'
#!/bin/sh
printf 'GOWORK=%s GOFLAGS=[%s] go %s\n' "${GOWORK-unset}" "${GOFLAGS-unset}" "$*" >>"$STUB_LOG"
if [ -n "${STUB_FAIL_ON:-}" ]; then
  case "$*" in
  $STUB_FAIL_ON) exit 1 ;;
  esac
fi
case "$*" in
"mod edit -print") cat go.mod ;;
"mod init "*) echo "module $3" >go.mod ;;
"list -mod=mod -m -f "*" all")
  for m in $STUB_GRAPH; do
    if [ "$m" != "${STUB_STUCK:-}" ] && grep -F -- "-replace=$m=" "$STUB_LOG" >/dev/null; then
      echo "$m replaced"
    else
      echo "$m"
    fi
  done
  ;;
"list -m github.com/stacklok/mecatl") [ -n "${STUB_ROOT_IN_GRAPH:-}" ] || exit 1 ;;
"list -m -f {{.Version}}"*)
  for last; do :; done
  awk -v m="$last" '$1 == m { $1 = ""; sub(/^ /, ""); print }' "$STUB_SELECTED"
  ;;
"list -f {{join .Imports"*) printf '%s\n' $STUB_IMPORTS ;;
"list -m all") printf '%s\n' example.test/sessionhost $STUB_GRAPH ;;
"list -deps "*) printf '%s\n' $STUB_CLOSURE ;;
"build -o "*)
  printf '#!/bin/sh\necho "step a: ok"\necho "${STUB_HOST_LAST-PASS}"\nexit "${STUB_HOST_EXIT:-0}"\n' >"$3"
  chmod +x "$3"
  ;;
esac
exit 0
STUB
chmod +x "$work/bin/go"

graph="$prefix/serverkit $prefix/engine $prefix/contracts $prefix/identitybroker $prefix/agentdef google.golang.org/grpc example.com/thirdparty"
imports="context fmt $prefix/serverkit/server $prefix/engine/session $prefix/contracts/gen/go/mecatl/v1 google.golang.org/grpc google.golang.org/grpc/codes google.golang.org/protobuf/proto"
closure="example.test/sessionhost $prefix/serverkit $prefix/engine $prefix/contracts google.golang.org/grpc google.golang.org/protobuf"
selected="$work/selected"
printf '%s\n' "$prefix/engine v0.21.0" "$prefix/contracts v0.2.0" "$prefix/identitybroker v0.1.0" >"$selected"

output="$work/output"
log="$work/log"
reset() {
  siblings= fail_on= stuck= root_in_graph= host_last=PASS host_exit=0
  STUB_IMPORTS=$imports STUB_CLOSURE=$closure
  printf '%s\n' "$prefix/engine v0.21.0" "$prefix/contracts v0.2.0" "$prefix/identitybroker v0.1.0" >"$selected"
  cp "$work/go.mod.orig" "$repo/serverkit/go.mod"
}
run() {
  : >"$log"
  (cd "$work" &&
    env PATH="$work/bin:$PATH" TMPDIR="$work/tmp" SERVERKIT_CONSUMER_SIBLINGS="$siblings" \
      STUB_LOG="$log" STUB_FAIL_ON="$fail_on" STUB_GRAPH="$graph" STUB_STUCK="$stuck" \
      STUB_SELECTED="$selected" STUB_ROOT_IN_GRAPH="$root_in_graph" \
      STUB_IMPORTS="$STUB_IMPORTS" STUB_CLOSURE="$STUB_CLOSURE" \
      STUB_HOST_LAST="$host_last" STUB_HOST_EXIT="$host_exit" \
      sh "$repo/.github/scripts/serverkit-consumer.sh") >"$output" 2>&1
}
fail() {
  echo "FAIL: $1" >&2
  echo '--- output' >&2
  cat "$output" >&2
  echo '--- go calls' >&2
  cat "$log" >&2
  exit 1
}
logged() { grep -F -- "$1" "$log" >/dev/null || fail "missing go call: $1"; }
not_logged() { if grep -F -- "$1" "$log" >/dev/null; then fail "unexpected go call: $1"; fi; }
printed() { grep -F -- "$1" "$output" >/dev/null || fail "missing output: $1"; }
line_of() { grep -n -F -- "$1" "$log" | head -n 1 | cut -d: -f1; }
refused() {
  if run; then fail "$1 must be refused"; fi
  printed "$2"
  not_logged 'go build -o'
}

# Checkout (the default): every repository module in the host's graph is replaced
# with the checkout, agentdef on the second pass, before the first tidy.
reset
siblings=
run || fail 'checkout mode must pass'
logged "GOWORK=off GOFLAGS=[] go mod init example.test/sessionhost"
logged "go mod edit -require=$prefix/serverkit@v0.0.0 -replace=$prefix/serverkit=$repo/serverkit"
for module in engine contracts identitybroker agentdef; do
  logged "-replace=$prefix/$module=$repo/$module"
done
not_logged lookalike
not_logged thirdparty
not_logged commented
not_logged '-replace=google.golang.org'
[ "$(line_of 'go mod tidy')" -gt "$(line_of "-replace=$prefix/agentdef=")" ] ||
  fail 'checkout mode must replace every sibling before go mod tidy'
not_logged '-f {{.Version}}'
logged 'go vet ./...'
logged 'go build -o '
[ "$(grep -c 'go build' "$log")" -eq 1 ] || fail 'the host must be built once'
printed 'serverkit consumer: 8 modules in the graph, 6 in the build closure'
[ "$(tail -n 1 "$output")" = PASS ] || fail 'the last line must be PASS'

# SERVERKIT_CONSUMER_SIBLINGS=checkout is the same as unset.
siblings=checkout
run || fail 'explicit checkout mode must pass'
logged "-replace=$prefix/agentdef=$repo/agentdef"

# A sibling that stays unreplaced is refused instead of looping.
reset
stuck=$prefix/agentdef
refused 'a graph that does not settle' 'replacing the repository modules with the checkout did not settle'
not_logged 'go mod tidy'

# Published: the pins come from the proxy, never replaced, at the pinned version.
reset
siblings=published
run || fail 'published mode must pass'
for module in engine contracts identitybroker agentdef; do
  not_logged "-replace=$prefix/$module="
done
not_logged 'list -mod=mod'
printed "selected $prefix/engine v0.21.0 (serverkit/go.mod: v0.21.0)"
printed "selected $prefix/contracts v0.2.0 (serverkit/go.mod: v0.2.0)"
printed "selected $prefix/identitybroker v0.1.0 (serverkit/go.mod: v0.1.0)"
[ "$(tail -n 1 "$output")" = PASS ] || fail 'the last line must be PASS'

printf '%s\n' "$prefix/engine v0.20.0" "$prefix/contracts v0.2.0" "$prefix/identitybroker v0.1.0" >"$selected"
refused 'a sibling selected at another version' "the host selected $prefix/engine v0.20.0; serverkit/go.mod requires v0.21.0"
not_logged 'go vet'

printf '%s\n' "$prefix/engine v0.21.0" "$prefix/contracts v0.2.0 => /somewhere/contracts" "$prefix/identitybroker v0.1.0" >"$selected"
refused 'a replaced sibling' "the host selected $prefix/contracts v0.2.0 => /somewhere/contracts"

# An unknown mode is a usage error before any go call.
reset
siblings=local
status=0
run || status=$?
[ "$status" -eq 2 ] || fail "an unknown mode must exit 2, not $status"
printed 'SERVERKIT_CONSUMER_SIBLINGS must be checkout or published, not local'
[ ! -s "$log" ] || fail 'an unknown mode must not run go'

# serverkit/go.mod with a replace, or without engine, is refused before the host.
reset
echo "replace $prefix/engine => ../engine" >>"$repo/serverkit/go.mod"
refused 'a serverkit/go.mod replace' 'serverkit/go.mod has a replace directive'
not_logged 'go mod init'
reset
grep -v "$prefix/engine v0.21.0" "$work/go.mod.orig" >"$repo/serverkit/go.mod"
refused 'a serverkit/go.mod without engine' "serverkit/go.mod does not require $prefix/engine"
not_logged 'go mod init'

# The root module in the graph or the build closure, a forbidden module, an
# import outside the allowlist, and failing tidy, vet or host all fail.
reset
fail_on='mod tidy'
refused 'a failing go mod tidy' 'go mod tidy failed'
not_logged 'go vet'
reset
root_in_graph=1
refused 'the root module in the graph' "the host's module graph holds the root module $prefix"
reset
STUB_CLOSURE="$closure $prefix"
refused 'the root module in the closure' "the host's build closure holds the root module $prefix"
reset
STUB_CLOSURE="$closure k8s.io/api"
refused 'a forbidden module' "the host's build closure holds the forbidden module k8s.io/api"
reset
STUB_CLOSURE="$closure github.com/stacklok/toolhive-core"
refused 'toolhive-core' "the host's build closure holds the forbidden module github.com/stacklok/toolhive-core"
for bad in "$prefix/identitybroker/contract" "$prefix/sessionfake" example.com/lib; do
  reset
  STUB_IMPORTS="$imports $bad"
  refused "an import of $bad" "the reference host imports $bad; it may import only"
  not_logged 'go vet'
done
reset
fail_on='vet ./...'
if run; then fail 'a failing go vet must be refused'; fi
not_logged 'go build -o'
# The host is built, then fails.
reset
host_last=FAIL
if run; then fail 'a host whose last line is not PASS must be refused'; fi
printed 'the reference host failed (exit 0, last line: FAIL)'
reset
host_exit=3
if run; then fail 'a host that exits non-zero must be refused'; fi
printed 'the reference host failed (exit 3, last line: PASS)'

echo 'serverkit-consumer: ok'
