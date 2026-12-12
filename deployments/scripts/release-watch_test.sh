#!/usr/bin/env bash
# release-watch_test.sh - unit tests for release-watch.sh.
# Run: deployments/scripts/release-watch_test.sh
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SCRIPT="$HERE/release-watch.sh"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

pass=0
fail=0
ok()   { echo "PASS  $*"; pass=$((pass+1)); }
nok()  { echo "FAIL  $*"; fail=$((fail+1)); }
expect() { # expected-code actual-code label
  if [ "$1" = "$2" ]; then ok "$3 (exit $2)"; else nok "$3 (want $1, got $2)"; fi
}

# Stub gh: prints bodies from $STUB_BODIES (one per line, blank-line separated
# records encoded with \n). Records the invocation for assertions.
cat > "$TMP/gh" <<'STUB'
#!/usr/bin/env bash
echo "$*" >> "$STUB_CALLS"
cat "$STUB_BODIES"
STUB
chmod +x "$TMP/gh"
export GH_BIN="$TMP/gh" STUB_CALLS="$TMP/calls"

run() { # args...
  : > "$STUB_CALLS"
  "$SCRIPT" "$@" > "$TMP/out" 2>&1
  echo $?
}

# 1. No marker, no issue -> keep serving (exit 3).
STUB_BODIES=/dev/null
export STUB_BODIES
code=$(run --since 1970-01-01T00:00:00Z --once)
expect 3 "$code" "no release signal -> keep serving"

# 2. Local marker -> release.
touch "$TMP/marker"
code=$(run --since 1970-01-01T00:00:00Z --marker "$TMP/marker" --once)
expect 0 "$code" "local marker -> release"
grep -q "local release marker" "$TMP/out" && ok "marker reason reported" || nok "marker reason reported"

# 3. Unaddressed /release comment -> release.
printf '/release\n' > "$TMP/bodies"
export STUB_BODIES="$TMP/bodies"
code=$(run --since 1970-01-01T00:00:00Z --repo o/r --issue 5 --once)
expect 0 "$code" "unaddressed /release comment -> release"

# 4. /release addressed to a different workspace -> keep serving.
printf '/release ws-other\n' > "$TMP/bodies"
code=$(run --since 1970-01-01T00:00:00Z --repo o/r --issue 5 --workspace-id ws-mine --once)
expect 3 "$code" "comment for another workspace ignored"

# 5. /release addressed to this workspace -> release.
printf '/release ws-mine\n' > "$TMP/bodies"
code=$(run --since 1970-01-01T00:00:00Z --repo o/r --issue 5 --workspace-id ws-mine --once)
expect 0 "$code" "comment addressed to this workspace -> release"

# 6. Comment that merely mentions the command is not a command.
printf 'we should run /release later\n' > "$TMP/bodies"
code=$(run --since 1970-01-01T00:00:00Z --repo o/r --issue 5 --once)
expect 3 "$code" "inline mention is not a release command"

# 7. Other comments with blank lines are ignored.
printf 'nice work\n\nstill going\n' > "$TMP/bodies"
code=$(run --since 1970-01-01T00:00:00Z --repo o/r --issue 5 --once)
expect 3 "$code" "ordinary comments ignored"

# 8. The poll passes since= and per_page to the API.
printf '/release\n' > "$TMP/bodies"
run --since 2026-01-01T00:00:00Z --repo o/r --issue 9 --once > /dev/null
grep -q "since=2026-01-01T00:00:00Z" "$STUB_CALLS" && ok "API called with --since" || nok "API called with --since"
grep -q "issues/9/comments" "$STUB_CALLS" && ok "API called for issue 9" || nok "API called for issue 9"

# 9. Missing --since is a usage error.
code=$(run --once)
expect 2 "$code" "missing --since rejected"

# 10. Polling mode returns 0 as soon as the marker appears.
touch "$TMP/marker2"
( sleep 1; touch "$TMP/marker3" ) &
code=$("$SCRIPT" --since 1970-01-01T00:00:00Z --marker "$TMP/marker3" --interval 1 > "$TMP/out" 2>&1; echo $?)
expect 0 "$code" "polling mode releases when marker appears"

# 11. Polling mode returns 4 at the deadline.
code=$("$SCRIPT" --since 1970-01-01T00:00:00Z --interval 1 --deadline-epoch $(( $(date +%s) + 1 )) > "$TMP/out" 2>&1; echo $?)
expect 4 "$code" "polling mode honours deadline"
grep -q "deadline reached" "$TMP/out" && ok "deadline reason reported" || nok "deadline reason reported"

# 12. A failing gh (for example: no GH_TOKEN in CI) must say so on stderr,
# not fail silently.
cat > "$TMP/gh-fail" <<'STUB'
#!/usr/bin/env bash
echo "gh: To use GitHub CLI in a GitHub Actions workflow, set the GH_TOKEN environment variable." >&2
exit 4
STUB
chmod +x "$TMP/gh-fail"
GH_BIN="$TMP/gh-fail" "$SCRIPT" --since 1970-01-01T00:00:00Z --repo o/r --issue 5 --once \
  > "$TMP/out" 2> "$TMP/err"
code=$?
expect 3 "$code" "gh failure keeps serving"
grep -q "GH_TOKEN" "$TMP/err" && ok "gh failure is reported, not swallowed" || nok "gh failure is reported, not swallowed"

echo
echo "passed: $pass  failed: $fail"
[ "$fail" -eq 0 ]
