package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestDiagnosticErrorMinimalReasoningWebSearchAllowlist(t *testing.T) {
	const quoted = "The following tools cannot be used with reasoning.effort 'minimal': web_search."
	const unquoted = "The following tools cannot be used with reasoning.effort minimal: web_search."
	const secret = "PRIVATE_ERROR_VALUE"
	const denied = "web_search_requires_higher_reasoning_effort"
	for _, tt := range []struct {
		name, message, class string
	}{
		{"historical_quoted", quoted, denied},
		{"unquoted", unquoted, denied},
		{"appended_private_text", quoted + " " + secret, "message_omitted"},
		{"unknown_tool", strings.Replace(quoted, "web_search", secret, 1), "message_omitted"},
		{"multiple_tools", strings.Replace(quoted, "web_search", "web_search, "+secret, 1), "message_omitted"},
		{"other_effort", strings.Replace(quoted, "minimal", "low", 1), "message_omitted"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, body := range []string{tt.message, fmt.Sprintf(`{"error":{"message":%q}}`, tt.message)} {
				detail := summarizeDiagnosticError([]byte(body))
				summary := diagnosticErrorSummary(http.StatusBadRequest, detail)
				encoded, err := json.Marshal(detail)
				if err != nil || detail.MessageClass != tt.class || !detail.MessagePresent || detail.Fingerprint == "" {
					t.Fatalf("class=%q, evidence=%s, err=%v; want class %q", detail.MessageClass, encoded, err, tt.class)
				}
				stored := string(encoded) + summary
				if strings.Contains(stored, secret) || strings.Contains(stored, "The following tools") || strings.Contains(stored, tt.message) {
					t.Fatalf("original text was stored: %s", stored)
				}
				if got := strings.Contains(summary, "web_search tool is unavailable with minimal reasoning effort"); got != (tt.class == denied) {
					t.Fatalf("unexpected allowlisted summary: %s", summary)
				}
			}
		})
	}
}
