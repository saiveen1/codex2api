package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

func compactDiagnosticRequest(s *diagnosticRequestShape) *diagnosticRequestShape {
	if s == nil {
		return nil
	}
	copy := *s
	copy.ItemSamples, copy.ToolSamples, copy.Parameters = nil, nil, nil
	copy.SamplesTruncated = true
	return &copy
}

func encodeUsageResponseTiming(timing *database.UsageResponseTiming, captureStatus string, promptCache *diagnosticPromptCache) string {
	data, _ := json.Marshal(struct {
		Schema        int                           `json:"schema"`
		CaptureStatus string                        `json:"capture_status,omitempty"`
		Timing        *database.UsageResponseTiming `json:"response_timing,omitempty"`
		PromptCache   *diagnosticPromptCache        `json:"prompt_cache,omitempty"`
	}{2, captureStatus, timing, promptCache})
	return string(data)
}

func diagnosticRouteSummary(e diagnosticEvent) string {
	if e.Method == "" || e.RouteShape == "" {
		return ""
	}
	switch {
	case e.Stage == "panic":
		return fmt.Sprintf("Gateway panic · %s %s (HTTP %d)", e.Method, e.RouteShape, e.OutcomeStatus)
	case e.Stage == "route_not_found":
		return fmt.Sprintf("HTTP 404 · No route matched %s %s", e.Method, e.RouteShape)
	case e.RouteMatch == diagnosticRouteUnmatched && e.OutcomeStatus >= 400:
		prefix := fmt.Sprintf("HTTP %d on unmatched route · %s %s", e.OutcomeStatus, e.Method, e.RouteShape)
		return diagnosticErrorSummaryWithPrefix(prefix, e.Error)
	case e.RouteMatch == diagnosticRouteMatched && e.OutcomeStatus == http.StatusNotFound:
		prefix := fmt.Sprintf("HTTP 404 on matched route · %s %s", e.Method, e.RouteShape)
		return diagnosticErrorSummaryWithPrefix(prefix, e.Error)
	default:
		return ""
	}
}

func encodeDiagnosticEvent(e diagnosticEvent) string {
	e.Schema = 2
	status := e.OutcomeStatus
	if status == 0 {
		status = e.Attempt.HTTPStatus
	}
	if e.Summary == "" {
		if e.Outcome == "success" {
			e.Summary = "Request recovered after an earlier failed attempt"
		} else if routeSummary := diagnosticRouteSummary(e); routeSummary != "" {
			e.Summary = routeSummary
		} else if e.Attempt.Transport != "" {
			e.Summary = e.Stage + " · " + e.Attempt.Transport + "; no provider explanation is inferred from a transport failure"
		} else {
			e.Summary = e.Stage + " · " + diagnosticErrorSummary(status, e.Error)
		}
	}
	if e.CaptureStatus == "" {
		e.CaptureStatus = "complete"
		if e.Error.Detail == "unavailable" && e.Attempt.Transport == "" {
			e.CaptureStatus = "unavailable"
		}
		if e.Error.Detail == "size_limit" || e.Error.ReadError != "" || e.Error.EvidenceTruncated {
			e.CaptureStatus = "partial"
		}
		for _, shape := range []*diagnosticRequestShape{e.Request, e.Attempt.Request} {
			if shape != nil && (shape.Inspection != "complete" || shape.SamplesTruncated) {
				e.CaptureStatus = "partial"
			}
		}
		if e.Attempt.Index > 0 && (e.Attempt.Request == nil || e.Attempt.RequestCapture == "adapter_input") {
			e.CaptureStatus = "partial"
		}
	}
	data, err := json.Marshal(e)
	if err != nil {
		return database.NormalizeUsageDiagnosticContext("invalid")
	}
	if len(data) > database.MaxUsageDiagnosticContextBytes {
		e.CaptureStatus = "size_limit"
		e.Request = compactDiagnosticRequest(e.Request)
		e.Attempt.Request = compactDiagnosticRequest(e.Attempt.Request)
		data, _ = json.Marshal(e)
	}
	if len(data) > database.MaxUsageDiagnosticContextBytes {
		e.Error.Evidence, e.Attempt.Error.Evidence = nil, nil
		e.Error.EvidenceTruncated, e.Attempt.Error.EvidenceTruncated = true, true
		data, _ = json.Marshal(e)
	}
	if len(data) > database.MaxUsageDiagnosticContextBytes && (e.ResponseTiming != nil || e.Attempt.PromptCache != nil) {
		return encodeUsageResponseTiming(e.ResponseTiming, "size_limit", e.Attempt.PromptCache)
	}
	return database.NormalizeUsageDiagnosticContext(string(data))
}

func writeDiagnosticEvent(e diagnosticEvent) {
	writeDiagnostic(json.RawMessage(encodeDiagnosticEvent(e)))
}

func applyDiagnosticTraceSnapshot(s upstreamTraceSnapshot, input *database.UsageLogInput) {
	if input.StatusCode < 400 && input.ErrorMessage == "" && input.UpstreamErrorKind == "" && s.Diagnostic.PromptCache == nil {
		return
	}
	input.DiagnosticContext = encodeDiagnosticEvent(diagnosticEvent{Schema: 2, RequestID: s.RequestID, ParentRequestID: diagnosticID(s.ParentRequestID), AccountID: s.accountID, UpstreamRequestID: diagnosticID(s.UpstreamRequestID), ProxyID: s.Proxy.ID, Attempt: s.Diagnostic, Error: s.Diagnostic.Error})
}

func saveDiagnosticUsageContext(input *database.UsageLogInput, e diagnosticEvent) {
	// Web executions carry a bounded, provider-specific ledger receipt. The
	// generic trace cannot reconstruct its execution ID or delivery evidence.
	if input.Channel == database.UpstreamChannelChatGPTWeb && input.DiagnosticContext != "" {
		writeDiagnostic(json.RawMessage(input.DiagnosticContext))
		return
	}
	input.DiagnosticContext = encodeDiagnosticEvent(e)
	message := strings.TrimSpace(input.ErrorMessage)
	if e.Outcome == "failure" && (message == "" || message == fmt.Sprintf("HTTP %d", input.StatusCode)) {
		input.ErrorMessage = diagnosticErrorSummary(input.StatusCode, e.Error)
		if e.Attempt.Transport != "" {
			input.ErrorMessage = e.Stage + " · " + e.Attempt.Transport
		}
	}
	writeDiagnostic(json.RawMessage(input.DiagnosticContext))
}

func requestDiagnosticUpstreamUA(c *gin.Context, e diagnosticEvent) (string, string) {
	ctx := c.Request.Context()
	a := upstreamTraceFromContext(ctx)
	// A nested turn with no attempt cannot use a parent request's UA. For
	// ordinary HTTP requests the per-request audit is authoritative.
	if a == nil || a.requestID != e.RequestID || (a.parentRequestID != "" && e.Attempt.Index == 0) {
		return "", "not_observed"
	}
	ua, observed := upstreamUserAgentAudit(ctx)
	if !observed {
		return "", "not_observed"
	}
	if ua == "" {
		return "", "explicit_empty"
	}
	return ua, "observed"
}

func recordTerminalDiagnostic(c *gin.Context, e diagnosticEvent) {
	ua, state := requestDiagnosticUpstreamUA(c, e)
	e.UpstreamUAState = state
	routeSummary := diagnosticRouteSummary(e)
	if routeSummary != "" {
		e.Summary = routeSummary
	}
	encoded := encodeDiagnosticEvent(e)
	writeDiagnostic(json.RawMessage(encoded))
	persistDiagnosticOnlyUsage(c, e, encoded, ua, routeSummary)
}

// Early rejects have no inference usage call. Store a zero-token, zero-billing row once,
// using the existing bounded usage buffer/retention rather than a second unbounded log store.
func persistDiagnosticOnlyUsage(c *gin.Context, e diagnosticEvent, encoded, ua, routeSummary string) {
	a := upstreamTraceFromContext(c.Request.Context())
	if a == nil || e.Outcome != "failure" || e.OutcomeStatus < 400 || (e.RouteMatch != diagnosticRouteUnmatched && isModelCatalogRequest(c)) {
		return
	}
	capture := failureCapture(c)
	terminal := e.Event == "request_end" && (e.Decision != nil || e.Stage == "panic" || (capture != nil && !capture.failureRow.Load()))
	a.mu.Lock()
	db, logged := a.diagnosticDB, a.diagnosticUsageLogged
	if db != nil && !logged {
		a.diagnosticUsageLogged = true
	}
	a.mu.Unlock()
	if db == nil || (logged && !terminal) {
		return
	}
	if routeSummary == "" {
		routeSummary = diagnosticErrorSummary(e.OutcomeStatus, e.Error)
	}
	clientUA := normalizeUsageLogUserAgent(c.Request.UserAgent())
	input := &database.UsageLogInput{RequestID: e.RequestID, ParentRequestID: e.ParentRequestID, Endpoint: e.Endpoint,
		StatusCode: e.OutcomeStatus, DurationMs: int(e.DurationMs), Stream: e.Stream, ViaWebsocket: e.Websocket,
		ClientUserAgent: clientUA, UpstreamUserAgent: ua, UserAgentOverridden: e.UpstreamUAState != "not_observed" && clientUA != ua,
		UpstreamErrorKind: e.Stage, ErrorMessage: routeSummary, DiagnosticContext: encoded}
	if d := e.Decision; d != nil {
		input.Model, input.EffectiveModel, input.Channel = d.RequestedModel, d.EffectiveModel, d.Channel
		input.InboundEndpoint = e.Endpoint
		input.ErrorMessage, input.UpstreamErrorKind = "Gateway dispatch: "+d.Reason, d.Reason
	}
	if logged {
		// This existing terminal marker excludes supplemental rows from request
		// accounting; the normal row retains any billable usage.
		input.InternalReason = "dispatch_terminal_diagnostic"
	}
	populateAPIKeyMetaFromContext(c, input)
	populateClientIPFromRequest(c, input)
	attachPromptArchive(c, input)
	if err := db.InsertUsageLog(context.Background(), input); err != nil {
		log.Print("failed to enqueue local request diagnostic")
	}
}
