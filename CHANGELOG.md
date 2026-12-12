# Changelog

All notable changes to this project are documented here. The format follows
Keep a Changelog; versioning is SemVer.

## [Unreleased]

### Fixed

- Deployment workflows moved from `deployments/github-actions/` to
  `.github/workflows/` so GitHub Actions can dispatch them (`gh workflow
  list` previously showed only CI).
- The keep-alive workflow's release signal was a local file nothing created,
  so a Mode A job always ran to its deadline. `release-watch.sh` now polls a
  nominated issue for a `/release` comment (optionally addressed to a
  workspace id) as well as the local marker, and has unit tests.
- The supervisor never restarted a dead tunnel: `Manager.Monitor` only flipped
  a flag. A tunnel watchdog now restarts the tunnel, republishes the rotated
  endpoint, and returns READY -> DEGRADED -> READY. Recovery from DEGRADED no
  longer depends on server health *changing* (a tunnel-only outage previously
  never cleared).
- `Manager.Start` no longer blocks up to 7 s on public-IP and Azure IMDS
  probes; they refresh in the background.

### Added

- `WSMCP_TUNNEL_COMMAND` / `tunnel_command` config to override the tunnel
  binary, used by the new connectivity tests.
- Connectivity and supervisor tests covering tunnel start, death detection,
  restart, URL rotation and DEGRADED recovery.

### Changed / added during live verification

- Running the mode A workflow for real uncovered a chain of bugs the unit and
  e2e tests could not see, because they build a Config in Go instead of
  parsing the workflow's JSON. All are fixed and covered:
  - `expires_after` etc. were bare `time.Duration`, so `"120m"` failed to
    parse; a `config.Duration` type now accepts duration strings and legacy
    integer nanoseconds.
  - `auth_token` was tagged `json:"-"` and silently ignored; it is now read,
    and `Config.MarshalJSON` redacts it and the tunnel token.
  - The published endpoint was inconsistent (`none`/`direct`/`tailscale`
    appended `/mcp`, cloudflared did not); all backends now publish a base
    URL.
  - The keep-alive job grepped the supervisor log for the URL, which was
    never logged; it now polls the admin API and the supervisor logs the
    endpoint.
  - The keep-alive poll called `gh api` without `GH_TOKEN`, so every poll
    failed silently; the step now sets it, and `release-watch.sh` reports gh
    failures instead of swallowing them.
  - Cloudflared quick tunnels are rate-limited per egress IP (HTTP 429 on
    shared runner IPs); `--token` named-tunnel support added, with a
    `tunnel_token_secret` input.
  - Tunnel failures now fail fast with the tunnel's own output instead of
    waiting the 90 s timeout, and an API host (`api.trycloudflare.com`) in an
    error line is no longer mistaken for the tunnel URL.
- `.github/workflows/verify-release-watch.yml` proves the release signal on a
  real runner, independently of the tunnel.

## [0.1.0] - 2026-12-01

Initial release.

### Added

- Go MCP server (`workspace-mcp`) built on the official
  `github.com/modelcontextprotocol/go-sdk` v1.9.0 with Streamable HTTP
  transport, bearer-token auth, health endpoint, and graceful shutdown.
- 26 workspace tools: filesystem (7), terminal/process (6), git (5),
  environment (4), lifecycle (4).
- Path containment (`FSGuard`) with traversal and symlink-escape rejection,
  size limits, atomic writes, binary-read refusal.
- Bounded background-process registry with output capture, SIGTERM/SIGKILL
  termination, and registry reclamation.
- Workspace supervisor: child-process management with health-based restart,
  lifecycle state machine (PROVISIONING -> ... -> READY/DEGRADED/... ),
  expiry + inactivity policies, RSS ceiling, local admin API, descriptor
  persistence with atomic writes.
- Connectivity manager: private/public IP discovery, Azure IMDS probe,
  cloudflared quick tunnel (default), Tailscale, ngrok, and direct backends.
- GitHub Actions workflows: hosted keep-alive (mode A), persistent
  self-hosted (mode B), ephemeral self-hosted (mode C), and a
  runner-lifecycle verification harness.
- Standalone bootstrap script with OS detection, dependency install,
  credential generation, systemd/detached supervisor, health verification.
- Docker image and compose deployment (non-root, no Docker socket).
- Documentation: research (fully cited), architecture with ADRs, deployment,
  security, operations.
- Tests: unit (containment, auth, filesystem, registry, state machine,
  networking), integration (real MCP client over Streamable HTTP), and
  end-to-end (agent workflow + real supervisor spawning the real binary).

### Known limitations

- GitHub-hosted mode A workspaces are bounded by the 6-hour job limit and do
  not survive job end or cancellation (platform behavior; documented).
- cloudflared quick tunnels produce randomized URLs per run.
- Single bearer token per workspace (rotation via config + restart).
