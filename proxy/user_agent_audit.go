package proxy

import (
	"context"
	"strings"
	"sync"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

const maxUsageLogUserAgentLength = 2048

type userAgentAuditContextKey struct{}
type attemptUserAgentAuditContextKey struct{}

type userAgentAudit struct {
	mu                sync.RWMutex
	upstreamUserAgent string
	upstreamKnown     bool
	attempts          int
}

func withUserAgentAudit(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if userAgentAuditFromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, userAgentAuditContextKey{}, &userAgentAudit{})
}

func userAgentAuditFromContext(ctx context.Context) *userAgentAudit {
	if ctx == nil {
		return nil
	}
	audit, _ := ctx.Value(userAgentAuditContextKey{}).(*userAgentAudit)
	return audit
}

// A selection owns its UA observation even if an abandoned executor still
// holds the previous attempt's context. The request-wide attempt count is unchanged.
func withAttemptUserAgentAudit(ctx context.Context) context.Context {
	return context.WithValue(ctx, attemptUserAgentAuditContextKey{}, &userAgentAudit{})
}

func upstreamUserAgentAuditTarget(ctx context.Context) *userAgentAudit {
	if ctx != nil {
		if audit, ok := ctx.Value(attemptUserAgentAuditContextKey{}).(*userAgentAudit); ok {
			return audit
		}
	}
	return userAgentAuditFromContext(ctx)
}

func resetUpstreamUserAgentAudit(ctx context.Context) {
	resetUpstreamAttemptTrace(ctx)
	if audit := upstreamUserAgentAuditTarget(ctx); audit != nil {
		audit.mu.Lock()
		audit.upstreamUserAgent = ""
		audit.upstreamKnown = false
		audit.mu.Unlock()
	}
}

// RecordUpstreamUserAgent records the final User-Agent used for an upstream
// HTTP request or WebSocket handshake. An empty value is meaningful when the
// WebSocket User-Agent has explicitly been disabled.
func RecordUpstreamUserAgent(ctx context.Context, userAgent string) {
	if audit := upstreamUserAgentAuditTarget(ctx); audit != nil {
		audit.mu.Lock()
		audit.upstreamUserAgent = normalizeUsageLogUserAgent(userAgent)
		audit.upstreamKnown = true
		audit.mu.Unlock()
	}
}

func upstreamUserAgentAudit(ctx context.Context) (string, bool) {
	audit := upstreamUserAgentAuditTarget(ctx)
	if audit == nil {
		return "", false
	}
	audit.mu.RLock()
	defer audit.mu.RUnlock()
	return audit.upstreamUserAgent, audit.upstreamKnown
}

func attachUserAgentAudit(c *gin.Context) {
	if c == nil || c.Request == nil {
		return
	}
	c.Request = c.Request.WithContext(withUserAgentAudit(c.Request.Context()))
}

type userAgentSnapshot struct {
	client, upstream string
	upstreamKnown    bool
}

func snapshotUserAgents(c *gin.Context) userAgentSnapshot {
	if c == nil || c.Request == nil {
		return userAgentSnapshot{}
	}
	upstream, known := upstreamUserAgentAudit(c.Request.Context())
	return userAgentSnapshot{client: normalizeUsageLogUserAgent(c.GetHeader("User-Agent")), upstream: upstream, upstreamKnown: known}
}

func (s userAgentSnapshot) upstreamState() string {
	switch {
	case !s.upstreamKnown:
		return "not_observed"
	case s.upstream == "":
		return "explicit_empty"
	default:
		return "observed"
	}
}

func (s userAgentSnapshot) apply(input *database.UsageLogInput) {
	input.ClientUserAgent = s.client
	if s.upstreamKnown {
		input.UpstreamUserAgent = s.upstream
		input.UserAgentOverridden = s.client != s.upstream
	}
}

func populateUserAgentMetaFromRequest(c *gin.Context, input *database.UsageLogInput) {
	if c != nil && c.Request != nil && input != nil {
		snapshotUserAgents(c).apply(input)
	}
}

func normalizeUsageLogUserAgent(userAgent string) string {
	userAgent = strings.ToValidUTF8(strings.TrimSpace(userAgent), "")
	if len(userAgent) <= maxUsageLogUserAgentLength {
		return userAgent
	}
	return strings.ToValidUTF8(userAgent[:maxUsageLogUserAgentLength], "")
}

// WithUpstreamIdentityAudit lets internal probes record the actual outbound UA
// without exposing authorization headers or borrowing a downstream identity.
func WithUpstreamIdentityAudit(ctx context.Context) context.Context { return withUserAgentAudit(ctx) }

func UpstreamIdentityAudit(ctx context.Context) (string, bool) { return upstreamUserAgentAudit(ctx) }

// UpstreamAttemptCount includes transport retries made by a shared executor.
func UpstreamAttemptCount(ctx context.Context) int {
	if audit := userAgentAuditFromContext(ctx); audit != nil {
		audit.mu.RLock()
		defer audit.mu.RUnlock()
		return audit.attempts
	}
	return 0
}
func recordUpstreamAttempt(ctx context.Context) {
	if audit := userAgentAuditFromContext(ctx); audit != nil {
		audit.mu.Lock()
		audit.attempts++
		audit.mu.Unlock()
	}
}
