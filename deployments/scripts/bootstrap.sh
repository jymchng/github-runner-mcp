#!/usr/bin/env bash
# bootstrap.sh - standalone workspace bootstrap (no GitHub Actions required).
#
# Detects the OS, installs dependencies, builds or downloads the workspace-mcp
# binary, generates credentials, configures and starts the supervisor, and
# verifies health. Suitable for self-hosted VMs and containers.
#
# Usage:
#   sudo ./bootstrap.sh [--root /opt/agent-workspace] [--tunnel cloudflared]
#                       [--binary /path/to/workspace-mcp] [--expires 24h]
#
# The generated bearer token is stored ONLY in the config file (0600); it is
# printed once at the end of bootstrap for the operator to copy (stdout only,
# not captured by CI logs in self-hosted contexts).
set -euo pipefail

WS_ROOT="/opt/agent-workspace"
TUNNEL="cloudflared"
BINARY=""
EXPIRES="24h"

while [ $# -gt 0 ]; do
  case "$1" in
    --root) WS_ROOT="$2"; shift 2 ;;
    --tunnel) TUNNEL="$2"; shift 2 ;;
    --binary) BINARY="$2"; shift 2 ;;
    --expires) EXPIRES="$2"; shift 2 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

log() { printf '[bootstrap] %s\n' "$*"; }

# --- OS detection -----------------------------------------------------------
if [ -r /etc/os-release ]; then
  # shellcheck disable=SC1091
  . /etc/os-release
  log "detected OS: ${ID:-unknown} ${VERSION_ID:-}"
else
  log "warning: /etc/os-release missing; continuing with generic steps"
fi

ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) GOARCH=amd64 ;;
  aarch64|arm64) GOARCH=arm64 ;;
  *) log "unsupported architecture $ARCH"; exit 1 ;;
esac

# --- Dependencies -----------------------------------------------------------
need_cmds="curl git openssl"
for c in $need_cmds; do
  if ! command -v "$c" > /dev/null 2>&1; then
    log "installing missing command: $c"
    if command -v apt-get > /dev/null; then apt-get update -qq && apt-get install -y -qq curl git openssl ca-certificates
    elif command -v dnf > /dev/null; then dnf install -y curl git openssl ca-certificates
    elif command -v yum > /dev/null; then yum install -y curl git openssl ca-certificates
    elif command -v apk > /dev/null; then apk add --no-cache curl git openssl ca-certificates
    else log "cannot install $c automatically; install it and re-run"; exit 1; fi
  fi
done

# --- Binary -----------------------------------------------------------------
if [ -z "$BINARY" ]; then
  if command -v go > /dev/null 2>&1; then
    log "building workspace-mcp from source"
    PROJECT_DIR=$(cd "$(dirname "$0")/../.." && pwd)
    (cd "$PROJECT_DIR" && go build -trimpath -ldflags "-s -w" -o /usr/local/bin/workspace-mcp ./cmd/workspace-mcp)
    BINARY=/usr/local/bin/workspace-mcp
  else
    log "Go not found; attempting binary download from releases (set --binary to override)"
    # Replace VERSION and REPO with your release coordinates.
    VERSION="v0.1.0"
    REPO="https://github.com/yourorg/github-runner-mcp/releases/download/${VERSION}"
    curl -fsSL -o /usr/local/bin/workspace-mcp "${REPO}/workspace-mcp-linux-${GOARCH}"
    chmod +x /usr/local/bin/workspace-mcp
    BINARY=/usr/local/bin/workspace-mcp
  fi
fi
[ -x "$BINARY" ] || { log "binary $BINARY is not executable"; exit 1; }
log "using binary: $BINARY"

# --- Workspace + credentials ------------------------------------------------
mkdir -p "$WS_ROOT/.workspace"
chmod 700 "$WS_ROOT/.workspace"
TOKEN=$(openssl rand -hex 32)
WS_ID="ws-$(hostname)-$(date +%s)"

cat > "$WS_ROOT/.workspace/config.json" <<EOF
{
  "workspace_id": "$WS_ID",
  "workspace_root": "$WS_ROOT",
  "state_dir": "$WS_ROOT/.workspace",
  "runner_type": "self-hosted-persistent",
  "runner_id": "$(hostname)",
  "listen_addr": "127.0.0.1:8080",
  "admin_addr": "127.0.0.1:9100",
  "auth_token": "$TOKEN",
  "tunnel": "$TUNNEL",
  "expires_after": "$EXPIRES",
  "log_level": "info"
}
EOF
chmod 600 "$WS_ROOT/.workspace/config.json"

# --- cloudflared (default backend) ------------------------------------------
if [ "$TUNNEL" = "cloudflared" ] && ! command -v cloudflared > /dev/null 2>&1; then
  log "installing cloudflared"
  CF_ARCH="amd64"; [ "$GOARCH" = "arm64" ] && CF_ARCH="arm64"
  curl -fsSL -o /usr/local/bin/cloudflared \
    "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-${CF_ARCH}"
  chmod +x /usr/local/bin/cloudflared
fi

# --- Supervisor (systemd when available, detached otherwise) -----------------
if command -v systemctl > /dev/null 2>&1 && [ "$(ps -p 1 -o comm=)" = "systemd" ]; then
  log "installing systemd unit workspace-supervisor.service"
  cat > /etc/systemd/system/workspace-supervisor.service <<EOF
[Unit]
Description=github-runner-mcp workspace supervisor
After=network-online.target

[Service]
User=$(id -un)
Environment=WSMCP_CONFIG=$WS_ROOT/.workspace/config.json
ExecStart=$BINARY supervisor
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable --now workspace-supervisor.service
else
  log "systemd unavailable; starting detached supervisor"
  setsid nohup env WSMCP_CONFIG="$WS_ROOT/.workspace/config.json" "$BINARY" supervisor \
    > "$WS_ROOT/.workspace/supervisor.log" 2>&1 &
fi

# --- Health verification -----------------------------------------------------
log "waiting for the workspace to become READY"
for i in $(seq 1 60); do
  if curl -fsS "http://127.0.0.1:8080/healthz" > /dev/null 2>&1; then
    break
  fi
  sleep 2
done
if ! curl -fsS "http://127.0.0.1:8080/healthz" > /dev/null 2>&1; then
  log "server did not become healthy; recent log:"
  tail -30 "$WS_ROOT/.workspace/supervisor.log" 2>/dev/null || true
  exit 1
fi

ENDPOINT=$(WSMCP_CONFIG="$WS_ROOT/.workspace/config.json" "$BINARY" describe | grep -o '"mcp_endpoint": *"[^"]*"' | cut -d'"' -f4 || true)

cat <<SUMMARY

=====================================================================
 Workspace bootstrap complete
  workspace id : $WS_ID
  mcp (local)  : http://127.0.0.1:8080/mcp
  endpoint     : ${ENDPOINT:-<see supervisor log; tunnel may still be forming>}
  auth token   : $TOKEN
                 (stored only in $WS_ROOT/.workspace/config.json)
  config       : $WS_ROOT/.workspace/config.json
  shutdown     : curl -X POST http://127.0.0.1:9100/shutdown
=====================================================================
Store the auth token securely (password manager / secret store). It is shown
here exactly once and never logged by the server.
SUMMARY
