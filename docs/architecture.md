# Architecture: github-runner-mcp

Version: v0.1.0 — see `docs/research.md` for the evidence behind every
decision. Decisions are recorded as short ADRs at the bottom.

## 1. System Overview

```
+--------------------+     workflow_dispatch      +---------------------------+
| Operator / Agent   | -------------------------> | GitHub Actions            |
| (gh CLI, UI)       |                            |  workflow: provision      |
+--------------------+                            |    job runs ON a runner   |
                                                  |    (hosted OR self-hosted)|
                                                  +------------+--------------+
                                                               | bootstrap
                                                               v
        +------------------------------------------------------|------------------+
        | RUNNER MACHINE                                       v                  |
        |  +----------------+   +-------------------+   +---------------------+   |
        |  | Workspace      |   | Connectivity      |   | Workspace           |   |
        |  | Supervisor     |-->| Manager           |-->| MCP Server          |   |
        |  | (owns state,   |   | (cloudflared /    |   | (Go, Streamable     |   |
        |  |  health,       |   |  tailscale /      |   |  HTTP on            |   |
        |  |  restarts,     |   |  ngrok / direct)  |   |  127.0.0.1:8080)    |   |
        |  |  limits)       |   +---------+---------+   +----+-----------+----+   |
        |  +-------+--------+             |                  |           |        |
        |          |                      |                  |           |        |
        |  +-------v--------+             |          +-------v--+  +-----v-----+  |
        |  | State file +   |             |          | Terminal |  | Filesystem|  |
        |  | descriptor     |             |          | registry |  | (guarded) |  |
        |  | workspace.json |             |          +----------+  +-----------+  |
        |  +----------------+             |                                       |
        |  +------------------------------v-------------------------------+       |
        |  |                 outbound-only egress (443)                    |       |
        |  +------------------------------+-------------------------------+       |
        +---------------------------------|---------------------------------------+
                                          v
                          +-------------------------------+
                          | trycloudflare.com / tailnet / |
                          | public IP of self-hosted VM   |
                          +---------------+---------------+
                                          |
+-----------------------+                 v
| External coding agent | <-- MCP Streamable HTTP (Bearer token) -->
| (MCP client)          |     https://<tunnel-or-host>/mcp
+-----------------------+
```

## 2. Components

### 2.1 Workspace Provisioner

Implemented as **GitHub Actions workflows** plus the `bootstrap.sh` script.

Responsibilities (all automated inside the provisioning job):

1. Start the workflow (manual `workflow_dispatch` with inputs).
2. Prepare the runner: checkout (optional), install Go + build the MCP server
   binary, or download a released binary.
3. Initialize the workspace directory, install git/curl when missing.
4. Generate the bearer token (32 bytes hex, `openssl rand`), write config with
   `0600` permissions, never print it.
5. Start the **supervisor** (self-hosted: systemd unit if available, else
   `setsid nohup` detached; hosted: background process of the job).
6. The connectivity manager (inside the supervisor) brings up the tunnel and
   publishes the workspace descriptor to the job log and `$GITHUB_STEP_SUMMARY`
   (endpoint only; token never logged, masked via `::add-mask::` when it must
   transit a variable).

### 2.2 Workspace Supervisor

`workspace-mcp supervisor` — a persistent process that owns the workspace
lifecycle **independently of the workflow that started it** (this is the
transfer-of-ownership component; see research.md §2.2 Conclusion B).

Responsibilities:

- Spawn and monitor the MCP server child process (`workspace-mcp serve`);
  restart it with backoff when it exits unexpectedly.
- Poll `GET /healthz` on the server's admin port; mark the workspace DEGRADED
  when unhealthy, READY when recovered.
- Enforce expiration and inactivity policies (`expires_after`,
  `inactivity_timeout`); transition to EXPIRED and shut down.
- Track resource consumption (RSS of the server process) and stop the
  workspace when a configured ceiling is exceeded.
- Persist the state machine and descriptor to `<state-dir>/workspace.json`
  atomically so external tooling can inspect state.
- Expose a small admin HTTP API on `127.0.0.1:<admin-port>` (`/state`,
  `/healthz`, `/shutdown`, `/metadata`) used by the MCP `workspace_shutdown`
  tool and by operators.
- Perform cleanup on stop: terminate child, close tunnels, write final state.

The supervisor never depends on GitHub: it requires no Actions token, no
workflow context, and keeps running after the provisioning workflow ends
(self-hosted modes).

### 2.3 MCP Server

`workspace-mcp serve` — Go binary built on the official
`github.com/modelcontextprotocol/go-sdk` (v1.9.0), exposing the workspace over
**Streamable HTTP** at `/mcp` with bearer-token auth and the SDK's default
DNS-rebinding protection. It implements the 26 tools listed in
`docs/operations.md` across five groups (filesystem, terminal, git,
environment, lifecycle). Long-running commands are handled by an in-process
process registry; MCP requests never block on a background process.

### 2.4 Connectivity Manager

Library (`internal/connectivity`) run by the supervisor:

- Discovers **private IPs** (net.Interfaces), **public IPv4/IPv6** (egress
  echo services), and probes **Azure IMDS** (`169.254.169.254`) when present
  to distinguish hosted-runner metadata from generic egress.
- Starts and supervises the configured tunnel backend:
  - `cloudflared` (default): quick tunnel, parses the trycloudflare URL from
    stderr, restarts on failure (URL changes are re-published);
  - `tailscale`: brings the machine into a tailnet (token provided at
    bootstrap) and reports tailnet DNS name + `tailscale serve` endpoint;
  - `ngrok`: token-authenticated tunnel;
  - `direct`: self-hosted VMs with inbound 443 (no tunnel; TLS is the
    operator's reverse proxy's responsibility).
- Produces the final **MCP endpoint** and reports both it and the runner's raw
  IPs in the descriptor; the two are never conflated.
- Monitors connectivity: the endpoint is probed every 30 s; loss of tunnel
  marks the workspace DEGRADED.

### 2.5 External Coding Agent

Any MCP client speaking Streamable HTTP (the e2e test ships a Go client built
on the same SDK; `docs/operations.md` documents Claude Code / generic client
configuration). Discovery: `tools/list`; invocation: `tools/call`. The agent
treats the runner as its development environment through the tools; the
workspace is uniquely identified by the descriptor's `workspace_id`.

## 3. Workspace State Machine

States (from the specification, implemented in `internal/workspace/state.go`):

```
            create
               |
        PROVISIONING ------ failure -------> FAILED
               |
        INITIALIZING
               |
        DEPLOYING
               |
        CONNECTING
               |
            READY <----- supervisor restarts/reconnects ----+
           /  |  \                                          |
  degraded /   |   \ shutdown                       recovered
          v    |    v                                    |
     DEGRADED  |   STOPPING ---+                         |
          |    |        |      | expiration/inactivity    |
          +----+        v      v                         |
   (return to READY when      STOPPED                    |
    tunnel/health recovers)   EXPIRED ---------------------+ (terminal)
```

- `PROVISIONING -> INITIALIZING -> DEPLOYING -> CONNECTING -> READY` are set
  by the bootstrap sequence.
- `DEGRADED` is entered when the MCP server health probe fails or the tunnel
  is down; the supervisor attempts recovery (restart with backoff) and returns
  to `READY`.
- `STOPPING` is entered on shutdown request (`workspace_shutdown`, admin API,
  SIGTERM); terminal states are `STOPPED`, `FAILED`, `EXPIRED`.
- Illegal transitions are rejected with an error listing allowed targets.

Operations: create (provision workflow), initialize/deploy/connect (bootstrap
phases), inspect (`workspace_get_status` / admin `/state`), reconnect (restart
supervisor against the existing state file), restart MCP server (supervisor
API `POST /restart`), stop, destroy (stop + delete workspace data when
`destroy_on_stop` is configured).

Policies: `expires_after` (wall-clock) and `inactivity_timeout` (no MCP
requests) are configurable; on trigger, the workspace transitions
`READY -> STOPPING -> EXPIRED` and the supervisor exits.

## 4. Security Model

- **Auth**: bearer token (32-byte hex) required on `/mcp`; constant-time
  comparison; `/healthz` is unauthenticated but discloses no metadata.
- **Transport**: TLS terminated by the tunnel edge (cloudflared/Tailscale) or
  the operator's reverse proxy; the local server binds `127.0.0.1` by default
  and only binds non-loopback when explicitly configured (direct mode).
- **Filesystem**: every path argument is resolved (symlinks followed) and then
  required to remain inside the workspace root (`security.FSGuard`); traversal
  and symlink escapes are rejected; max file size (default 10 MiB) enforced on
  read and write; file modes clamped to 0600/0700 semantics.
- **Terminal**: commands run inside the workspace root (cwd clamped), with
  timeouts, output caps, and a bounded process registry; `PATH`-based lookup
  uses the standard environment; no shell implied — arguments are exec'd
  directly (no string interpolation).
- **Secrets**: token lives in the config file only; audit log records tool
  name/status/duration, never arguments or secrets; `::add-mask::` in
  workflows for anything credential-shaped.
- **Isolation**: the server never touches the Docker socket; on Docker-based
  deployments the workspace container runs as a non-root user with no host
  mounts beyond the workspace volume.
- **Untrusted input**: all MCP request arguments are treated as untrusted
  data; SDK-side input schema validation + server-side containment.

Full detail: `docs/security.md`.

## 5. Deployment Topologies

| Mode | Runner | Supervisor lifetime | Endpoint | Workflow file |
| --- | --- | --- | --- | --- |
| A: hosted keep-alive | `ubuntu-latest` | the job (<= 6 h hard cap) | cloudflared quick tunnel | `workspace-hosted-keepalive.yml` |
| B: persistent self-hosted | persistent runner on a VM | systemd / detached | tunnel or direct IP | `workspace-selfhosted-persistent.yml` |
| C: ephemeral self-hosted | `config.sh --ephemeral` runner | detached / systemd | tunnel or direct IP | `workspace-selfhosted-ephemeral.yml` |

Mode A publishes the endpoint into the job log and pauses the job (release by
API signal or deadline), matching the researched tmate-style interaction;
Modes B/C transfer ownership to the supervisor, which survives the workflow.

## 6. Architecture Decision Records

- **ADR-1: Official Go SDK** (`github.com/modelcontextprotocol/go-sdk` v1.9.0)
  instead of a hand-rolled transport. Tracks the spec (incl. Streamable HTTP,
  DNS-rebinding protection, body limits) and avoids protocol drift. Trade-off:
  API is still evolving across minor versions; we pin the version.
- **ADR-2: Supervisor as a separate process** owning the server child and the
  state file, not as in-process goroutines of the server. Rationale: the
  supervisor must outlive and restart the server; ownership transfer from the
  workflow requires a process the runner's cleanup cannot reach (self-hosted:
  detached/systemd). Trade-off: one extra process and a local admin API.
- **ADR-3: cloudflared quick tunnel as default connectivity.** Zero signup and
  zero config beats the slightly better stability of named tunnels for
  ephemeral workspaces; named/Tailscale/ngrok remain configurable. URL
  randomness is acceptable because the endpoint is re-published on change.
- **ADR-4: Keep-alive pause for hosted mode** (researched tmate pattern)
  instead of any attempt to detach processes on hosted runners — documented as
  impossible on GitHub-hosted runners (research.md §2).
- **ADR-5: exec-based terminal** (argv slices, no shell string) for
  `workspace_execute_command` to avoid injection-by-construction; `sh -c`
  remains available to agents explicitly by invoking the shell themselves.
- **ADR-6: state in a JSON file with atomic writes** (write temp + rename)
  instead of etcd/SQLite. Single-writer (supervisor), small, human-readable.
- **ADR-7: bare module path `github-runner-mcp`** per user decision; not
  Go-publishable, fine for local builds and CI.
