// Package security provides authentication middleware and audit logging for
// the workspace MCP HTTP surface.
package security

import (
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AuthMiddleware wraps next with bearer-token authentication.
// Tokens are compared in constant time. Requests without a valid
// "Authorization: Bearer <token>" header receive 401.
func AuthMiddleware(token string, next http.Handler) http.Handler {
	expected := "Bearer " + token
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if got == "" {
			unauthorized(w, "missing Authorization header")
			return
		}
		// Constant-time comparison guards against timing side channels.
		if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 || len(got) != len(expected) {
			unauthorized(w, "invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="workspace-mcp"`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprintf(w, `{"error":%q}`, msg)
}

// Audit records security-relevant events without logging argument payloads or
// secrets.
type Audit struct {
	mu     sync.Mutex
	logger *slog.Logger
}

// NewAudit builds an audit logger. Pass nil to disable auditing.
func NewAudit(logger *slog.Logger) *Audit {
	return &Audit{logger: logger}
}

// Request records one authenticated MCP HTTP request.
func (a *Audit) Request(r *http.Request, status int, dur time.Duration) {
	if a == nil || a.logger == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.logger.Info("audit",
		"event", "mcp_request",
		"remote", r.RemoteAddr,
		"method", r.Method,
		"path", r.URL.Path,
		"status", status,
		"duration_ms", dur.Milliseconds(),
	)
}

// Event records a lifecycle event such as tool invocation outcomes. Only the
// tool name and status are recorded — never tool arguments, which may contain
// secrets.
func (a *Audit) Event(event, subject, status string) {
	if a == nil || a.logger == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.logger.Info("audit",
		"event", event,
		"subject", subject,
		"status", status,
	)
}

// Sanitize removes obvious secret material from a string destined for logs.
func Sanitize(s string) string {
	for _, prefix := range []string{"Bearer ", "bearer "} {
		if strings.HasPrefix(s, prefix) {
			return "Bearer [REDACTED]"
		}
	}
	return s
}
