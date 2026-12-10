# Changelog

All notable changes to this project are documented here. The format follows
Keep a Changelog; versioning is SemVer.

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
