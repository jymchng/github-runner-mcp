# Workspace MCP server container (self-hosted mode).
# The container runs the supervisor; it owns the server child and the tunnel.
# Build: docker build -f deployments/docker/Dockerfile -t workspace-mcp .
# Run:   docker run -d -p 8080:8080 -e WSMCP_CONFIG=/data/config.json \
#          -v workspace-data:/data workspace-mcp
#
# SECURITY: this container never mounts the Docker socket and runs as a
# non-root user. It exposes only the workspace tools.

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=v0.1.0-docker" \
    -o /out/workspace-mcp ./cmd/workspace-mcp

FROM alpine:3.20
RUN apk add --no-cache git curl openssh-client ca-certificates bash coreutils
RUN adduser -D -u 1000 agent && mkdir -p /workspace /data && chown agent /workspace /data
COPY --from=build /out/workspace-mcp /usr/local/bin/workspace-mcp
# cloudflared for the default tunnel backend
RUN curl -fsSL -o /usr/local/bin/cloudflared \
      https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64 \
    && chmod +x /usr/local/bin/cloudflared
USER agent
ENV WSMCP_WORKSPACE_ROOT=/workspace \
    WSMCP_STATE_DIR=/data \
    WSMCP_LISTEN_ADDR=0.0.0.0:8080 \
    WSMCP_ADMIN_ADDR=127.0.0.1:9100
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s \
  CMD curl -fsS http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/workspace-mcp"]
CMD ["supervisor"]
