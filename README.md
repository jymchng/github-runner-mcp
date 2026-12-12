# github-runner-mcp

Turn GitHub Actions runners into remotely accessible, ephemeral coding
workspaces — driven by an MCP server over Streamable HTTP.

An external coding agent connects to `https://<endpoint>/mcp` and treats the
runner as its development environment: files, shell, git, long-running
processes, and workspace lifecycle — all behind bearer-token auth with
filesystem containment.

## What's inside

| Component | Location |
| --- | --- |
| MCP server (Go, official SDK, Streamable HTTP) | `cmd/workspace-mcp` + `internal/mcpserver` |
| Workspace supervisor (ownership transfer, health, restart, expiry) | `internal/supervisor` |
| Filesystem tools with path/symlink containment | `internal/security`, `internal/filesystem` |
| Terminal + bounded background process registry | `internal/terminal`, `internal/process` |
| Git tools | `internal/git` |
| IP discovery + tunnel connectivity (cloudflared default) | `internal/networking`, `internal/connectivity` |
| Lifecycle state machine + descriptor store | `internal/workspace` |
| GitHub Actions workflows (3 modes + verification harness) | `.github/workflows/` |
| Standalone bootstrap script | `deployments/scripts/bootstrap.sh` |
| Docker deployment | `deployments/docker/` |
| Research and architecture documents | `docs/research.md`, `docs/architecture.md` |
| Tests (unit, integration, end-to-end) | `internal/**/*_test.go`, `tests/e2e/` |

## Quick start

### 1. Build

```bash
go build -o bin/workspace-mcp ./cmd/workspace-mcp
```

### 2. Run locally (no tunnel, self-contained)

```bash
export WSMCP_WORKSPACE_ROOT=/tmp/agent-ws
export WSMCP_AUTH_TOKEN=$(openssl rand -hex 32)
export WSMCP_TUNNEL=none
./bin/workspace-mcp serve
# in another shell: MCP client -> http://127.0.0.1:8080/mcp
```

### 3. Real deployments

- **Hosted runner (<= 6 h, keep-alive):** dispatch
  `workspace-hosted-keepalive.yml` — the endpoint and IPs are printed to the
  job log and step summary; the job pauses while serving.
- **Self-hosted persistent / ephemeral:** dispatch the matching workflow or
  run `deployments/scripts/bootstrap.sh` directly on a VM. The supervisor
  owns the workspace independently of the workflow.
- Release a keep-alive session early by commenting `/release` on the issue
  named by the `release_issue` input (`deployments/scripts/release-watch.sh`).

Details: `docs/deployment.md`. Connecting an agent: `docs/operations.md`.

## Modes (from the research)

| Mode | Runner | Persists after workflow? | Cap |
| --- | --- | --- | --- |
| A — hosted keep-alive | `ubuntu-latest` | no (documented limitation) | 6 h job limit |
| B — persistent self-hosted | your VM | yes (supervisor outside runner) | `expires_after` |
| C — ephemeral self-hosted | `--ephemeral` runner | yes (supervisor outside runner) | `expires_after` |

GitHub-hosted runners cannot outlive their jobs — this is documented and
tested behavior (see `docs/research.md` section 2), not an implementation
gap. Mode A "pauses" the workflow while serving, tmate-style; nothing survives
job end or cancellation.

## MCP surface

26 tools across five groups (exact names, inputs and outputs in
`docs/operations.md` section 2): filesystem (7), terminal/process (6), git
(5), environment (4), lifecycle (4). Streamable HTTP transport per the MCP
specification; sessions, health endpoint at `/healthz`, admin API on
`127.0.0.1:9100`.

## Tests

```bash
make test        # unit + integration
make test-e2e    # end-to-end: real client over TCP + real supervisor spawning the binary
make vet fmt-check
```

The e2e suite builds the real binary, connects the official Go SDK client
over TCP, drives the full agent workflow (files, commands, long-running
process, git, shutdown), then runs the real supervisor lifecycle (READY ->
admin shutdown -> STOPPED).

## Documentation

- `docs/research.md` — runner architecture, lifecycle, cancellation
  semantics, pause patterns, tunnels, MCP protocol; fully cited.
- `docs/architecture.md` — components, state machine, ADRs.
- `docs/deployment.md` — configuration reference + the three modes.
- `docs/security.md` — threat model and controls.
- `docs/operations.md` — client configuration, tool catalog, troubleshooting.

## License

MIT — see `LICENSE`.
