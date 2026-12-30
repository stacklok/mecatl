#!/bin/sh
# Offline end-to-end tests for .githooks/commit-msg against real git.
set -eu

ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"
HOOK="${ROOT}/.githooks/commit-msg"

TMP_ROOT="${TMPDIR:-/tmp}"
WORK="$(mktemp -d "${TMP_ROOT%/}/githooks-test.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT

fail=0
pass() { printf '  ok: %s\n' "$1" >&2; }
bad() { printf '  FAIL: %s\n' "$1" >&2; fail=1; }

if [ ! -x "${HOOK}" ]; then
  bad ".githooks/commit-msg is not executable"
  exit 1
fi

REPO="${WORK}/repo"
git init -q "${REPO}"
git -C "${REPO}" config user.name "Jane Doe"
git -C "${REPO}" config user.email "jane@example.org"
git -C "${REPO}" config core.hooksPath "${ROOT}/.githooks"

# 1. Unsigned commit is rejected.
echo "one" > "${REPO}/a.txt"
git -C "${REPO}" add a.txt
if git -C "${REPO}" commit -q -m "feat: unsigned" 2>"${WORK}/err.txt"; then
  bad "unsigned commit was accepted"
elif grep -qF "git commit -s" "${WORK}/err.txt"; then
  pass "unsigned commit rejected with actionable hint"
else
  bad "unsigned commit rejected without actionable hint"
fi

# 2. Signed-off commit via -s is accepted.
if git -C "${REPO}" commit -q -s -m "feat: signed"; then
  pass "git commit -s accepted"
else
  bad "git commit -s rejected"
fi

# 3. Signed-off commit alongside Co-authored-by is accepted.
echo "two" > "${REPO}/a.txt"
git -C "${REPO}" add a.txt
if git -C "${REPO}" commit -q -s -m "$(printf 'feat: coauthored\n\nCo-authored-by: Mecatl <noreply@mecatl.dev>')"; then
  pass "git commit -s with Co-authored-by trailer accepted"
else
  bad "git commit -s with Co-authored-by trailer rejected"
fi

# 4. Signed-off-by in body (not a trailer) is rejected.
echo "three" > "${REPO}/a.txt"
git -C "${REPO}" add a.txt
if git -C "${REPO}" commit -q -m "$(printf 'feat: body mention\n\nSigned-off-by: Jane Doe <jane@example.org>\n\nMore prose after.')" 2>/dev/null; then
  bad "Signed-off-by in commit body (not trailer) was accepted"
else
  pass "Signed-off-by in commit body (not trailer) rejected"
fi

# 5. Signed-off-by inside a verbose diff (after scissor line) is rejected.
cat > "${WORK}/verbose.msg" <<'EOF'
feat: verbose commit without signoff

# ------------------------ >8 ------------------------
# Do not modify or remove the line above.
diff --git a/CONTRIBUTING.md b/CONTRIBUTING.md
+Signed-off-by: Jane Doe <jane@example.org>
Signed-off-by: Jane Doe <jane@example.org>
EOF
if (cd "${REPO}" && "${HOOK}" "${WORK}/verbose.msg" 2>/dev/null); then
  bad "Signed-off-by after scissor cut-line was accepted"
else
  pass "Signed-off-by after scissor cut-line rejected"
fi

# 6. Malformed Signed-off-by trailer is rejected.
for bad_trailer in \
  "Signed-off-by: " \
  "Signed-off-by: Jane Doe" \
  "Signed-off-by: <jane@example.org>" \
  "Signed-off-by: Jane Doe <not-an-email>" \
  "signed-off-by: Jane Doe <jane@example.org>"; do
  printf 'feat: bad trailer\n\n%s\n' "${bad_trailer}" > "${WORK}/bad.msg"
  if (cd "${REPO}" && "${HOOK}" "${WORK}/bad.msg" 2>/dev/null); then
    bad "malformed trailer accepted: ${bad_trailer}"
  else
    pass "malformed trailer rejected: ${bad_trailer}"
  fi
done

# 7. Merge commit (MERGE_HEAD present) is allowed without Signed-off-by.
git -C "${REPO}" checkout -q -b side
echo "side" > "${REPO}/side.txt"
git -C "${REPO}" add side.txt
git -C "${REPO}" commit -q -s -m "feat: side branch"

DEFAULT_BRANCH="$(git -C "${REPO}" branch --list main master | sed 's/^[* ]*//' | head -n 1)"
git -C "${REPO}" checkout -q "${DEFAULT_BRANCH}"
echo "main" > "${REPO}/main.txt"
git -C "${REPO}" add main.txt
git -C "${REPO}" commit -q -s -m "feat: main branch"

if git -C "${REPO}" merge -q --no-ff side -m "Merge branch 'side'"; then
  pass "merge commit allowed without Signed-off-by"
else
  bad "merge commit was rejected"
fi

if [ "${fail}" -ne 0 ]; then
  printf 'githooks_test: FAILURES\n' >&2
  exit 1
fi
printf 'githooks_test: all tests passed\n' >&2
