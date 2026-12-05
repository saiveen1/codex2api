package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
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

type codexSelectionTraceKey struct{}

// One entry per handler loop attempt, independent of the number of upstream
// transport rounds (e.g. folded continuation rounds) under that selection.
type codexSelectionAttempt struct {
	accountID          int64
	index              int
	reason             auth.AccountSelectionReason
	endpoint           string
	model              string
	stream             bool
	started            time.Time
	parentContext      context.Context
	attemptContext     context.Context
	hiddenContinuation bool
	failure            diagnosticEvent
	failureUA          userAgentSnapshot
	failureKind        string
	logged             bool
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
	attempt := &codexSelectionAttempt{
		accountID: account.ID(), index: index, reason: reason, endpoint: endpoint,
		model: model, stream: stream, started: time.Now(),
	}
	if c.Request != nil {
		attempt.parentContext = c.Request.Context()
		attempt.attemptContext = context.WithValue(withAttemptUserAgentAudit(attempt.parentContext), codexSelectionTraceKey{}, attempt)
		c.Request = c.Request.WithContext(attempt.attemptContext)
	}
	c.Set(codexSelectionAttemptKey, attempt)
}

// Match the native executor's transport overrides for diagnostics only. The
// original request flag still controls the surrounding policy and retry logic.
func codexSelectionUsesWebsocket(account *auth.Account, requested bool) bool {
	return requested && !account.IsCodexAgentIdentity() && WebsocketExecuteFunc != nil
}

// Use the failure the handler is acting on, not the request trace's latest
// round/error (which may not belong to this selection).
func (a *codexSelectionAttempt) captureFailure(c *gin.Context, status int, kind string, viaWebsocket bool, stage string, evidence diagnosticAttempt) {
	trace := snapshotUpstreamTraceForSelection(a.attemptContext, a)
	if stage != "local" {
		evidence.Protocol = "http"
		if viaWebsocket {
			evidence.Protocol = "websocket"
			switch stage {
			case "upstream_http":
				stage = "upstream_handshake"
			case "upstream_stream":
				// The WS adapter's 200 is synthetic; it is not a response status
				// observed for the turn or a fresh handshake on a reused socket.
				evidence.HTTPStatus = 0
			}
		}
	}
	if !a.hiddenContinuation && (evidence.Protocol == "" || evidence.Protocol == trace.Diagnostic.Protocol) {
		evidence.Index = trace.Diagnostic.Index
		copySelectionSubmittedRequest(&evidence, trace.Diagnostic)
	}
	evidence.Error.Source = stage
	e := diagnosticEvent{
		Event: "attempt_outcome", Stage: stage, Outcome: "failure", OutcomeStatus: status,
		RequestID: trace.RequestID, ParentRequestID: diagnosticID(trace.ParentRequestID),
		AccountID: a.accountID, Endpoint: diagnosticEndpoint(a.endpoint), UsageAttempt: a.index,
		Stream: a.stream, Websocket: viaWebsocket, DurationMs: time.Since(a.started).Milliseconds(),
		Request: summarizeDiagnosticRequest(diagnosticAdmittedBody(c)),
		Attempt: evidence, Error: evidence.Error, Kind: diagnosticErrorCode(kind),
	}
	switch {
	case evidence.Transport != "":
		e.Summary = stage + " · " + evidence.Transport
	case stage == "local":
		e.Summary = diagnosticErrorSummaryWithPrefix("Gateway", e.Error)
	case stage == "upstream_stream":
		e.Summary = diagnosticErrorSummaryWithPrefix("Upstream error event", e.Error)
	default:
		e.Summary = diagnosticErrorSummary(evidence.HTTPStatus, e.Error)
	}
	a.failureUA = snapshotUserAgents(c)
	e.UpstreamUAState = a.failureUA.upstreamState()
	a.failure, a.failureKind = e, kind
}

func noteCodexSelectionFailure(c *gin.Context, status int, kind string, viaWebsocket bool) {
	if attempt := currentCodexSelectionAttempt(c); attempt != nil && status >= http.StatusBadRequest {
		attempt.captureFailure(c, status, kind, viaWebsocket, "local", diagnosticAttempt{
			RequestBytes: -1, Error: diagnosticError{Detail: "classified", Code: diagnosticErrorCode(kind)},
		})
	}
}

func selectionHTTPFailureEvidence(status int, body []byte, readErr error) diagnosticAttempt {
	detail := summarizeDiagnosticError(body)
	if readErr != nil {
		detail.ReadError = diagnosticFailureTransport(readErr)
	} else if len(body) == 0 {
		detail.Detail = "empty"
	}
	return diagnosticAttempt{HTTPStatus: status, RequestBytes: -1, Error: detail}
}

func noteCodexSelectionHTTPFailure(c *gin.Context, status int, body []byte, readErr error, viaWebsocket bool) {
	if attempt := currentCodexSelectionAttempt(c); attempt != nil && status >= http.StatusBadRequest {
		evidence := selectionHTTPFailureEvidence(status, body, readErr)
		if c.Request != nil {
			rememberCompletePromptHTTPError(c.Request.Context(), &evidence.Error, body, readErr)
		}
		attempt.captureFailure(c, status, "upstream_http", viaWebsocket, "upstream_http", evidence)
	}
}

func noteCodexSelectionRequestError(c *gin.Context, err error, kind string, viaWebsocket bool) {
	attempt := currentCodexSelectionAttempt(c)
	if attempt == nil || err == nil {
		return
	}
	upstreamStatus, body, hasHTTPResponse := continuousRetryHTTPErrorDetails(err)
	status := upstreamStatus
	if status < http.StatusBadRequest {
		status = logStatusUpstreamStreamBreak
	}
	transport := diagnosticFailureTransport(err)
	detail := diagnosticError{Detail: "unavailable"}
	if kind == "" {
		kind = transport
	}
	var proxyErr *Error
	if errors.As(err, &proxyErr) {
		detail.Code, detail.Type = diagnosticErrorCode(proxyErr.Code), diagnosticErrorCode(proxyErr.Type)
		switch {
		case proxyErr.Code == ErrorCodeUpstreamTimeout:
			// The status on mapped timeouts is a gateway status, not an upstream response.
			hasHTTPResponse, transport = false, "timeout"
		case proxyErr.Code == ErrorCodeUpstreamStreamBreak:
			hasHTTPResponse = false
		case proxyErr.Type != ErrorTypeUpstreamError:
			detail.Detail = "classified"
			attempt.captureFailure(c, status, kind, viaWebsocket, "local", diagnosticAttempt{RequestBytes: -1, Error: detail})
			return
		}
	}
	if hasHTTPResponse {
		evidence := selectionHTTPFailureEvidence(upstreamStatus, body, nil)
		if c.Request != nil && proxyErr == nil {
			// Never archive a synthesized/normalized envelope as provider bytes.
			var handshake upstreamHandshakeEvidence
			if errors.As(err, &handshake) {
				evidence.Error.ArchiveDigest, evidence.Error.ArchiveStatus = archiveHandshakeBody(c.Request.Context(), handshake)
			} else if !viaWebsocket {
				rememberCompletePromptHTTPError(c.Request.Context(), &evidence.Error, body, nil)
			} else if len(body) > 0 && promptArchiveFromContext(c.Request.Context()) != nil {
				evidence.Error.ArchiveStatus = "body_unavailable"
			}
		}
		evidence.WSBusy = wsBusyEvidence(err)
		attempt.captureFailure(c, status, kind, viaWebsocket, "upstream_http", evidence)
		return
	}
	if errors.Is(err, errContinuousRetryDeadlineExceeded) || isContinuousRetryLocalFailure(err) {
		code := "local"
		if errors.Is(err, errContinuousRetryDeadlineExceeded) {
			code = "continuous_retry_timeout"
		}
		attempt.captureFailure(c, status, kind, viaWebsocket, "local", diagnosticAttempt{
			RequestBytes: -1, Error: diagnosticError{Detail: "classified", Code: code},
		})
		return
	}
	stage := "upstream_transport"
	// The WS executor adds this fixed wrapper only at the dial site. A failed
	// response.create write or pool acquisition is not a failed handshake.
	if viaWebsocket {
		for wrapped := err; wrapped != nil; wrapped = errors.Unwrap(wrapped) {
			if strings.HasPrefix(wrapped.Error(), "websocket handshake failed: ") {
				stage = "upstream_handshake"
				break
			}
		}
	}
	attempt.captureFailure(c, status, kind, viaWebsocket, stage, diagnosticAttempt{
		Transport: transport, WSBusy: wsBusyEvidence(err), RequestBytes: -1, Error: detail,
	})
}

func noteCodexSelectionResponseReadFailure(c *gin.Context, status, upstreamStatus int, kind string, readErr error, stream bool) {
	if attempt := currentCodexSelectionAttempt(c); attempt != nil && status >= http.StatusBadRequest {
		stage := "upstream_response"
		if stream {
			stage = "upstream_stream"
		}
		transport := diagnosticFailureTransport(readErr)
		attempt.captureFailure(c, status, kind, false, stage, diagnosticAttempt{
			HTTPStatus: upstreamStatus, Transport: transport, RequestBytes: -1,
			Error: diagnosticError{Detail: "unavailable", ReadError: transport},
		})
	}
}

func noteCodexSelectionStreamFailure(c *gin.Context, outcome streamOutcome, upstreamStatus int, readErr error, viaWebsocket bool) {
	attempt := currentCodexSelectionAttempt(c)
	if attempt == nil || outcome.logStatusCode < http.StatusBadRequest {
		return
	}
	kind := outcome.failureKind
	if outcome.terminalLocal || kind == "continuous_retry_timeout" || outcome.logStatusCode == logStatusClientClosed {
		if kind == "" {
			kind = "client_closed"
		}
		noteCodexSelectionFailure(c, outcome.logStatusCode, kind, viaWebsocket)
		return
	}
	evidence := diagnosticAttempt{HTTPStatus: upstreamStatus, RequestBytes: -1, Error: diagnosticError{Detail: "unavailable"}}
	if len(outcome.failurePayload) != 0 {
		body := responseFailedErrorBody(outcome.failurePayload)
		evidence.Error = summarizeDiagnosticError(body)
		if c.Request != nil {
			rememberPromptUpstreamError(c.Request.Context(), &evidence.Error, outcome.failurePayload)
		}
	} else {
		switch {
		case kind == "timeout" && (readErr == nil || errors.Is(readErr, context.Canceled)):
			evidence.Transport = "timeout"
		case readErr != nil:
			evidence.Transport = diagnosticFailureTransport(readErr)
		case kind == "transport":
			// A clean end of the reader is not necessarily an EOF error from the peer.
			evidence.Transport = "missing_terminal"
		}
	}
	attempt.captureFailure(c, outcome.logStatusCode, kind, viaWebsocket, "upstream_stream", evidence)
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
	for _, field := range []string{"response_timing", "request", "attempt.request", "attempt.request_capture", "attempt.request_encoding", "attempt.request_bytes", "attempt.index", "attempt.protocol", "error", "outcome"} {
		if value := gjson.Get(raw, field); value.Exists() {
			if merged, err := sjson.SetRaw(minimal, field, value.Raw); err == nil && len(merged) <= database.MaxUsageDiagnosticContextBytes {
				minimal = merged
			}
		}
	}
	return minimal
}

// Keep only send-site HTTP/WS evidence, never the WS adapter-input fallback.
// The shape is immutable after capture; replacing a trace round does not mutate it.
func copySelectionSubmittedRequest(dst *diagnosticAttempt, src diagnosticAttempt) {
	if src.Index == 0 || src.Request == nil {
		return
	}
	switch src.RequestCapture {
	case "decoded_transport", "unsupported_encoding", "body_unavailable", "size_limit", "read_error", "decode_error", "websocket_frame":
		dst.Index, dst.Protocol = src.Index, src.Protocol
		dst.Request, dst.RequestCapture = src.Request, src.RequestCapture
		dst.RequestBytes, dst.RequestEncoding = src.RequestBytes, src.RequestEncoding
		dst.PromptCache = src.PromptCache
	}
}

func omitSelectionSubmittedRequest(attempt *diagnosticAttempt) {
	attempt.RequestBytes, attempt.RequestEncoding, attempt.RequestCapture = -1, "", ""
	attempt.Request, attempt.PromptCache = nil, nil
}

func (a *codexSelectionAttempt) matchesUsage(input *database.UsageLogInput) bool {
	return a != nil && input != nil && !input.HiddenContinuationRound && a.accountID == input.AccountID && a.index == input.AttemptIndex
}

func codexSelectionUsageFailed(input *database.UsageLogInput) bool {
	return input.StatusCode >= http.StatusBadRequest || input.ErrorMessage != "" || input.UpstreamErrorKind != ""
}

func (a *codexSelectionAttempt) applyFailureUsage(c *gin.Context, input *database.UsageLogInput) {
	var e diagnosticEvent
	if json.Unmarshal([]byte(input.DiagnosticContext), &e) != nil || e.Schema != 2 {
		e = diagnosticEvent{}
	}
	e.Event = "attempt_outcome"
	if e.Stage == "" {
		e.Stage = "upstream_response"
	}
	e.RequestID, e.AccountID, e.UsageAttempt = input.RequestID, input.AccountID, input.AttemptIndex
	e.Endpoint, e.Stream, e.Websocket = diagnosticEndpoint(input.Endpoint), input.Stream, input.ViaWebsocket
	e.Outcome, e.OutcomeStatus, e.RetryScheduled = "failure", input.StatusCode, input.IsRetryAttempt
	e.DurationMs, e.FirstTokenMs = int64(input.DurationMs), input.FirstTokenMs
	if input.ResponseTiming != nil {
		e.ResponseTiming = input.ResponseTiming
	}
	e.CaptureStatus, e.Summary = "", ""
	if a.failure.OutcomeStatus != 0 && a.failure.OutcomeStatus == input.StatusCode && a.failure.RequestID == input.RequestID {
		// Use the evidence taken when the handler observed the failure, not a
		// round that could have changed between observation and row emission.
		e.Request, e.Attempt, e.Error = a.failure.Request, a.failure.Attempt, a.failure.Error
		e.Stage, e.Summary, e.Websocket, e.UpstreamUAState = a.failure.Stage, a.failure.Summary, a.failure.Websocket, a.failure.UpstreamUAState
	} else {
		e.Request = summarizeDiagnosticRequest(diagnosticAdmittedBody(c))
		trace := snapshotUpstreamTraceForSelection(a.attemptContext, a)
		if trace.Diagnostic.Index != 0 && trace.Diagnostic.Index == input.TraceAttemptIndex && trace.RequestID == input.RequestID {
			e.Attempt.Index = trace.Diagnostic.Index
			omitSelectionSubmittedRequest(&e.Attempt)
			copySelectionSubmittedRequest(&e.Attempt, trace.Diagnostic)
		} else {
			e.Attempt = diagnosticAttempt{RequestBytes: -1}
			e.UpstreamRequestID, e.ProxyID, e.UpstreamUAState = "", 0, ""
			e.Error = summarizeDiagnosticError([]byte(input.ErrorMessage))
			e.Error.Source = "usage_fallback"
		}
	}
	if a.hiddenContinuation {
		// Folded rounds have their own snapshots and usage. The outer failure
		// cannot prove which round's request shape belongs to its outcome.
		omitSelectionSubmittedRequest(&e.Attempt)
	}
	input.DiagnosticContext = encodeDiagnosticEvent(e)
	// Do not leak a provider's raw message into the selected outcome row.
	input.ErrorMessage = gjson.Get(input.DiagnosticContext, "summary").String()
	if input.ErrorMessage == "" {
		input.ErrorMessage = diagnosticErrorSummary(input.StatusCode, e.Error)
	}
	// The request's terminal outcome is still known when populateUpstreamTrace
	// deliberately declined to associate a stale or folded round with this row.
	if trace := upstreamTraceFromContext(a.attemptContext); !input.IsRetryAttempt && trace != nil && trace.requestID == input.RequestID {
		trace.mu.Lock()
		trace.diagnosticFailed, trace.diagnosticOutcome, trace.diagnosticFinal = true, input.StatusCode, "failure"
		trace.mu.Unlock()
	}
}

func applyCodexSelectionUsage(c *gin.Context, input *database.UsageLogInput) {
	attempt := currentCodexSelectionAttempt(c)
	if attempt != nil && input != nil && input.HiddenContinuationRound && attempt.accountID == input.AccountID {
		if trace := upstreamTraceFromContext(attempt.attemptContext); trace != nil && trace.requestID == input.RequestID {
			attempt.hiddenContinuation = true
		}
	}
	if !attempt.matchesUsage(input) {
		return
	}
	if codexSelectionUsageFailed(input) {
		attempt.applyFailureUsage(c, input)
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
	if c.Request != nil && c.Request.Context() == attempt.attemptContext {
		c.Request = c.Request.WithContext(attempt.parentContext)
	}
	e := attempt.failure
	if attempt.logged || h.db == nil || h.db.GetUsageLogMode() == database.UsageLogModeOff || e.OutcomeStatus == 0 {
		return
	}
	e.RetryScheduled = retry
	if attempt.hiddenContinuation {
		omitSelectionSubmittedRequest(&e.Attempt)
	}
	input := &database.UsageLogInput{
		RequestID: e.RequestID, ParentRequestID: e.ParentRequestID,
		AccountID: attempt.accountID, Channel: database.UpstreamChannelCodex,
		Endpoint: attempt.endpoint, InboundEndpoint: attempt.endpoint, Model: attempt.model,
		AttemptIndex: attempt.index, IsRetryAttempt: retry, Stream: attempt.stream, ViaWebsocket: e.Websocket,
		StatusCode: e.OutcomeStatus, DurationMs: int(e.DurationMs),
		InternalReason: "dispatch_terminal_diagnostic", UpstreamErrorKind: attempt.failureKind,
		DiagnosticContext: addCodexSelectionReason(encodeDiagnosticEvent(e), attempt.reason), ErrorMessage: e.Summary,
	}
	attempt.failureUA.apply(input)
	populateAPIKeyMetaFromContext(c, input)
	populateClientIPFromRequest(c, input)
	attachPromptArchive(c, input)
	if err := h.db.InsertUsageLog(context.Background(), input); err != nil {
		log.Printf("failed to enqueue selection attempt diagnostic (request_id=%q attempt=%d)", diagnosticID(input.RequestID), input.AttemptIndex)
	} else if a := failureCapture(c); !retry && a != nil && a.captureID == e.RequestID {
		a.supplementalStatus.Store(int32(e.OutcomeStatus))
	}
}
