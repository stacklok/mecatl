#!/bin/sh
# Offline tests for execution-consumer.sh: a stub `go` records the commands the
# script issues and answers its queries, so no proxy or toolchain is needed. They
# pin which repository modules each mode replaces with the checkout, that checkout
# mode replaces them before the first tidy, that published mode replaces no
# sibling (the root module excepted) and checks the pins, and every refusal.
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
script="$script_dir/execution-consumer.sh"
if [ -n "${TEST_TMPDIR:-}" ]; then
  mkdir -p "$TEST_TMPDIR"
  work=$(mktemp -d "$TEST_TMPDIR/execution-consumer.XXXXXX")
else
  work=$(mktemp -d)
fi
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT

prefix=github.com/stacklok/mecatl
repo="$work/repo"
mkdir -p "$repo/.github/scripts" "$repo/execution/testdata/consumer" "$work/bin" "$work/tmp"
cp "$script" "$repo/.github/scripts/execution-consumer.sh"
echo 'package main' >"$repo/execution/testdata/consumer/main.go"

# Single-line and block requires, an indirect one, a lookalike, a third-party path
# and a commented-out require: only engine, contracts, serverkit and identitybroker
# pin. The root's own replace directives must not matter.
cat >"$repo/go.mod" <<'GOMOD'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.21.0 // single-line form

require (
	example.com/thirdparty v1.0.0
	github.com/stacklok/mecatl-lookalike v0.0.0
	github.com/stacklok/mecatl/contracts v0.2.0
	github.com/stacklok/mecatl/serverkit v0.3.1
)

require github.com/stacklok/mecatl/identitybroker v0.1.0 // indirect

// require github.com/stacklok/mecatl/commented v0.0.0

replace github.com/stacklok/mecatl/engine => ./engine

replace (
	github.com/stacklok/mecatl/contracts => ./contracts
	github.com/stacklok/mecatl/serverkit => ./serverkit
)
GOMOD
cp "$repo/go.mod" "$work/go.mod.orig"

# The stub go logs every call with the environment the script exported, fails the
# call matching STUB_FAIL_ON, and answers:
# - the sibling graph from STUB_GRAPH, marking a module replaced once the log
#   holds its -replace (STUB_STUCK never is);
# - the host's selected modules, "path version [=> replacement]", from the
#   STUB_SELECTED file;
# - the host's import closure, "module package", from STUB_DEPS.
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
"list -m -f {{.Path}} {{.Version}}"*) cat "$STUB_SELECTED" ;;
"list -m -f {{.Path}}{{with"*) printf '%s\n' $STUB_GRAPH ;;
"list -deps "*) printf '%s\n' "$STUB_DEPS" ;;
esac
exit 0
STUB
chmod +x "$work/bin/go"

graph="$prefix $prefix/engine $prefix/contracts $prefix/serverkit $prefix/identitybroker $prefix/agentdef example.com/thirdparty"
deps="context
$prefix $prefix/execution
$prefix $prefix/internal/adapter/kubernetes/client
$prefix $prefix/internal/executor/client
$prefix/contracts $prefix/contracts/gen/go/mecatl/execution/v1
$prefix/contracts $prefix/contracts/gen/go/mecatl/executor/v1
$prefix/engine $prefix/engine/session
google.golang.org/grpc google.golang.org/grpc/codes"
selected="$work/selected"
write_selected() {
  printf '%s\n' example.test/consumer "$prefix v0.0.0 => $repo" \
    "$prefix/engine v0.21.0" "$prefix/contracts v0.2.0" "$prefix/serverkit v0.3.1" \
    "$prefix/agentdef v0.1.0" "example.com/thirdparty v1.0.0" "$@" >"$selected"
}

output="$work/output"
log="$work/log"
reset() {
  siblings= fail_on= stuck=$prefix STUB_DEPS=$deps
  write_selected
  cp "$work/go.mod.orig" "$repo/go.mod"
}
run() {
  : >"$log"
  (cd "$work" &&
    env PATH="$work/bin:$PATH" TMPDIR="$work/tmp" EXECUTION_CONSUMER_SIBLINGS="$siblings" \
      STUB_LOG="$log" STUB_FAIL_ON="$fail_on" STUB_GRAPH="$graph" STUB_STUCK="$stuck" \
      STUB_SELECTED="$selected" STUB_DEPS="$STUB_DEPS" \
      sh "$repo/.github/scripts/execution-consumer.sh") >"$output" 2>&1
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
}

# Checkout (the default): every pinned repository module, and agentdef, which the
# graph brings in on the second pass, is replaced with the checkout before the
# first tidy. The root module is replaced once, by the initial edit.
reset
siblings=
run || fail 'checkout mode must pass'
logged "GOWORK=off GOFLAGS=[] go mod init example.test/consumer"
logged "go mod edit -require=$prefix@v0.0.0 -replace=$prefix=$repo"
for module in engine contracts serverkit identitybroker agentdef; do
  logged "-replace=$prefix/$module=$repo/$module"
done
[ "$(grep -c -F -- "-replace=$prefix=" "$log")" -eq 1 ] || fail 'the root module must be replaced once'
not_logged lookalike
not_logged thirdparty
not_logged commented
not_logged '-replace=google.golang.org'
[ "$(line_of 'go mod tidy')" -gt "$(line_of "-replace=$prefix/agentdef=")" ] ||
  fail 'checkout mode must replace every sibling before go mod tidy'
[ "$(line_of 'go mod tidy')" -gt "$(line_of "-replace=$prefix/engine=")" ] ||
  fail 'checkout mode must replace the engine before go mod tidy'
not_logged '{{.Path}} {{.Version}}'
logged 'go list -m all'
logged 'go build ./...'
logged 'go vet ./...'
[ "$(line_of 'go mod tidy')" -lt "$(line_of 'go build ./...')" ] || fail 'the host must build after tidy'

# EXECUTION_CONSUMER_SIBLINGS=checkout is the same as unset.
siblings=checkout
run || fail 'explicit checkout mode must pass'
logged "-replace=$prefix/agentdef=$repo/agentdef"

# Checkout mode takes a placeholder pin from the checkout.
reset
sed "s|^\(	$prefix/contracts\) v0.2.0|\1 v0.0.0|" "$work/go.mod.orig" >"$repo/go.mod"
run || fail 'checkout mode must accept a v0.0.0 pin'
logged "-replace=$prefix/contracts=$repo/contracts"

# A sibling that stays unreplaced is refused instead of looping.
reset
stuck=$prefix/agentdef
refused 'a graph that does not settle' 'replacing the repository modules with the checkout did not settle'
not_logged 'go mod tidy'

# Published: no sibling is replaced and the pins come from the proxy, at the pinned
# versions. The root module's own replacement, in the graph, is allowed.
reset
siblings=published
run || fail 'published mode must pass'
for module in engine contracts serverkit identitybroker agentdef; do
  not_logged "-replace=$prefix/$module="
done
logged "go mod edit -require=$prefix@v0.0.0 -replace=$prefix=$repo"
not_logged 'list -mod=mod'
printed "selected $prefix/engine v0.21.0 (go.mod: v0.21.0)"
printed "selected $prefix/contracts v0.2.0 (go.mod: v0.2.0)"
printed "selected $prefix/serverkit v0.3.1 (go.mod: v0.3.1)"
not_logged "-replace=$prefix/"
[ "$(line_of 'go mod tidy')" -lt "$(line_of 'go list -m all')" ] || fail 'published mode must list the graph after tidy'
[ "$(line_of 'go list -m all')" -lt "$(line_of 'go build ./...')" ] || fail 'published mode must check the graph before building'
logged 'go vet ./...'

# An indirect pin the host's pruned graph does not hold is skipped, but the engine
# and contracts must be there.
write_selected
grep -v identitybroker "$selected" >"$selected.tmp" && mv "$selected.tmp" "$selected"
run || fail 'an absent indirect pin must be skipped'
grep -v "$prefix/engine" "$selected" >"$selected.tmp" && mv "$selected.tmp" "$selected"
refused 'a graph without the engine' "the host's module graph does not hold $prefix/engine"
write_selected
grep -v "$prefix/contracts" "$selected" >"$selected.tmp" && mv "$selected.tmp" "$selected"
refused 'a graph without contracts' "the host's module graph does not hold $prefix/contracts"

# Pin skew, for a required module and for any other pinned sibling.
reset
siblings=published
write_selected
sed "s|engine v0.21.0|engine v0.20.0|" "$selected" >"$selected.tmp" && mv "$selected.tmp" "$selected"
refused 'the engine selected at another version' "the host selected $prefix/engine v0.20.0; the root go.mod requires v0.21.0"
not_logged 'go vet'
write_selected
sed "s|serverkit v0.3.1|serverkit v0.3.2|" "$selected" >"$selected.tmp" && mv "$selected.tmp" "$selected"
refused 'serverkit selected at another version' "the host selected $prefix/serverkit v0.3.2; the root go.mod requires v0.3.1"

# A replaced sibling, required or not, is refused; the root module is not one.
for module in contracts agentdef; do
  write_selected
  sed "s|$prefix/$module \(v[0-9.]*\)|$prefix/$module \1 => /somewhere/$module|" "$selected" >"$selected.tmp" && mv "$selected.tmp" "$selected"
  refused "a replaced $module" "the host replaced a repository sibling: $prefix/$module"
  not_logged 'go build'
done

# The placeholder v0.0.0 is refused before the host is built.
reset
siblings=published
sed "s|^\(	$prefix/contracts\) v0.2.0|\1 v0.0.0|" "$work/go.mod.orig" >"$repo/go.mod"
refused 'a v0.0.0 pin' "pins $prefix/contracts at the unpublished placeholder v0.0.0"
not_logged 'go mod init'

# An unknown mode is a usage error before any go call.
reset
siblings=local
status=0
run || status=$?
[ "$status" -eq 2 ] || fail "an unknown mode must exit 2, not $status"
printed 'EXECUTION_CONSUMER_SIBLINGS must be checkout or published, not local'
[ ! -s "$log" ] || fail 'an unknown mode must not run go'

# A root go.mod without the engine or contracts is refused before the host, in
# both modes.
for mode in checkout published; do
  for module in engine contracts; do
    reset
    siblings=$mode
    grep -v "$prefix/$module v" "$work/go.mod.orig" >"$repo/go.mod"
    refused "a root go.mod without $module ($mode)" "the root go.mod does not require $prefix/$module"
    not_logged 'go mod init'
  done
done

# A failing tidy, build or vet fails, in both modes.
for mode in checkout published; do
  reset
  siblings=$mode
  fail_on='mod tidy'
  refused "a failing go mod tidy ($mode)" 'go mod tidy failed'
  not_logged 'go build'
  reset
  siblings=$mode
  fail_on='build ./...'
  if run; then fail "a failing go build must be refused ($mode)"; fi
  not_logged 'go vet'
  reset
  siblings=$mode
  fail_on='vet ./...'
  if run; then fail "a failing go vet must be refused ($mode)"; fi
done

# The import closure of the host may hold only the execution shim of the root and
# contracts modules, in both modes.
for mode in checkout published; do
  for bad in "$prefix $prefix/internal/app" "$prefix $prefix/engine/session" \
    "$prefix/contracts $prefix/contracts/gen/go/mecatl/v1"; do
    reset
    siblings=$mode
    STUB_DEPS="$deps
$bad"
    refused "a closure reaching ${bad#* } ($mode)" "execution shim closure reaches ${bad#* }; widen execution_shim"
  done
done

echo 'execution-consumer: ok'
