package proxy

import (
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const promptArchiveReceiptKey = "prompt_archive_receipt"
const diagnosticAdmittedBodyKey = "diagnostic_admitted_body"

func diagnosticAdmittedBody(c *gin.Context) []byte {
	if c != nil {
		v, _ := c.Get(diagnosticAdmittedBodyKey)
		if body, ok := v.([]byte); ok {
			return body
		}
	}
	return ingressRequestBody(c, nil)
}

// The receipt outlives the response writer, so terminal errors can still refer
// to the admitted record. It never contains prompt text or caller-provided IDs.
type promptArchiveReceipt struct {
	Status          string `json:"status"`
	RecordID        int64  `json:"record_id,omitempty"`
	CaptureID       string `json:"capture_id,omitempty"`
	SubmittedDigest string `json:"submitted_digest,omitempty"`
	ErrorDigest     string `json:"error_digest,omitempty"`
	SubmittedStatus string `json:"submitted_status,omitempty"`
	ErrorStatus     string `json:"error_status,omitempty"`
}

func (h *Handler) preparePromptArchive(c *gin.Context, body []byte) bool {
	if body != nil {
		// Keep the immutable admitted buffer, not a later adapter rewrite. Only
		// the existing bounded shape is allowed in unprivileged diagnostics.
		c.Set(diagnosticAdmittedBodyKey, body)
	}
	status := "unavailable"
	if h != nil && h.store != nil {
		cfg := h.store.GetPromptFilterConfigSnapshot()
		switch {
		case !cfg.Enabled:
			status = "inspection_off"
		case !cfg.RecordsRequests():
			status = "scope_limited"
		case h.db == nil || h.cfg == nil:
			status = "unavailable"
		case len(body) == 0:
			status = "body_unavailable"
		default:
			return true
		}
	}
	c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: status})
	return false
}

func attachPromptArchive(c *gin.Context, input *database.UsageLogInput) {
	if c == nil || input == nil || (input.StatusCode < 400 && input.UpstreamErrorKind == "" && input.ErrorMessage == "") {
		return
	}
	if a := failureCapture(c); a != nil && !input.IsRetryAttempt && !input.HiddenContinuationRound && a.captureID == input.RequestID {
		a.failureRow.Store(true)
	}
	value, _ := c.Get(promptArchiveReceiptKey)
	r, ok := value.(promptArchiveReceipt)
	if !ok {
		r.Status = "not_reached"
	}
	raw := input.DiagnosticContext
	if raw == "" {
		raw = `{"schema":2}`
	}
	if r.RecordID > 0 || r.CaptureID != "" {
		e := gjson.Parse(raw)
		r.SubmittedDigest = e.Get("attempt.request.archive_digest").String()
		r.ErrorDigest = e.Get("error.archive_digest").String()
		r.SubmittedStatus = e.Get("attempt.request.archive_status").String()
		r.ErrorStatus = e.Get("error.archive_status").String()
	}
	merged, err := sjson.Set(raw, "prompt_archive", r)
	if err != nil || len(merged) > database.MaxUsageDiagnosticContextBytes {
		// Drop sample arrays first. Preserve the class, selector, and error
		// fingerprint used to look up the private upstream message.
		for _, path := range []string{"request.item_samples", "request.tool_samples", "attempt.request.item_samples", "attempt.request.tool_samples", "error.evidence", "attempt.error.evidence"} {
			raw, _ = sjson.Delete(raw, path)
		}
		raw, _ = sjson.Set(raw, "capture_status", "size_limit")
		merged, _ = sjson.Set(raw, "prompt_archive", r)
		if len(merged) > database.MaxUsageDiagnosticContextBytes || !gjson.Valid(merged) {
			merged, _ = sjson.Set(`{"schema":2,"capture_status":"size_limit"}`, "prompt_archive", r)
		}
	}
	input.DiagnosticContext = merged
}
