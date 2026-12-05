package proxy

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/codex2api/database"
	"github.com/codex2api/security"
	"github.com/codex2api/security/promptfilter"
)

// Only gateway-confirmed facts, safe to expose to the calling Key. Do not send
// upstream conversation IDs, account IDs, prompts or raw worker errors here.
type webExecutionFailure struct {
	*chatGPTWebFailure
	stage          string
	assets         int
	recoveryIDs    bool
	imageValidated bool
	notSubmitted   bool
	accountID      int64
}

func (e *webExecutionFailure) Unwrap() error { return e.chatGPTWebFailure }

func chatGPTWebCanTryOtherAccount(code string) bool {
	switch code {
	case "auth_required", "identity_mismatch", "workspace_unavailable", "environment_challenge", "quota_exhausted":
		return true
	default:
		return false
	}
}

var webReplyURL = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|data:)[^\s<>"']+`)

// The excerpt is for administrator diagnostics only, never the public error body.
func chatGPTWebReplyEvidence(event chatGPTWebEvent, req chatGPTWebRequest, workerSecret string) map[string]any {
	if (event.Code != "upstream_text_reply" && event.Code != "image_output_moderated") || len(event.ReplyText) == 0 || len(event.ReplyText) > 16<<10 {
		return nil
	}
	body := event.ReplyText
	if event.ReplyTruncated {
		// Do not persist an opaque token cut at the worker's capture boundary.
		body = strings.TrimRightFunc(body, func(r rune) bool { return r <= unicode.MaxASCII && !unicode.IsSpace(r) })
	}
	normalize := func(s string) string {
		return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return -1
			}
			return r
		}, s)), " ")
	}
	body = normalize(body)
	for _, value := range []string{normalize(req.Prompt), req.AccessToken, req.ExpectedEmail, req.ProxyURL, workerSecret} {
		if value != "" {
			body = strings.ReplaceAll(body, value, "[redacted]")
		}
	}
	body = webReplyURL.ReplaceAllString(body, "[redacted URL]")
	body = security.MaskSensitiveData(promptfilter.RedactSensitive(body))
	if body == "" {
		return nil
	}
	preview := security.SafeTruncate(body, 512)
	return map[string]any{"text": preview, "truncated": event.ReplyTruncated || len(preview) < len(body)}
}

func describeWebFailure(f *chatGPTWebFailure, e *database.ChatGPTWebExecution, validated bool) *webExecutionFailure {
	detail := &webExecutionFailure{chatGPTWebFailure: &chatGPTWebFailure{f.code, f.status, f.unknown}, stage: e.Stage, assets: len(e.AssetIDs), recoveryIDs: e.TaskID != "" || e.ConversationID != "" || len(e.AssetIDs) > 0, imageValidated: validated}
	if f.unknown && (detail.assets > 0 || validated) {
		// The worker has already reported an asset. A failure to validate, drain or
		// deliver it is not evidence that submission itself was ambiguous.
		detail.unknown = false
		if f.code == "submission_unknown" || f.code == "upstream_error" {
			detail.code = "image_stream_interrupted"
		}
	} else if f.code == "submission_unknown" && detail.recoveryIDs {
		detail.code = "image_stream_interrupted"
	}
	return detail
}
