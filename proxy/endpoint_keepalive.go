package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/security"
)

// Error responses are inspected as a bounded prefix. Success JSON has a
// separate, larger budget so media-bearing responses are not capped at 1 MiB.
const maxUpstreamResponseBodyBytes = 64 << 20

func readUpstreamErrorBody(ctx context.Context, reader io.Reader) ([]byte, error) {
	ctx = bindDiagnosticAttempt(ctx)
	body, err := readAllWithContinuousRetryKeepalive(ctx, io.LimitReader(reader, maxUpstreamErrorBodyBytes))
	a := promptArchiveFromContext(ctx)
	if handshake, ok := reader.(upstreamHandshakeEvidence); ok && a != nil {
		digest, status := archiveHandshakeBody(ctx, handshake)
		a.rememberHTTP(body, digest, status)
	} else if a != nil && (len(body) == maxUpstreamErrorBodyBytes || err != nil) {
		// Forward/retry only the original prefix. Read to EOF for the opted-in
		// archive, under the same process-wide memory budget as an admitted body.
		status, digest := "read_failed", ""
		if err == nil {
			reservation, _ := security.TryAcquireRequestMemory(0)
			defer reservation.Release()
			all, readErr := readAllWithContinuousRetryKeepalive(ctx, io.TeeReader(io.MultiReader(bytes.NewReader(body), reader), &archiveMemoryCharge{reservation: reservation}))
			if readErr == nil {
				digest, status = archivePromptBody(ctx, "error_raw", all)
			} else if errors.Is(readErr, security.ErrRequestMemoryBudget) {
				status = "memory_exhausted"
			}
		}
		a.rememberHTTP(body, digest, status)
	}
	noteDiagnosticErrorEvidence(ctx, body, "upstream_http", err)
	return body, err
}

type archiveMemoryCharge struct {
	reservation *security.RequestMemoryReservation
	size        int64
}

func (w *archiveMemoryCharge) Write(p []byte) (int, error) {
	w.size += int64(len(p))
	if !w.reservation.TryResize(w.size) {
		return 0, security.ErrRequestMemoryBudget
	}
	return len(p), nil
}

// upstreamResponseReadContext 保留普通请求取消后的有界 usage 补读窗口。
// 持续重试的私有尝试则随下游立即结束，不能因补读而延长重试生命周期。
func upstreamResponseReadContext(downstreamCtx, upstreamCtx context.Context, policy database.ContinuousRetryPolicy) context.Context {
	if continuousRetryBuffersAttempts(policy) || upstreamCtx == nil {
		return downstreamCtx
	}
	return upstreamCtx
}

// readAllLimitedWithContinuousRetryKeepalive 将读取上限与请求级保活组合，
// 用于非流式成功响应及原生协议 JSON 聚合，避免读体阶段长时间没有下游活动。
func readAllLimitedWithContinuousRetryKeepalive(ctx context.Context, reader io.Reader, limit int64) ([]byte, error) {
	ctx = bindDiagnosticAttempt(ctx)
	if limit < 0 {
		return nil, fmt.Errorf("response body limit must be non-negative")
	}
	body, err := readAllWithContinuousRetryKeepalive(ctx, io.LimitReader(reader, limit+1))
	noteDiagnosticResponseRead(ctx, body, err)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return body, nil
}

// activateAnthropicMessagesKeepalive 在选号后应用 Messages 的 Claude 开关，
// relay 和 Codex 路径始终启用保活。
func (h *Handler) activateAnthropicMessagesKeepalive(ctx context.Context, account *auth.Account, stream bool) {
	var store *auth.Store
	if h != nil {
		store = h.store
	}
	if stream && (account == nil || account.IsClaudeOAuth()) {
		setContinuousRetryKeepaliveActive(ctx, store != nil && store.ClaudeStreamKeepaliveEnabled())
		return
	}
	setContinuousRetryKeepaliveActive(ctx, true)
}

// setContinuousRetryKeepaliveActive 支持重试换号时在 relay 与 Claude OAuth
// 的不同保活策略之间切换。
func setContinuousRetryKeepaliveActive(ctx context.Context, active bool) {
	keepalive := continuousRetryKeepaliveForContext(ctx)
	if keepalive == nil {
		return
	}
	if controller, ok := keepalive.(interface{ SetEnabled(bool) }); ok {
		controller.SetEnabled(active)
	}
	if active {
		activateContinuousRetryKeepalive(ctx)
	}
}
