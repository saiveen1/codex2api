package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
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

func encodeDiagnosticEvent(e diagnosticEvent) string {
	e.Schema = 2
	status := e.OutcomeStatus
	if status == 0 {
		status = e.Attempt.HTTPStatus
	}
	if e.Summary == "" {
		if e.Outcome == "success" {
			e.Summary = "Request recovered after an earlier failed attempt"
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

// Early rejects have no inference usage call. Store a zero-token, zero-billing row once,
// using the existing bounded usage buffer/retention rather than a second unbounded log store.
func persistDiagnosticOnlyUsage(c *gin.Context, e diagnosticEvent) {
	a := upstreamTraceFromContext(c.Request.Context())
	if a == nil || isModelCatalogRequest(c) || e.Outcome != "failure" || e.OutcomeStatus < 400 {
		return
	}
	terminal := e.Decision != nil && e.Event == "request_end"
	a.mu.Lock()
	db, logged := a.diagnosticDB, a.diagnosticUsageLogged
	if db != nil && !logged {
		a.diagnosticUsageLogged = true
	}
	a.mu.Unlock()
	if db == nil || (logged && !terminal) {
		return
	}
	input := &database.UsageLogInput{RequestID: e.RequestID, ParentRequestID: e.ParentRequestID, Endpoint: e.Endpoint,
		StatusCode: e.OutcomeStatus, DurationMs: int(e.DurationMs), Stream: e.Stream, ViaWebsocket: e.Websocket,
		UpstreamErrorKind: e.Stage, ErrorMessage: diagnosticErrorSummary(e.OutcomeStatus, e.Error), DiagnosticContext: encodeDiagnosticEvent(e)}
	if d := e.Decision; d != nil {
		input.Model, input.EffectiveModel, input.Channel = d.RequestedModel, d.EffectiveModel, d.Channel
		input.InboundEndpoint = e.Endpoint
		input.ErrorMessage, input.UpstreamErrorKind = "Gateway dispatch: "+d.Reason, d.Reason
		if logged {
			input.InternalReason = "dispatch_terminal_diagnostic"
		}
	}
	populateAPIKeyMetaFromContext(c, input)
	populateClientIPFromRequest(c, input)
	if err := db.InsertUsageLog(context.Background(), input); err != nil {
		log.Print("failed to enqueue local request diagnostic")
	}
}
