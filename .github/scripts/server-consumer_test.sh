#!/bin/sh
# Offline tests for server-consumer.sh: a stub `go` records the commands the
# script issues, so no proxy or toolchain is needed. They pin which sibling
# modules are replaced with the checkout, that engine and agentdef never are,
# and when the script refuses.
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
script="$script_dir/server-consumer.sh"
if [ -n "${TEST_TMPDIR:-}" ]; then
  mkdir -p "$TEST_TMPDIR"
  work=$(mktemp -d "$TEST_TMPDIR/server-consumer.XXXXXX")
else
  work=$(mktemp -d)
fi
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT

export HOME="$work/home" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
mkdir "$HOME"
repo="$work/repo"
mkdir -p "$repo/.github/scripts" "$work/bin"
cp "$script" "$repo/.github/scripts/server-consumer.sh"
git init -q -b main "$repo"
git -C "$repo" -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m base
for tag in engine/v0.19.0 agentdef/v0.1.0 identitybroker/v0.1.0 provider/openai/v0.3.1; do
  git -C "$repo" tag "$tag"
done
# Sibling modules checked out in the repository; contracts has no tag yet.
for module in engine agentdef identitybroker contracts provider/openai provider/anthropic; do
  mkdir -p "$repo/$module"
  echo "module github.com/stacklok/mecatl/$module" >"$repo/$module/go.mod"
done

cat >"$repo/go.mod" <<'GOMOD'
module github.com/stacklok/mecatl

go 1.27.3

require github.com/stacklok/mecatl/engine v0.19.0 // single-line form

require (
	example.com/thirdparty v0.0.0
	github.com/stacklok/mecatl-lookalike v0.0.0
	github.com/stacklok/mecatl/contracts v0.1.0
	github.com/stacklok/mecatl/identitybroker v0.1.0
	github.com/stacklok/mecatl/provider/anthropic v0.0.0
	github.com/stacklok/mecatl/provider/openai v0.3.1
)

require (
	github.com/stacklok/mecatl/agentdef v0.1.0 // indirect
	github.com/stacklok/mecatl/notamodule v0.1.0 // indirect
)

// require github.com/stacklok/mecatl/commented v0.0.0
replace github.com/stacklok/mecatl/engine => ./engine

replace github.com/stacklok/mecatl/agentdef => ./agentdef
GOMOD

# The stub go answers `list -m` from STUB_ENGINE / STUB_AGENTDEF and records the
# rest of the calls in STUB_LOG, with the environment the script exported.
cat >"$work/bin/go" <<'STUB'
#!/bin/sh
printf 'GOWORK=%s GOFLAGS=[%s] go %s\n' "${GOWORK-unset}" "${GOFLAGS-unset}" "$*" >>"$STUB_LOG"
case "$1 $2" in
"list -m")
  for last; do :; done
  case "$last" in
  */engine) printf '%s\n' "$STUB_ENGINE" ;;
  */agentdef) printf '%s\n' "$STUB_AGENTDEF" ;;
  esac
  ;;
"mod init") touch go.mod ;;
esac
[ -z "$STUB_FAIL_ON" ] || [ "$1 $2" != "$STUB_FAIL_ON" ] || exit 1
exit 0
STUB
chmod +x "$work/bin/go"

output="$work/output"
log="$work/log"
run() {
  : >"$log"
  (cd "$repo" &&
    PATH="$work/bin:$PATH" STUB_LOG="$log" STUB_ENGINE="$engine" STUB_AGENTDEF="$agentdef" \
      STUB_FAIL_ON="${fail_on:-}" sh .github/scripts/server-consumer.sh) >"$output" 2>&1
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

engine=v0.19.0 agentdef=v0.1.0 fail_on=
run || fail 'published engine and agentdef must pass'
logged 'GOWORK=off GOFLAGS=[] go mod init github.com/stacklok/mecatl/serverconsumer'
logged "go mod edit -require=github.com/stacklok/mecatl@v0.0.0 -replace=github.com/stacklok/mecatl=$repo"
# Only siblings whose pinned version has no tag are replaced with the checkout.
logged "-replace=github.com/stacklok/mecatl/contracts=$repo/contracts"
logged "-replace=github.com/stacklok/mecatl/provider/anthropic=$repo/provider/anthropic"
not_logged 'mecatl/identitybroker='
not_logged 'mecatl/provider/openai='
# engine and agentdef are the subject of the check: never replaced, even when the
# root go.mod replaces them or they are untagged.
not_logged 'mecatl/engine='
not_logged 'mecatl/agentdef='
# A requirement that is not a module directory, a lookalike path, a comment, and
# a third-party path are ignored.
not_logged notamodule
not_logged lookalike
not_logged commented
not_logged thirdparty
logged 'go mod tidy'
logged 'go build ./...'
logged 'go vet ./...'

# A shallow checkout without local tags finds them on the remote.
published="$work/published"
git init -q -b main "$published"
git -C "$published" -c user.name=test -c user.email=test@example.com commit -q --allow-empty -m base
for tag in identitybroker/v0.1.0 provider/openai/v0.3.1 contracts/v0.1.0; do
  git -C "$published" tag "$tag"
done
for tag in identitybroker/v0.1.0 provider/openai/v0.3.1; do
  git -C "$repo" tag -d "$tag" >/dev/null
done
git -C "$repo" remote add origin "file://$published"
run || fail 'tags published on the remote must pass'
not_logged 'mecatl/identitybroker='
not_logged 'mecatl/provider/openai='
logged "-replace=github.com/stacklok/mecatl/provider/anthropic=$repo/provider/anthropic"
# A tag that exists on neither side keeps the sibling replaced.
git -C "$published" tag -d identitybroker/v0.1.0 >/dev/null
run || fail 'an unpublished sibling must be replaced, not refused'
logged "-replace=github.com/stacklok/mecatl/identitybroker=$repo/identitybroker"
git -C "$published" tag identitybroker/v0.1.0
git -C "$repo" tag identitybroker/v0.1.0
git -C "$repo" tag provider/openai/v0.3.1

# An untagged engine is still never replaced.
git -C "$repo" tag -d engine/v0.19.0 >/dev/null
run || fail 'an untagged engine must still be taken from the proxy'
not_logged 'mecatl/engine='
git -C "$repo" tag engine/v0.19.0

# A selected engine other than the one the root requires is refused before building.
engine=v0.18.0
run && fail 'engine selected at another version must be refused'
printed 'selected github.com/stacklok/mecatl/engine v0.18.0; root go.mod requires v0.19.0'
not_logged 'go build'

# A replace on engine or agentdef in the consumer module is refused.
engine='v0.19.0 => /somewhere/engine' agentdef=v0.1.0
run && fail 'engine replaced by a path must be refused'
printed 'replaced github.com/stacklok/mecatl/engine'
not_logged 'go build'
engine=v0.19.0 agentdef='v0.1.0 => /somewhere/agentdef'
run && fail 'agentdef replaced by a path must be refused'
printed 'replaced github.com/stacklok/mecatl/agentdef'
not_logged 'go build'

# A failing build or vet fails the script, which is the skew signal.
engine=v0.19.0 agentdef=v0.1.0
fail_on='build ./...'
run && fail 'a failing go build must fail the script'
not_logged 'go vet'
fail_on='vet ./...'
run && fail 'a failing go vet must fail the script'
fail_on='mod tidy'
run && fail 'a failing go mod tidy must fail the script'
not_logged 'go build'
fail_on=

# A root go.mod without an engine requirement is refused.
grep -v 'mecatl/engine v0.19.0' "$repo/go.mod" >"$work/go.mod"
cp "$repo/go.mod" "$work/go.mod.orig"
cp "$work/go.mod" "$repo/go.mod"
run && fail 'a root go.mod without engine must be refused'
printed 'does not require github.com/stacklok/mecatl/engine'
not_logged 'go mod init'
cp "$work/go.mod.orig" "$repo/go.mod"

echo 'server-consumer: ok'
