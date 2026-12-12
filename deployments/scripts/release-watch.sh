#!/usr/bin/env bash
# release-watch.sh - decide whether a keep-alive workspace should end.
#
# A serving workspace is released by either:
#   1. a local marker file (--marker), e.g. touched by an operator on the host;
#   2. a GitHub issue comment posted after --since that contains a /release
#      command, optionally addressed to one workspace:
#
#          /release                    release whatever is serving
#          /release ws-hosted-12345    release only that workspace
#
# Usage:
#   release-watch.sh --since <RFC3339> [--repo OWNER/NAME] [--issue N]
#                    [--workspace-id ID] [--marker PATH] [--once]
#
# With --once the decision is made immediately and the script exits.
# Without it the script polls every --interval seconds until released
# (exit 0) or --deadline-epoch passes (exit 4).
#
# Exit codes:
#   0  release requested   (reason on stdout)
#   3  keep serving        (--once only)
#   4  deadline reached    (polling mode)
#   2  usage/config error
#
# The GitHub read is performed with `gh api` so the calling job only needs
# `issues: read`. Set GH_BIN to test against a stub.
set -euo pipefail

GH="${GH_BIN:-gh}"
SINCE=""
REPO="${GITHUB_REPOSITORY:-}"
ISSUE=""
WORKSPACE_ID=""
MARKER=""
ONCE=0
INTERVAL=15
DEADLINE_EPOCH=0

usage() { sed -n '2,26p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }

while [ $# -gt 0 ]; do
  case "$1" in
    --since)        SINCE="${2:?}"; shift 2 ;;
    --repo)         REPO="${2:?}"; shift 2 ;;
    --issue)        ISSUE="${2:?}"; shift 2 ;;
    --workspace-id) WORKSPACE_ID="${2:?}"; shift 2 ;;
    --marker)       MARKER="${2:?}"; shift 2 ;;
    --interval)     INTERVAL="${2:?}"; shift 2 ;;
    --deadline-epoch) DEADLINE_EPOCH="${2:?}"; shift 2 ;;
    --once)         ONCE=1; shift ;;
    -h|--help)      usage ;;
    *) echo "release-watch: unknown option $1" >&2; exit 2 ;;
  esac
done

[ -n "$SINCE" ] || { echo "release-watch: --since is required" >&2; exit 2; }

# check_marker reports a local release marker.
check_marker() {
  if [ -n "$MARKER" ] && [ -f "$MARKER" ]; then
    echo "local release marker ${MARKER}"
    return 0
  fi
  return 1
}

# check_comments asks GitHub for comments newer than SINCE and looks for a
# /release command addressed to this workspace.
check_comments() {
  if [ -z "$ISSUE" ] || [ -z "$REPO" ]; then
    return 1
  fi
  if ! command -v "$GH" > /dev/null 2>&1; then
    echo "release-watch: gh not available; issue polling disabled" >&2
    return 1
  fi
  local bodies errfile
  errfile=$(mktemp)
  if ! bodies=$("$GH" api --paginate \
      "repos/${REPO}/issues/${ISSUE}/comments?since=${SINCE}&per_page=100" \
      --jq '.[].body' 2>"$errfile"); then
    echo "release-watch: gh api failed; issue polling disabled: $(head -3 "$errfile")" >&2
    rm -f "$errfile"
    return 1
  fi
  rm -f "$errfile"

  # Match a /release token that either stands alone or names this workspace.
  local line
  while IFS= read -r line; do
    if [[ "$line" =~ ^[[:space:]]*/release([[:space:]]+([^[:space:]]+))?[[:space:]]*$ ]]; then
      local target="${BASH_REMATCH[2]:-}"
      if [ -z "$target" ] || [ -z "$WORKSPACE_ID" ] || [ "$target" = "$WORKSPACE_ID" ]; then
        echo "issue #${ISSUE} comment requested release (${target:-unaddressed})"
        return 0
      fi
    fi
  done <<< "$bodies"
  return 1
}

evaluate() {
  check_marker && return 0
  check_comments && return 0
  return 1
}

if [ "$ONCE" -eq 1 ]; then
  if evaluate; then exit 0; fi
  exit 3
fi

if [ -z "$ISSUE" ] || [ -z "$REPO" ]; then
  echo "release-watch: no issue configured; only the local marker can release this workspace"
fi

while true; do
  if evaluate; then exit 0; fi
  if [ "$DEADLINE_EPOCH" -gt 0 ] && [ "$(date +%s)" -ge "$DEADLINE_EPOCH" ]; then
    echo "deadline reached"
    exit 4
  fi
  sleep "$INTERVAL"
done
