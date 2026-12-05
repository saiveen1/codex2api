package proxy

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"math"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const failureCaptureKey = "failure_diagnostic_capture"

type stagedPart struct {
	part, digest string
	offset       int64
	size         int
}

// One transient spool per admitted logical request. It never reaches the
// archive DB on success; large payloads spill instead of accumulating on heap.
type failureEvidence struct {
	captureID          string
	keyID              int64
	started            time.Time
	ingress            []byte
	spool              *continuousRetryReplay
	parts              map[string]stagedPart
	settled            bool
	terminal           string // terminal event actually delivered downstream
	terminalError      diagnosticError
	failureRow         atomic.Bool // A non-retry failure row already carries this capture's receipt.
	supplementalStatus atomic.Int32
}

func (h *Handler) errorDiagnosticsEnabled() bool {
	return h != nil && h.store != nil && h.db != nil && h.store.ErrorDiagnosticsEnabled()
}

func (h *Handler) startFailureCapture(c *gin.Context, body []byte, fullID int64) *promptBodyArchive {
	if !h.errorDiagnosticsEnabled() {
		c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: "diagnostics_off"})
		return nil
	}
	keyID := requestAPIKeyID(c)
	if fullID == 0 && keyID > 0 {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		excluded, err := h.db.PromptDiagnosticKeyExcluded(ctx, keyID)
		cancel()
		if err != nil || excluded {
			status := "unavailable"
			if excluded {
				status = "key_excluded"
			}
			c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: status})
			return nil
		}
	}
	var id string
	if trace := upstreamTraceFromContext(c.Request.Context()); trace != nil {
		id = trace.requestID
	}
	if id == "" {
		id = NewUpstreamSessionUUID()
	}
	a := &promptBodyArchive{handler: h, id: fullID, failureEvidence: failureEvidence{captureID: id, keyID: keyID, started: time.Now().UTC(), spool: newContinuousRetryReplayWithLimits(256<<10, math.MaxInt64), parts: make(map[string]stagedPart)}}
	if fullID == 0 {
		a.ingress = body
		if a.ingress == nil {
			a.ingress = []byte{}
		}
		c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: "failure_only", CaptureID: id})
	} else {
		c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: "recorded", RecordID: fullID})
	}
	c.Set(failureCaptureKey, a)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), promptArchiveKey{}, a))
	return a
}

func failureCapture(c *gin.Context) *promptBodyArchive {
	if c == nil {
		return nil
	}
	v, _ := c.Get(failureCaptureKey)
	a, _ := v.(*promptBodyArchive)
	return a
}

func (a *promptBodyArchive) stage(part string, body []byte) (string, string) {
	if !a.handler.errorDiagnosticsEnabled() {
		return "", "recording_stopped"
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	key := part + ":" + digest
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settled {
		return "", "recording_stopped"
	}
	if _, ok := a.parts[key]; !ok {
		offset := a.spool.size
		if _, err := a.spool.Write(body); err != nil {
			return "", "write_failed"
		}
		a.parts[key] = stagedPart{part, digest, offset, len(body)}
	}
	return digest, "recorded"
}

func (a *promptBodyArchive) delivered(state string, evidence diagnosticError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.settled {
		a.terminal = state
		a.terminalError = evidence
	}
}

func (a *promptBodyArchive) delivery() (string, diagnosticError) {
	if a == nil {
		return "", diagnosticError{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.terminal, a.terminalError
}

func (a *promptBodyArchive) observeDelivery(body []byte) {
	if a == nil {
		return
	}
	if string(body) == "[DONE]" { // A terminator alone must not erase an explicit error.
		a.mu.Lock()
		if !a.settled && a.terminal == "" {
			a.terminal = "done"
		}
		a.mu.Unlock()
		return
	}
	root := gjson.ParseBytes(body)
	kind := root.Get("type").Str
	status := root.Get("response.status").Str
	if status == "" {
		status = root.Get("status").Str
	}
	errValue := root.Get("error")
	switch {
	case kind == "response.failed" || kind == "error" || status == "failed" || status == "cancelled" || status == "canceled" || (errValue.Exists() && errValue.Type != gjson.Null):
		e := summarizeDiagnosticError(body)
		e.Source = "downstream_response"
		e.ArchiveDigest, e.ArchiveStatus = a.stage("error_raw", body)
		a.delivered("failure", e)
	case isResponsesSuccessTerminalEvent(kind) || kind == "response.done" || kind == "message_stop" || status == "completed":
		a.delivered("success", diagnosticError{})
	}
}

// HTTP acceptance is not the model outcome. Prefer an actual delivered
// terminal, then the final (not retry) usage outcome. Never retain solely
// because some earlier upstream attempt failed.
func requestArchiveFailed(c *gin.Context, status int) bool {
	if status >= 400 || c.GetInt(AccessLogStatusContextKey) >= 400 {
		return true
	}
	capture := failureCapture(c)
	state, _ := capture.delivery()
	if state == "failure" || state == "success" {
		return state == "failure"
	}
	if capture != nil && capture.supplementalStatus.Load() >= 400 {
		return true
	}
	if t := upstreamTraceFromContext(c.Request.Context()); t != nil {
		t.mu.Lock()
		final, decision := t.diagnosticFinal, t.dispatchDecision
		t.mu.Unlock()
		if decision != nil {
			return true
		}
		if final != "" {
			return final == "failure"
		}
	}
	if state == "done" {
		return false
	}
	return c.Request.Context().Err() != nil
}

func finishFailureArchive(c *gin.Context, failed bool) {
	a := failureCapture(c)
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.settled {
		a.mu.Unlock()
		return
	}
	a.settled = true
	spool, saved, ingress := a.spool, a.parts, a.ingress
	a.parts = nil
	a.spool = nil
	a.ingress = nil
	a.lastHTTP.first = nil
	a.mu.Unlock()
	defer spool.Close()
	if !failed {
		return
	}
	if !a.handler.errorDiagnosticsEnabled() {
		c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: "diagnostics_off"})
		return
	}
	parts := make([]database.FailureDiagnosticPart, 0, len(saved))
	for _, s := range saved {
		parts = append(parts, database.FailureDiagnosticPart{Part: s.part, Digest: s.digest, Load: func() ([]byte, error) {
			if spool.closed || s.offset < 0 || int64(s.size) > spool.size-s.offset {
				return nil, errContinuousRetryReplayStorage
			}
			if s.size == 0 {
				return []byte{}, nil
			}
			if spool.file == nil {
				if int64(spool.memory.Len())-s.offset < int64(s.size) {
					return nil, errContinuousRetryReplayStorage
				}
				return spool.memory.Bytes()[s.offset : s.offset+int64(s.size)], nil
			}
			buf := make([]byte, s.size)
			_, err := io.ReadFull(io.NewSectionReader(spool.file, s.offset, int64(s.size)), buf)
			return buf, err
		}})
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
	defer cancel()
	if err := a.handler.db.SaveFailureDiagnostic(ctx, a.captureID, a.id, a.keyID, a.started, ingress, parts); err != nil {
		status := "write_failed"
		if errors.Is(err, sql.ErrNoRows) {
			status = "no_longer_visible"
		}
		c.Set(promptArchiveReceiptKey, promptArchiveReceipt{Status: status})
		log.Printf("[error-diagnostics] could not publish request %s: %s (%T)", a.captureID, status, err)
	}
}
