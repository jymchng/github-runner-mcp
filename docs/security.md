# Security Guide

Security is a first-class requirement of this project. This document maps the
threats to the concrete controls implemented in the code.

## 1. Trust model

- Every incoming MCP request is **untrusted** input. Arguments are validated
  by schema (SDK-side) and by containment checks (server-side) before any
  service call.
- The **workspace root is the trust boundary** for the filesystem, the
  terminal, and git operations.
- The supervisor admin API listens on **127.0.0.1 only**; it is reachable
  solely from processes on the runner machine.

## 2. Authentication

- `/mcp` requires `Authorization: Bearer <token>`; the token is a 32-byte
  random hex value generated at bootstrap (`deployments/scripts/bootstrap.sh`
  or the workflows).
- Comparison is constant-time (`crypto/subtle` in
  `internal/security/auth.go`); missing/invalid tokens get `401` with a
  `WWW-Authenticate` header.
- The token is stored **only** in the config file (`0600`) or passed via
  `WSMCP_AUTH_TOKEN_FILE`. It is never serialized into the workspace
  descriptor, never logged, and masked (`::add-mask::`) when it transits CI.
- `/healthz` is intentionally unauthenticated and returns only status, state
  name, uptime and a timestamp — no endpoint URLs, no IPs, no metadata.

## 3. Transport security

- Default `listen_addr` binds `127.0.0.1`; external access goes through the
  tunnel edge (Cloudflare TLS for `cloudflared` / Tailscale WireGuard / ngrok
  TLS) or an operator-provided TLS reverse proxy for the `direct` backend.
- The SDK handler (go-sdk `StreamableHTTPOptions`) keeps DNS-rebinding
  protection enabled and caps request body size
  (`MaxRequestBodyBytes`); sessions idle-timeout via `SessionTimeout`.
- Per the MCP specification ("servers MUST validate the Origin header"), the
  Streamable HTTP handler rejects cross-origin/DNS-rebinding attempts before
  authentication even matters.

## 4. Filesystem containment

`internal/security/fsguard.go` implements two resolvers used by every
filesystem, terminal and git operation:

- `ResolveExisting` — full symlink evaluation; any resolution outside the root
  is rejected with `ErrOutsideWorkspace`.
- `ResolveNew` — for not-yet-existing paths, the deepest existing ancestor is
  symlink-resolved and re-checked; a symlinked directory that points outside
  the root poisons the whole subtree.

Covered vectors (unit-tested in `internal/security/security_test.go` and
`internal/filesystem/fs_test.go`): `../` traversal, absolute paths outside the
root, file symlinks escaping, directory symlinks escaping, traversal mixed
with symlinks. Additional controls:

- Max file size (10 MiB default) on read **and** write; binary payloads are
  refused by `workspace_read_file` (NUL sniff) instead of being smuggled as
  text.
- Writes are atomic (temp + rename) with `0600`; the workspace root itself
  can never be written or deleted.

## 5. Command execution

- `workspace_execute_command` and `workspace_start_process` exec **argv
  arrays, not shell strings** — no implicit `sh -c`, so shell-injection does
  not exist by construction. Agents that want a shell invoke `sh` with `-c`
  explicitly (their choice, inside the confined workdir).
- Working directories are guard-resolved; timeouts cap every foreground
  command (`default_timeout`, `max_timeout`); stdout/stderr are captured with
  byte caps.
- Background processes live in a **bounded registry** (`max_processes`,
  default 32); termination is SIGTERM-then-SIGKILL; shutdown terminates all
  tracked processes.

## 6. Secret hygiene

- `workspace_get_environment` returns a safe allowlist by default
  (PATH/HOME/USER/SHELL/RUNNER_OS/...). Requested names matching
  `TOKEN|SECRET|PASSWORD|KEY|CREDENTIAL` (case-insensitive) are **refused** —
  this blocks the most common Actions leak (`GITHUB_TOKEN`).
- The audit log records tool name, HTTP path, status and duration — never
  arguments or headers (`internal/security/auth.go`, `Sanitize`).
- Workflows mask registration/token values and pass tunnel credentials via
  secrets, never as workflow inputs echoed to logs.

## 7. Isolation

- The server never touches the Docker socket and performs no host-level
  operations beyond its own process tree (`Setpgid` for children).
- The Docker deployment runs as a non-root user with only `/workspace` and
  `/data` writable; no host paths are mounted.
- For stronger isolation, run Modes B/C on dedicated VMs; the supervisor's
  resource ceiling (server RSS > 1.5 GiB stops the workspace) and the
  workspace disk quota (via filesystem caps) bound accidental abuse.

## 8. Resource limits and cleanup

| Control | Where |
| --- | --- |
| Max concurrent background processes | `config.max_processes` |
| Output caps per stream | `config.max_output_size` |
| Foreground command timeout | `config.default_timeout` / `max_timeout` |
| Server RSS ceiling | supervisor `enforcePolicies` (1.5 GiB) |
| Workspace lifetime | `config.expires_after` |
| Inactivity shutdown | `config.inactivity_timeout` |
| Graceful shutdown | SIGTERM -> admin `/shutdown` -> `workspace_shutdown` tool |

All paths converge on `STOPPING -> STOPPED`; `destroy_on_stop` optionally
removes workspace data.

## 9. Audit trail

- Every authenticated `/mcp` request is audited (remote, method, status,
  duration).
- `workspace_shutdown` records the caller-provided reason.
- Logs are JSON (`slog`) on stderr and, when configured, the log file under
  `state_dir`. They never include tool arguments.

## 10. Known limitations

- Bearer-token auth is single-tenant: one token per workspace. Rotate by
  regenerating the config and restarting the supervisor.
- The `direct` tunnel backend exposes plain HTTP unless the operator adds
  TLS; prefer `cloudflared`/`tailscale` on untrusted networks.
- GitHub-hosted Mode A inherits the Actions trust model: anyone who can
  dispatch the workflow can create a workspace — restrict `workflow_dispatch`
  permissions and environment protection rules accordingly.
