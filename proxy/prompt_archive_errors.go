package proxy

import (
	"context"
	"sync"
)

type promptArchiveKey struct{}

type promptBodyArchive struct {
	failureEvidence
	handler  *Handler
	id       int64
	mu       sync.Mutex
	lastHTTP struct {
		first          *byte
		size           int
		digest, status string
	}
}

func promptArchiveFromContext(ctx context.Context) *promptBodyArchive {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(promptArchiveKey{}).(*promptBodyArchive)
	return a
}

// Associate the bounded slice used by retry classification with the full
// transport read. Different attempts with identical prefixes cannot alias.
func (a *promptBodyArchive) rememberHTTP(prefix []byte, digest, status string) {
	if len(prefix) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settled {
		return
	}
	a.lastHTTP.first, a.lastHTTP.size = &prefix[0], len(prefix)
	a.lastHTTP.digest, a.lastHTTP.status = digest, status
}

func (a *promptBodyArchive) httpReceipt(body []byte) (string, string) {
	if a == nil || len(body) == 0 {
		return "", ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastHTTP.first == &body[0] && a.lastHTTP.size == len(body) {
		return a.lastHTTP.digest, a.lastHTTP.status
	}
	return "", ""
}

func archivePromptBody(ctx context.Context, part string, body []byte) (string, string) {
	if ctx == nil || body == nil {
		return "", ""
	}
	a, _ := ctx.Value(promptArchiveKey{}).(*promptBodyArchive)
	if a == nil {
		return "", ""
	}
	return a.stage(part, body)
}

type upstreamHandshakeEvidence interface{ UpstreamHandshakeBody() ([]byte, bool) }

func archiveHandshakeBody(ctx context.Context, evidence upstreamHandshakeEvidence) (string, string) {
	body, complete := evidence.UpstreamHandshakeBody()
	digest, status := archivePromptBody(ctx, "error_raw", body)
	if status == "recorded" && !complete {
		status = "transport_prefix"
	}
	return digest, status
}

func rememberPromptUpstreamError(ctx context.Context, evidence *diagnosticError, body []byte) {
	if evidence == nil {
		return
	}
	if digest, status := promptArchiveFromContext(ctx).httpReceipt(body); status != "" {
		evidence.ArchiveDigest, evidence.ArchiveStatus = digest, status
		return
	}
	evidence.ArchiveDigest, evidence.ArchiveStatus = archivePromptBody(ctx, "error_raw", body)
}

func rememberPromptSubmittedBody(ctx context.Context, shape *diagnosticRequestShape, body []byte) {
	if shape != nil {
		shape.ArchiveDigest, shape.ArchiveStatus = archivePromptBody(ctx, "submitted", body)
	}
}
