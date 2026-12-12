# Research: GitHub Actions Runners as Ephemeral Coding Workspaces

Project: `github-runner-mcp` v0.1.0
Status: final (research-based; live experiments delegated to the harness in
`.github/workflows/verify-runner-lifecycle.yml` — see §8).

Every claim in this document is backed by an official GitHub / MCP / Cloudflare
documentation page, an authoritative repository, or a maintainer-adjacent
community discussion that is explicitly linked. Where official documentation
does not state a behavior, the claim is marked **[inference]** and the harness
workflow exists to verify it on a live runner.

---

## 1. GitHub Actions Runner Architecture

### 1.1 GitHub-hosted runners

- A GitHub-hosted runner is a **fresh virtual machine provisioned for each
  job** and destroyed when the job ends. The official docs state: "If you use a
  GitHub-hosted runner, each job runs in a fresh instance of a runner image"
  ([Choosing the runner for a job](https://docs.github.com/actions/using-jobs/choosing-the-runner-for-a-job)),
  and the hosted-runner concept page describes runners as ephemeral VMs that are
  "automatically decommissioned" after the job
  ([GitHub-hosted runners](https://docs.github.com/en/actions/concepts/runners/github-hosted-runners)).
- Hosted runners execute on **Azure VMs**. The Azure Instance Metadata Service
  (IMDS) at the non-routable address `169.254.169.254` is reachable from within
  Azure VMs and reports instance and network metadata
  ([Azure IMDS](https://learn.microsoft.com/en-us/azure/virtual-machines/instance-metadata-service)).
- **Networking**: hosted runners have outbound Internet access. There is **no
  inbound connectivity**: the VM sits behind NAT and no public port is
  reachable. The public egress IP observed by external services is not an
  address that can be connected back to.
- **Hard limits** ([Actions limits](https://docs.github.com/en/actions/reference/limits)):

  | Limit | Value | Note |
  | --- | --- | --- |
  | Job execution time (hosted) | **6 hours** | job terminated and fails |
  | Workflow run time | 35 days | includes queueing and approvals |
  | Environment approval gate | up to 30 days | job waits before starting |
  | Job matrix | 256 jobs | — |
  | `timeout-minutes` | default 360 | cancels the job |

### 1.2 Self-hosted runners

- A self-hosted runner is a machine (VM, bare metal, container, Kubernetes pod)
  that the user controls. The runner application (`Runner.Listener`) polls the
  GitHub job queue over **outbound HTTPS (443)**. **No inbound ports are
  required** — confirmed repeatedly in the official community forums
  ([discussion #26630](https://github.com/orgs/community/discussions/26630),
  [discussion #25107](https://github.com/orgs/community/discussions/25107)) and
  the self-hosted runners reference
  ([Self-hosted runners reference](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)).
- **Registration**: runners authenticate with a **registration token** obtained
  from the REST API (`POST /repos/{owner}/{repo}/actions/runners/registration-token`)
  ([REST API: self-hosted runners](https://docs.github.com/en/rest/actions/self-hosted-runners)).
  The token is **time-limited and expires after one hour**
  ([Adding self-hosted runners](https://docs.github.com/actions/hosting-your-own-runners/adding-self-hosted-runners)).
  After registration, the runner stores its credentials in `.runner` /
  `.credentials` and exchanges them for a long-lived OAuth token used for
  polling.
- **Ephemeral mode**: `config.sh --ephemeral` registers a runner for exactly
  one job; the runner deregisters itself after the job
  ([GitHub changelog, 2021-09-20](https://github.blog/changelog/2021-09-20-github-actions-ephemeral-self-hosted-runners-new-webhooks-for-auto-scaling/)).
  Deregistration is not instantaneous in all failure paths (e.g. abrupt
  termination leaves an "offline" entry for a while)
  ([actions/runner #2809](https://github.com/actions/runner/issues/2809)).
- **Limits**: a self-hosted job may run up to **5 days**; a job may queue for
  24 hours; runner registrations are rate-limited to 1500 per 5 minutes per
  repo/org/enterprise
  ([Actions limits](https://docs.github.com/en/actions/reference/limits)).
- **Persistence**: the filesystem and processes on a self-hosted machine are
  owned by the operator, not by GitHub. What survives a job is a matter of how
  the runner is hosted (VM vs container vs `--ephemeral` + cleanup scripts).

### 1.3 Key differences at a glance

| Property | GitHub-hosted | Self-hosted |
| --- | --- | --- |
| Machine owner | GitHub (Azure) | you |
| Lifetime | exactly one job, <= 6 h | as long as the machine runs |
| Inbound connectivity | none (NAT) | whatever you configure |
| Post-job process survival | impossible | possible (OS-level, outside runner) |
| Registration cost | none | registration token (1 h TTL) |
| Cleanup | automatic VM destruction | your responsibility |
| Custom environment | runner images only | arbitrary |

---

## 2. Workflow Suspension and Continuation (critical analysis)

The core question: *can a workflow be "paused" while its runner keeps serving,
or can execution ownership be transferred to an independent supervisor?*

### 2.1 What GitHub actually offers

There is **no first-class "suspend" primitive** for a running workflow. The
orchestrator either runs a job, waits (queue/approval/concurrency), or
cancels/finishes it. The official
[workflow cancellation reference](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-cancellation)
documents only cancellation semantics.

### 2.2 What happens on cancellation and at job end

Official cancellation semantics
([workflow cancellation reference](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-cancellation),
[Stack Overflow corroboration](https://stackoverflow.com/questions/77649130/intercept-github-workflow-cancellation-on-docker-container)):

1. The runner machine sends **SIGINT (Ctrl-C)** to the **entry process of the
   currently running step**.
2. If the process is still running after **~7.5 s**, it sends **SIGTERM
   (Ctrl-Break)**.
3. If it is still running after **~2.5 s**, the runner terminates it forcibly
   (SIGKILL) and performs job cleanup.

Critical, experimentally-corroborated details (community, with repro repos):

- **Only the top-level process of the step is signaled.** Child processes of
  the step's entry process receive *no* signal; they are later killed by the
  runner's process-tree cleanup
  ([discussion #26311](https://github.com/orgs/community/discussions/26311),
  [discussion #59652](https://github.com/orgs/community/discussions/59652),
  [signal-handling demo](https://github.com/ringerc/github-actions-signal-handling-demo)).
- The runner **deliberately kills background/leftover processes** during job
  cleanup; overriding the runner's process tracking is treated as tampering
  ([actions/runner #598 "Disable process cleanup"](https://github.com/actions/runner/issues/598),
  [Elastic detection rule for RUNNER_TRACKING_ID tampering](https://www.elastic.co/guide/en/security/8.19/tampering-with-runner-tracking-id-in-github-actions-runners.html)).
- There is **no supported way to detach a process so it survives the job's
  end** ([discussion #26925](https://github.com/orgs/community/discussions/26925)).

Verdict matrix — which processes survive each operation:

| Operation | Step's top-level process | Its children | Detached nohup/setsid process | The machine |
| --- | --- | --- | --- | --- |
| Job ends normally | reaped by runner | killed in cleanup | killed in cleanup **[inference: strong]** — cleanup kills the tracked tree; see #598/#26925 | hosted: destroyed; self-hosted: survives |
| Workflow cancelled | SIGINT -> SIGTERM -> SIGKILL | killed (no signals) | killed in cleanup | hosted: destroyed; self-hosted: survives |
| Job hits 6 h limit | terminated, job fails | killed | killed | hosted: destroyed |
| `--ephemeral` self-hosted finishes job | n/a (runner exits, deregisters) | n/a | **can survive** if managed outside the runner (systemd/detached) | survives |

**Conclusion A (hosted):** a GitHub-hosted runner cannot outlive its job, and
nothing running inside it can be reliably detached past the job. The only way
to use a hosted runner as a serving workspace is to **keep the job alive** (a
blocking "pause" step) for the whole time the workspace is needed, bounded by
the 6-hour job limit.

**Conclusion B (self-hosted):** execution ownership *can* be transferred. The
workflow runs *on* the self-hosted machine, bootstraps the workspace, hands
control to a supervisor process managed **outside the runner process tree**
(systemd unit, or `setsid`/`nohup` detached), and the job may then end. The
supervisor, the MCP server, and any tunnels are ordinary OS processes owned by
the operator. With `--ephemeral`, the runner also deregisters itself, leaving
a clean machine that still runs the workspace.

**Conclusion C (transfer pattern):** "pausing a workflow" is therefore
implemented, in practice, as *keep the workflow's step running and block on a
release signal* (see §3), or as *end the workflow and let an external
supervisor own the machine* (self-hosted). Both patterns are implemented in
this project.

### 2.3 Evaluated alternatives

| Architecture | Persist after workflow? | Inbound access | Complexity | Chosen? |
| --- | --- | --- | --- | --- |
| GitHub-hosted + keep-alive step | no (<= 6 h) | tunnel only | low | **yes (mode A)** |
| Persistent self-hosted runner + supervisor | yes | tunnel or direct IP | medium | **yes (mode B)** |
| Ephemeral self-hosted runner + supervisor | yes | tunnel or direct IP | medium-high | **yes (mode C)** |
| Docker-based runner containers (ARC) | per-pod | tunnel / ingress | high (needs K8s) | documented, not primary |
| Hosted runner provisions an external VM | yes (the VM) | cloud-controlled | high (cloud API creds) | out of scope for v0.1.0 |

**Recommended architecture** (and the one implemented): an ephemeral/persistent
**self-hosted** runner for full-lifecycle workspaces, plus a **hosted
keep-alive** mode for short-lived, zero-infrastructure sessions — both
presenting the same MCP interface. The hosted mode is explicitly documented as
**not persistent** and bounded by the 6-hour job cap; no claim is made that a
hosted runner can remain alive indefinitely.

---

## 3. Workflow Pause-for-Debugging Patterns (background research)

The user-visible behavior of "the workflow serves and pauses execution" is
built from patterns that the community already uses for interactive debugging:

1. **Blocking keep-alive step (tmate pattern).**
   [mxschmitt/action-tmate](https://github.com/mxschmitt/action-tmate) keeps a
   hosted runner alive indefinitely (until the job timeout) by blocking in a
   step while the user debugs over SSH, and supports releasing the job by
   creating an empty file (`touch continue`) — the connection string is printed
   into the job logs every 5 s. This project copies that interaction model:
   the job serves the MCP endpoint, prints the endpoint/IP into the logs, and
   blocks until a release file appears or a deadline passes
   ([action-tmate README](https://github.com/mxschmitt/action-tmate),
   [usage write-up](https://til.simonwillison.net/github-actions/debug-tmate)).
2. **Poll-for-release-signal.** A step loops, polling for a marker (a file
   committed to a branch, an issue comment, or a `workflow_dispatch`
   payload) before continuing. tmate's `continue` file is a local special case;
   remote release is implemented in this project via the GitHub API (checked
   every 15 s, `deployments/scripts/release-watch.sh`) so the workspace can be
   released from anywhere by commenting `/release` on a nominated issue.
3. **Environment approval gates (true workflow pause).** A job targeted at a
   deployment environment with required reviewers blocks **before starting**
   for up to 30 days ([Actions limits](https://docs.github.com/en/actions/reference/limits),
   [Managing environments](https://docs.github.com/actions/deployment/environments/managing-environments-for-deployment)).
   Useful to gate *provisioning*, not to pause a *serving* job — the pause must
   be inside the job.

---

## 4. SSH Access

- **Hosted runners cannot accept inbound SSH.** Any SSH access requires an
  outbound tunnel: reverse SSH to a host you control (`ssh -R`), or an overlay
  network such as **Tailscale** (WireGuard-based; the
  [tailscale/github-action](https://github.com/tailscale/github-action)
  joins the runner to a tailnet using an OAuth/OIDC token, enabling `tailscale
  ssh` with ACL-restricted, key-based access).
- **Self-hosted runners on cloud VMs** can expose SSH directly on a public IP,
  restricted by security groups and key-only auth; the runner itself still
  needs no inbound ports.
- Recommendation (implemented): **Tailscale for SSH** (identity-based, NAT
  traversing, no exposed ports) as the primary SSH path; reverse-SSH to an
  operator-provided bastion as the fallback; direct SSH only for self-hosted
  VMs with locked-down security groups. SSH is optional for the MCP workflow —
  the MCP tools already cover terminal/file access; SSH is for interactive
  human debugging, mirroring the tmate pattern of §3.

## 5. HTTP Connectivity (exposing the MCP endpoint)

| Option | Auth/TLS | Signup | Reliability | Notes |
| --- | --- | --- | --- | --- |
| **Cloudflare quick tunnel** (`cloudflared tunnel --url`) | TLS at edge; optional protected mode | **none** | good; URL is random per run | official: "temporary trycloudflare.com URL... no account or domain" ([Quick Tunnels](https://developers.cloudflare.com/tunnel/get-started/quick-tunnels)); [protected quick tunnels](https://blog.cloudflare.com/protected-quick-tunnels) add account-less auth |
| Cloudflare named tunnel | TLS + Cloudflare Access policies | free account + domain | high | requires credentials file; best for self-hosted long-lived |
| **Tailscale** serve/funnel | WireGuard, identity-based | free account + OAuth token | high | private by default; `funnel` for public |
| ngrok | TLS, token auth | free tier | good; random URL on free tier | simple, rate-limited |
| Direct public IP (self-hosted VM) | bring-your-own TLS (Caddy/certbot) | none | high | requires inbound 443 open; not possible on hosted |
| Self-hosted reverse proxy + DNS | TLS | none | medium | requires operator infrastructure |

**Decision:** `cloudflared` quick tunnel is the **default** (zero signup,
works on hosted *and* self-hosted, TLS at the edge); Tailscale and ngrok are
supported as configured alternatives; direct-IP binding is supported for
self-hosted VMs. The tunnel URL is the **externally reachable MCP endpoint**;
the runner's own public/private IPs are reported separately and are *not*
assumed routable.

## 6. MCP Protocol

- Current specification revisions: **2025-11-25** (latest GA revision at
  research time) and 2026-07-28 (newest). The official
  [transports page](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)
  defines **Streamable HTTP** as the remote transport, replacing HTTP+SSE:
  - one MCP endpoint (e.g. `https://host/mcp`) handling **POST** (every
    client message) and **GET** (optional server-initiated SSE stream);
  - clients send `Accept: application/json, text/event-stream`;
  - notifications/responses are answered with **202 Accepted**;
  - sessions: server may assign an **`MCP-Session-Id`** header at
    initialization; clients echo it on subsequent requests; requests without a
    required session id get **400**; terminated sessions return **404**;
    clients re-initialize after 404; session termination via **DELETE**;
  - `MCP-Protocol-Version` header on subsequent requests (default
    `2025-03-26` when absent); invalid version -> 400;
  - resumability via SSE event IDs and `Last-Event-ID`.
- **Security requirements** from the same page: servers **MUST** validate the
  `Origin` header (403 on invalid), **SHOULD** bind localhost when running
  locally, and **SHOULD** implement authentication. The official SDK
  (`StreamableHTTPOptions`) implements DNS-rebinding protection and request
  body limits by default.
- **Official Go SDK**: `github.com/modelcontextprotocol/go-sdk`
  ([repo](https://github.com/modelcontextprotocol)). At research time the
  latest release is **v1.9.0**. Verified API (via `go doc` on the fetched
  module): `mcp.NewServer`, `mcp.AddTool` (typed input/output schemas inferred
  from Go structs with `jsonschema` tags), `mcp.NewStreamableHTTPHandler(func(*http.Request) *Server, *StreamableHTTPOptions)`,
  client side `mcp.NewClient` + `StreamableClientTransport`. This is the SDK
  used by this project (user decision: official SDK).

## 7. Endpoint Registration Without Leaking Secrets

Options evaluated for publishing the workspace descriptor:

- **Job logs + `$GITHUB_STEP_SUMMARY`**: visible, searchable, no extra
  infra. The MCP endpoint URL is *not* a secret (it is bearer-token
  protected); the **token itself is never printed** — bootstrap generates it,
  stores it in a config file (0600), and the workflow uses `::add-mask::` for
  anything credential-like that transits the log.
- **Workflow artifacts**: good for machine-readable descriptors; retention
  governed by repo settings; downloadable via authenticated API.
- **Committing to a control branch / repository dispatch**: workable for
  automation but writes credentials-adjacent state into git history — rejected
  for secrets, acceptable for redacted descriptors.

Decision: descriptor (redacted, no secrets) goes to **job log + step summary +
optional artifact**; the bearer token travels out-of-band (the operator reads
it from the runner config or a Tailscale-protected path), never through logs
or public workflow outputs, satisfying the security requirements.

## 8. Experimental Verification

Per the project decision, lifecycle claims were verified **from official
documentation and authoritative sources only**. To close the remaining
gap between documentation and observed behavior on a live runner, the harness
workflow
`.github/workflows/verify-runner-lifecycle.yml`
exercises and records, on every dispatch:

- whether a `nohup`/`setsid`-detached process is visible across steps and
  before job end;
- cancellation behavior (SIGINT/SIGTERM delivery to a step leader);
- the runner's cleanup effect on background processes at job end;
- IMDS/public-IP discovery on a hosted runner;
- tunnel bring-up (cloudflared) and endpoint reachability.

Run it via *Actions -> verify-runner-lifecycle -> Run workflow* and archive the
log; the expected outcomes are listed inline in the workflow comments.

## 9. Source Index

1. https://modelcontextprotocol.io/specification/2025-11-25/basic/transports
2. https://github.com/modelcontextprotocol/go-sdk
3. https://docs.github.com/en/actions/reference/limits
4. https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-cancellation
5. https://docs.github.com/en/actions/using-jobs/choosing-the-runner-for-a-job
6. https://docs.github.com/en/actions/concepts/runners/github-hosted-runners
7. https://docs.github.com/en/actions/reference/runners/self-hosted-runners
8. https://docs.github.com/actions/hosting-your-own-runners/adding-self-hosted-runners
9. https://docs.github.com/en/rest/actions/self-hosted-runners
10. https://github.blog/changelog/2021-09-20-github-actions-ephemeral-self-hosted-runners-new-webhooks-for-auto-scaling/
11. https://learn.microsoft.com/en-us/azure/virtual-machines/instance-metadata-service
12. https://developers.cloudflare.com/tunnel/get-started/quick-tunnels
13. https://blog.cloudflare.com/protected-quick-tunnels
14. https://github.com/mxschmitt/action-tmate
15. https://github.com/orgs/community/discussions/26311 (signal handling)
16. https://github.com/orgs/community/discussions/26925 (background process survival)
17. https://github.com/actions/runner/issues/598 (process cleanup)
18. https://github.com/orgs/community/discussions/26630 and #25107 (outbound-only connectivity)
19. https://github.com/tailscale/github-action
20. https://github.com/actions/runner/issues/2809 (ephemeral deregistration timing)
