#!/usr/bin/env bash
# agent-demo.sh - demonstrate the workspace from the agent's side, using curl
# only (no SDK required). Shows the raw MCP Streamable HTTP lifecycle:
# initialize (capture session id) -> initialized notification -> tools/list
# -> tools/call.
#
# The server may answer with JSON or SSE (both are valid Streamable HTTP
# responses); this script handles both.
#
# Usage: ./agent-demo.sh <endpoint> <token>
set -euo pipefail

ENDPOINT="${1:?usage: agent-demo.sh <endpoint> <token>}"
TOKEN="${2:?usage: agent-demo.sh <endpoint> <token>}"
HDRS=$(mktemp)
trap 'rm -f "$HDRS"' EXIT

# sse_json extracts the JSON payload from an SSE response (or passes JSON
# through unchanged).
sse_json() {
  python3 -c '
import sys
body = sys.stdin.read()
for line in body.splitlines():
    if line.startswith("data:"):
        print(line[5:].strip())
        break
else:
    sys.stdout.write(body)
'
}

call() { # id, method, params
  local id="$1" method="$2" params="$3"
  curl -fsS "$ENDPOINT/mcp" \
    -H "Authorization: Bearer $TOKEN" \
    -H "Content-Type: application/json" \
    -H "Accept: application/json, text/event-stream" \
    -H "MCP-Protocol-Version: 2025-06-18" \
    ${SESSION:+-H "MCP-Session-Id: $SESSION"} \
    -d "{\"jsonrpc\":\"2.0\",\"id\":$id,\"method\":\"$method\",\"params\":$params}" | sse_json
  echo
}

notify() { # method, params
  curl -fsS -o /dev/null "$ENDPOINT/mcp" \
    -H "Authorization: Bearer $TOKEN" \
    -H "Content-Type: application/json" \
    -H "Accept: application/json, text/event-stream" \
    -H "MCP-Protocol-Version: 2025-06-18" \
    ${SESSION:+-H "MCP-Session-Id: $SESSION"} \
    -d "{\"jsonrpc\":\"2.0\",\"method\":\"$1\",\"params\":$2}"
}

echo "== initialize (capture MCP-Session-Id) =="
curl -fsS -D "$HDRS" "$ENDPOINT/mcp" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"demo-agent","version":"0.1.0"}}}' | sse_json
echo
SESSION=$(grep -i '^mcp-session-id:' "$HDRS" | tr -d '\r' | awk '{print $2}')
echo "session: ${SESSION:-<none>}"

echo "== notifications/initialized =="
notify "notifications/initialized" '{}'

echo "== tools/list (names) =="
call 2 tools/list '{}' | python3 -c 'import json,sys; d=json.load(sys.stdin); print("\n".join(sorted(t["name"] for t in d["result"]["tools"])))'

echo "== tools/call workspace_execute_command (echo) =="
call 3 tools/call '{"name":"workspace_execute_command","arguments":{"command":"echo","args":["hello from the agent"]}}'

echo "== tools/call workspace_write_file + read back =="
call 4 tools/call '{"name":"workspace_write_file","arguments":{"path":"agent-notes.txt","content":"written over MCP","overwrite":true}}'
call 5 tools/call '{"name":"workspace_read_file","arguments":{"path":"agent-notes.txt"}}'

echo "== tools/call workspace_health_check =="
call 6 tools/call '{"name":"workspace_health_check","arguments":{}}'

echo "done."
