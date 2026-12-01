package proxy

import (
	"context"
	"net/http"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	selectionPinned               auth.AccountSelectionReason = "pinned"
	selectionRetainedHTTPFallback auth.AccountSelectionReason = "retained_http_fallback"
)

const codexSelectionAttemptKey = "codex_account_selection_attempt"

// One entry per handler loop attempt, independent of the number of upstream
// transport rounds (e.g. folded continuation rounds) under that selection.
type codexSelectionAttempt struct {
	accountID         int64
	index             int
	reason            auth.AccountSelectionReason
	endpoint          string
	model             string
	stream            bool
	viaWebsocket      bool
	started           time.Time
	failureStatus     int
	failureKind       string
	busyEvidence      *wsBusyAcquireError
	failureDurationMs int
	logged            bool
}

func currentCodexSelectionAttempt(c *gin.Context) *codexSelectionAttempt {
	if c == nil {
		return nil
	}
	value, _ := c.Get(codexSelectionAttemptKey)
	attempt, _ := value.(*codexSelectionAttempt)
	return attempt
}

func setCodexSelectionAttempt(c *gin.Context, account *auth.Account, index int, reason auth.AccountSelectionReason, endpoint, model string, stream bool) {
	if account == nil || account.IsRelayStyle() || reason == "" {
		return
	}
	c.Set(codexSelectionAttemptKey, &codexSelectionAttempt{
		accountID: account.ID(), index: index, reason: reason, endpoint: endpoint,
		model: model, stream: stream, started: time.Now(),
	})
}

func noteCodexSelectionFailure(c *gin.Context, status int, kind string, viaWebsocket bool) {
	if attempt := currentCodexSelectionAttempt(c); attempt != nil && status >= http.StatusBadRequest {
		attempt.failureStatus, attempt.failureKind, attempt.viaWebsocket = status, kind, viaWebsocket
		attempt.failureDurationMs = int(time.Since(attempt.started).Milliseconds())
	}
}

func noteCodexSelectionRequestError(c *gin.Context, err error, kind string, viaWebsocket bool) {
	attempt := currentCodexSelectionAttempt(c)
	if attempt == nil {
		return
	}
	status, _, ok := continuousRetryHTTPErrorDetails(err)
	if !ok || status < http.StatusBadRequest {
		status = logStatusUpstreamStreamBreak
	}
	if kind == "" {
		kind = diagnosticTransportKind(err)
	}
	attempt.busyEvidence = wsBusyEvidence(err)
	noteCodexSelectionFailure(c, status, kind, viaWebsocket)
}

func addCodexSelectionReason(raw string, reason auth.AccountSelectionReason) string {
	if reason == "" {
		return raw
	}
	const base = `{"schema":2}`
	if !gjson.Valid(raw) || !gjson.Parse(raw).IsObject() {
		minimal, _ := sjson.Set(base, "selection_reason", string(reason))
		return minimal
	}
	if merged, err := sjson.Set(raw, "selection_reason", string(reason)); err == nil && len(merged) <= database.MaxUsageDiagnosticContextBytes {
		return merged
	}
	minimal, _ := sjson.Set(`{"schema":2,"capture_status":"size_limit"}`, "selection_reason", string(reason))
	for _, field := range []string{"response_timing", "error", "outcome"} {
		if value := gjson.Get(raw, field); value.Exists() {
			if merged, err := sjson.SetRaw(minimal, field, value.Raw); err == nil && len(merged) <= database.MaxUsageDiagnosticContextBytes {
				minimal = merged
			}
		}
	}
	return minimal
}

func applyCodexSelectionUsage(c *gin.Context, input *database.UsageLogInput) {
	attempt := currentCodexSelectionAttempt(c)
	if attempt == nil || input == nil || attempt.accountID != input.AccountID || attempt.index != input.AttemptIndex || input.HiddenContinuationRound {
		return
	}
	input.DiagnosticContext = addCodexSelectionReason(input.DiagnosticContext, attempt.reason)
	attempt.logged = true
}

// Failed attempts that exit before the normal usage sink still need a row.
// Use the existing diagnostic-only billing/aggregation exclusion; never send
// them through the normal usage sink or count them against request budgets.
func (h *Handler) finishCodexSelectionAttempt(c *gin.Context, retry bool) {
	attempt := currentCodexSelectionAttempt(c)
	if attempt == nil {
		return
	}
	c.Set(codexSelectionAttemptKey, nil)
	if attempt.logged || h.db == nil || h.db.GetUsageLogMode() == database.UsageLogModeOff || attempt.failureStatus == 0 {
		return
	}
	trace := snapshotUpstreamTrace(c.Request.Context())
	input := &database.UsageLogInput{
		RequestID: trace.RequestID, ParentRequestID: trace.ParentRequestID,
		AccountID: attempt.accountID, Channel: database.UpstreamChannelCodex,
		Endpoint: attempt.endpoint, InboundEndpoint: attempt.endpoint, Model: attempt.model,
		AttemptIndex: attempt.index, IsRetryAttempt: retry, Stream: attempt.stream, ViaWebsocket: attempt.viaWebsocket,
		StatusCode: attempt.failureStatus, DurationMs: attempt.failureDurationMs,
		InternalReason: "dispatch_terminal_diagnostic", UpstreamErrorKind: attempt.failureKind,
		DiagnosticContext: addCodexSelectionReason("", attempt.reason),
	}
	if attempt.busyEvidence != nil {
		input.DiagnosticContext, _ = sjson.Set(input.DiagnosticContext, "attempt.ws_busy", attempt.busyEvidence)
	}
	populateAPIKeyMetaFromContext(c, input)
	populateClientIPFromRequest(c, input)
	_ = h.db.InsertUsageLog(context.Background(), input)
}
