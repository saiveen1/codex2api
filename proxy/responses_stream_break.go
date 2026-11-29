package proxy

import (
	"fmt"
	"strings"
	"time"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/tidwall/gjson"
)

// responsesStreamBreakIdentity holds client-facing metadata from one Responses
// stream attempt, never a request model guess or an ID from a prior attempt.
type responsesStreamBreakIdentity struct {
	id    string
	model string
}

func (i *responsesStreamBreakIdentity) observe(event gjson.Result) {
	if i.id != "" && i.model != "" {
		return
	}
	response := event.Get("response")
	if id := response.Get("id"); id.Type == gjson.String && strings.TrimSpace(id.Str) != "" {
		if i.id != "" && i.id != id.Str {
			return
		}
		i.id = id.Str
	}
	if model := response.Get("model"); i.model == "" && model.Type == gjson.String && strings.TrimSpace(model.Str) != "" {
		i.model = model.Str
	}
}

func writeResponsesStreamBreakEventWithIdentity(w *streamFlushWriter, identity responsesStreamBreakIdentity) error {
	payload := []byte(fmt.Sprintf(
		`{"type":"response.failed","response":{"created_at":%d,"status":"failed","error":{"code":"%s","message":"%s"}}}`,
		time.Now().Unix(), ErrorCodeUpstreamStreamBreak, upstreamStreamBreakMessage,
	))
	if identity.id != "" {
		payload = jsonbody.SetString(payload, "response.id", identity.id)
	}
	if identity.model != "" {
		payload = jsonbody.SetString(payload, "response.model", identity.model)
	}
	if err := w.WriteSSEData(payload); err != nil {
		return err
	}
	return w.Flush()
}
