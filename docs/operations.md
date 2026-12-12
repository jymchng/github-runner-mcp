# Operations Guide

Running, observing, and debugging workspace deployments.

## 1. External MCP client configuration

The server speaks MCP over **Streamable HTTP** at `<endpoint>/mcp` with
bearer-token authentication.

Generic client configuration (works for Claude Code, mcp inspector, and any
client supporting custom headers):

```json
{
  "mcpServers": {
    "workspace": {
      "url": "https://<workspace-endpoint>/mcp",
      "headers": { "Authorization": "Bearer <token>" }
    }
  }
}
```

- `<workspace-endpoint>` is the `mcp_endpoint` from the workspace descriptor
  (job summary, `workspace-mcp describe`, or
  `curl http://runner:9100/metadata`).
- `<token>` comes from the runner-side config file — never from logs.
- Clients that cannot send custom headers can be pointed at a tiny local
  proxy that injects the header; do not put the token in the URL.

Sanity checks from a terminal:

```bash
# Server up (no auth needed):
curl -s https://<workspace-endpoint>/healthz

# MCP endpoint reachable and authenticated (expect 401 without token):
curl -i https://<workspace-endpoint>/mcp
```

The MCP inspector is handy for interactive exploration:

```bash
npx @modelcontextprotocol/inspector
# transport: Streamable HTTP; URL: https://<endpoint>/mcp
# header: Authorization: Bearer <token>
```

## 2. Tool catalog (all 26 tools)

| Group | Tools |
| --- | --- |
| Filesystem | `workspace_list_files`, `workspace_read_file`, `workspace_write_file`, `workspace_delete_file`, `workspace_create_directory`, `workspace_search_files`, `workspace_get_file_info` |
| Terminal | `workspace_execute_command`, `workspace_start_process`, `workspace_get_process`, `workspace_list_processes`, `workspace_terminate_process`, `workspace_get_process_output` |
| Git | `workspace_git_status`, `workspace_git_diff`, `workspace_git_log`, `workspace_git_branch`, `workspace_git_commit` |
| Environment | `workspace_get_environment`, `workspace_get_system_info`, `workspace_get_ip_addresses`, `workspace_get_resource_usage` |
| Lifecycle | `workspace_get_status`, `workspace_get_metadata`, `workspace_health_check`, `workspace_shutdown` |

Notes:

- Long-running commands: use `workspace_start_process`, poll
  `workspace_get_process_output`, manage with `workspace_get_process` /
  `workspace_terminate_process`. Foreground
  `workspace_execute_command` never blocks on them.
- `workspace_get_ip_addresses` reports the machine's addresses with an
  explicit note that they are **not** inbound-reachable on hosted runners;
  always connect via `mcp_endpoint`.
- Environment reading is allowlist-based; secret-shaped variable names are
  refused (`docs/security.md` section 6).

## 3. Supervisor admin API (localhost:9100)

| Route | Method | Purpose |
| --- | --- | --- |
| `/state` | GET | current lifecycle state + allowed transitions |
| `/healthz` | GET | supervisor + child health |
| `/metadata` | GET | workspace descriptor (no secrets) |
| `/connectivity` | GET | tunnel backend, endpoint, addresses, IMDS info |
| `/restart` | POST | restart the MCP server child |
| `/shutdown` | POST | graceful workspace shutdown |

## 4. Common operations

**Stop a workspace** (any of): `POST /shutdown` on the admin API, the
`workspace_shutdown` MCP tool, `systemctl stop workspace-supervisor`, or
SIGTERM to the supervisor. All reach `STOPPING -> STOPPED` with tracked
processes terminated.

**Restart the MCP server without touching the workspace:**
`curl -X POST http://127.0.0.1:9100/restart`.

**Inspect the descriptor:** `workspace-mcp describe` (respects
`WSMCP_CONFIG`) or `cat <state-dir>/workspace.json`.

**Reconnect after a host restart:** re-run the supervisor with the same
config — the existing `workspace.json` is adopted and the workspace returns
to `READY` (Modes B/C).

**Change lifetime:** edit `expires_after` in the config and restart the
supervisor; expiry is evaluated against the descriptor's `expires_at`.

## 5. Troubleshooting

| Symptom | Likely cause | Fix |
| --- | --- | --- |
| `401` from `/mcp` | missing/wrong bearer token | compare header against config token; check client header injection |
| Endpoint unreachable from outside | tunnel down; URL rotated | `curl 127.0.0.1:9100/connectivity`; the supervisor detects the dead tunnel, restarts it, republishes the rotated endpoint and returns to READY automatically. Check `/connectivity` for the current URL; if restarts keep failing, inspect the tunnel backend |
| cloudflared fails on hosted mode | egress blocked or binary missing | check step logs; ensure `cloudflared` installed (workflow does) |
| `Tunnelstore request failed` / HTTP 429 | unauthenticated quick tunnels are rate-limited per egress IP; shared runner IPs hit the limit | use a named tunnel: set a `tunnel_token_secret` at dispatch. The supervisor now fails fast with the tunnel's own output instead of waiting 90 s |
| `workspace_execute_command` returns exit 127 | program not on PATH of the child env | pass absolute path or install in bootstrap |
| File tool error `path resolves outside the workspace root` | traversal/symlink escape (by design) | operate inside `workspace_root`; check for symlinks |
| Server won't start: `auth token must not be empty` | config/env missing token | set `WSMCP_AUTH_TOKEN` or `WSMCP_AUTH_TOKEN_FILE` |
| Supervisor logs `illegal transition` | corrupted state file | stop supervisor, fix/remove `workspace.json`, restart |
| Hosted workspace died silently | 6-hour job cap or cancellation (documented) | re-dispatch Mode A workflow; use Modes B/C for persistence |
| Tunnel URL changes between runs | quick tunnels are ephemeral | re-read descriptor; use named tunnel/Tailscale for stable URLs |

Log locations: `<state-dir>/supervisor.log` (workflow-managed modes write
there), server JSON logs on the supervisor's stdout (systemd journal in
Mode B: `journalctl -u workspace-supervisor`).

## 6. Metrics / observability

- `workspace_get_resource_usage` (MCP) and `/healthz` give RSS, memory, disk
  and goroutines.
- The audit log (`audit` events) provides per-request traces suitable for
  shipping to any JSON log pipeline.
- For deeper monitoring, scrape `http://127.0.0.1:9100/state` periodically;
  state transitions are also persisted to `workspace.json`.

## 7. Upgrade procedure

1. Build the new binary (`make build VERSION=x.y.z`).
2. `systemctl stop workspace-supervisor` (or admin `/shutdown`).
3. Replace the binary path used by the unit/args.
4. Start again; the state file is adopted and the workspace resumes.
