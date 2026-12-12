# Deployment Guide

This guide covers the three workspace modes implemented in this project. All
modes share the same MCP server; they differ in where the supervisor runs and
how long the workspace lives. See `docs/research.md` for the evidence and
`docs/architecture.md` for the component model.

| Mode | Workflow | Runner | Lifetime | Persistence after job end |
| --- | --- | --- | --- | --- |
| A | `.github/workflows/workspace-hosted-keepalive.yml` | `ubuntu-latest` | <= 6 h (GitHub hard limit) | **no** (VM destroyed) |
| B | `.github/workflows/workspace-selfhosted-persistent.yml` | persistent self-hosted | policy-driven (`expires_after`) | **yes** |
| C | `.github/workflows/workspace-selfhosted-ephemeral.yml` | `--ephemeral` self-hosted | policy-driven | **yes** (supervisor outlives runner) |

The workflows live in `.github/workflows/`, so they are dispatchable from
*Actions -> workflow -> Run workflow* (or `gh workflow run <name>`). To use
them in another repository, copy the files into that repository's
`.github/workflows/`.

## 0. Configuration Reference

Configuration is a JSON file (path via `--config` or `WSMCP_CONFIG`) merged
with `WSMCP_*` environment overrides. Full struct: `internal/config/config.go`.

| Key | Env | Default | Meaning |
| --- | --- | --- | --- |
| `workspace_id` | `WSMCP_WORKSPACE_ID` | generated | unique workspace identifier |
| `workspace_root` | `WSMCP_WORKSPACE_ROOT` | `/tmp/github-runner-workspace` | absolute; the only directory MCP tools may touch |
| `state_dir` | `WSMCP_STATE_DIR` | `/tmp/github-runner-workspace/.workspace` | descriptor + logs location |
| `runner_type` | `WSMCP_RUNNER_TYPE` | `unknown` | `github-hosted`, `self-hosted-persistent`, `self-hosted-ephemeral`, `docker` |
| `listen_addr` | `WSMCP_LISTEN_ADDR` | `127.0.0.1:8080` | MCP + health HTTP address |
| `admin_addr` | `WSMCP_ADMIN_ADDR` | `127.0.0.1:9100` | supervisor admin API (localhost only) |
| (auth token) | `WSMCP_AUTH_TOKEN` / `WSMCP_AUTH_TOKEN_FILE` | required | >= 32 chars; never serialized to the descriptor |
| `tunnel` | `WSMCP_TUNNEL` | `cloudflared` | `cloudflared`, `tailscale`, `ngrok`, `direct`, `none` |
| (tunnel token) | `WSMCP_TUNNEL_TOKEN` | empty | Tailscale auth key / ngrok token |
| `expires_after` | `WSMCP_EXPIRES_AFTER` | `6h` | workspace lifetime; supervisor shuts down at expiry |
| `inactivity_timeout` | `WSMCP_INACTIVITY_TIMEOUT` | `0` (off) | shut down after this long without MCP requests |
| `max_file_size` | `WSMCP_MAX_FILE_SIZE` | `10485760` (10 MiB) | read/write size cap |
| `default_timeout` | `WSMCP_DEFAULT_TIMEOUT` | `60s` | `workspace_execute_command` timeout |
| `max_file_size` / output caps | — | 10 MiB / 1 MiB | enforced in `filesystem` / `process` |

Secrets must be provided via environment or file (`WSMCP_AUTH_TOKEN_FILE`),
never committed to JSON files in git.

## 1. Mode A — GitHub-hosted runner, keep-alive (bounded)

What the workflow does, step by step:

1. Builds `workspace-mcp` with `actions/setup-go`.
2. Creates the workspace root, generates a 32-byte token (`openssl rand -hex
   32`), writes `config.json` with `0600`, masks the token in logs
   (`::add-mask::`).
3. Installs `cloudflared` and starts `workspace-mcp supervisor` (background
   process of the job) — the supervisor starts the server and the quick
   tunnel, publishing a random `https://<something>.trycloudflare.com` URL.
4. Health-checks the server, then writes the workspace descriptor (endpoint,
   IPs, runner type) into the **job log** and **`$GITHUB_STEP_SUMMARY`** — the
   endpoint is not a secret; the token never appears.
5. **Pauses**: the keep-alive step runs `deployments/scripts/release-watch.sh`,
   which polls every 15 s for a release signal or the deadline (input
   `max_minutes`, capped by the platform at 360). While paused, the MCP
   endpoint is fully usable.
6. On release/timeout, the supervisor is shut down through the admin API.

**Tunnel reliability:** Mode A defaults to a cloudflared *quick* tunnel
(unauthenticated). Cloudflare rate-limits quick tunnels per egress IP, and
GitHub-hosted runners share Azure egress pools, so `HTTP 429 Tunnelstore
request failed` is common. If you need Mode A reliably, create a named
Cloudflare tunnel, store its token as a repository secret, and pass the
secret name as `tunnel_token_secret` when dispatching. The job prints a
specific hint when it detects a 429.

**Limitations (research.md section 2)**: the workspace dies with the job —
workflow cancellation, the 6-hour job limit, or a runner failure all destroy
it. Nothing can be detached to survive on GitHub-hosted runners. Do not use
Mode A for anything that must outlive a single session.

To release the workspace early, comment on the issue named by the
`release_issue` input (the job needs `issues: read`; it is granted in the
workflow):

    /release                    # release whatever is serving on this job
    /release ws-hosted-<runid>  # release only that workspace

The comment must be posted *after* the pause step started; `release-watch.sh`
passes `since=` so old comments never release a new session. On a host you can
also touch `$WS_ROOT/.release-requested`, which is what the script checks
first. Without `release_issue` or the marker, the job serves until
`max_minutes` elapses.

## 2. Mode B — Persistent self-hosted runner

Requirements: a self-hosted runner registered to your repository with the
`workspace-capable` label, Go 1.27+ (or a prebuilt binary placed at
`~/bin/workspace-mcp`), and outbound 443.

The workflow builds the binary, writes the config, and installs the supervisor
as a **systemd unit** (`workspace-supervisor.service`, restart-on-failure) or,
when systemd is unavailable, as a detached process. Because the supervisor is
an OS-level process owned by you, the provisioning job can end at any time;
the workspace keeps serving until `expires_after` elapses, inactivity fires,
or `workspace_shutdown` / admin `POST /shutdown` is called.

Reconnect semantics: re-running the workflow (or restarting the systemd unit)
with the same `workspace_id` in the state dir **adopts** the existing
descriptor instead of creating a new workspace (see `supervisor.Run`).

## 3. Mode C — Ephemeral self-hosted runner

The machine-side bootstrap (cloud-init or your VM image) runs
`config.sh --url <repo> --token <registration-token> --labels
workspace-capable --ephemeral --unattended`. Registration tokens come from
`POST /repos/{owner}/{repo}/actions/runners/registration-token` and expire
after one hour — generate them right before use and never log them.

The workflow bootstraps the workspace exactly like Mode B, but the runner
deregisters itself after this single job. The supervisor (detached/systemd)
keeps the workspace alive, independent of GitHub. This is the recommended
mode for untrusted or one-shot workloads: GitHub never queues a second job on
the same runner registration.

## 4. Standalone bootstrap (no Actions)

`deployments/scripts/bootstrap.sh` performs the same sequence on any Linux
box: dependency install, binary build/download, credential generation,
systemd/detached supervisor start, health verification, and a one-time token
printout:

```bash
sudo ./deployments/scripts/bootstrap.sh --root /opt/agent-workspace \
    --tunnel cloudflared --expires 24h
```

## 5. Docker

`deployments/docker/Dockerfile` builds a non-root container running the
supervisor with a bindable config volume; `docker-compose.yml` adds a
`cloudflared` sidecar so the quick-tunnel URL appears in `docker compose logs
tunnel`. The container intentionally has **no Docker socket** and no host
mounts beyond `/workspace` and `/data`.

## 6. SSH access (optional, for humans)

The MCP tools cover terminal/file access for agents; SSH is for interactive
debugging only:

- Hosted runners: no inbound SSH. Use Tailscale (`tailscale/github-action`
  with an OAuth key) or reverse-SSH to a bastion you control.
- Self-hosted VMs: SSH on 22 restricted by security group, key-only auth, or
  Tailscale SSH for identity-based access.
- The descriptor's `ssh_endpoint` field is populated only when you configure
  an SSH path; the server itself does not manage sshd.

## 7. Verifying a deployment

1. `curl http://127.0.0.1:8080/healthz` — status ok.
2. `curl http://127.0.0.1:9100/state` — supervisor state machine.
3. `workspace-mcp describe` — the published descriptor.
4. From outside: connect an MCP client to `<endpoint>/mcp` with the bearer
   token (see `docs/operations.md` for client configuration), then call
   `workspace_health_check`.
