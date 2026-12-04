package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func TestDiagnosticPromptCacheSourceAndOutbound(t *testing.T) {
	const bodyKey = `{"prompt_cache_key":"PRIVATE_SENTINEL_BODY"}`
	const outbound = `{"prompt_cache_key":"PRIVATE_SENTINEL_OUTBOUND"}`
	for _, tc := range []struct {
		name, header, input, frame string
		translated                 bool
		want                       diagnosticPromptCache
	}{
		{"header takes precedence", "Session-Id", bodyKey, outbound, false, diagnosticPromptCache{"header", true, true, "key", "Session-Id"}},
		{"alternate session header", "X-Session-Id", `{}`, outbound, false, diagnosticPromptCache{"header", false, true, "key", "X-Session-Id"}},
		{"legacy session header", "Session_id", `{}`, outbound, false, diagnosticPromptCache{"header", false, true, "key", "Session_id"}},
		{"body key", "", bodyKey, outbound, false, diagnosticPromptCache{"body", true, true, "key", ""}},
		{"body key removed by translation", "", bodyKey, outbound, true, diagnosticPromptCache{"gateway", true, true, "key", ""}},
		{"local affinity is not upstream identity", downstreamAffinityHeader, `{}`, outbound, false, diagnosticPromptCache{"gateway", false, true, "key", ""}},
		{"observed missing key", "", `{}`, `{}`, false, diagnosticPromptCache{"gateway", false, true, "", ""}},
		{"unavailable frame", "", `{}`, `invalid`, false, diagnosticPromptCache{"gateway", false, false, "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := diagnosticTestContext()
			if tc.header != "" {
				c.Request.Header.Set(tc.header, "PRIVATE_SENTINEL_HEADER")
			}
			if tc.header == "Session-Id" {
				c.Request.Header.Set("X-Session-Id", "PRIVATE_SENTINEL_SECONDARY_HEADER")
			}
			identityBody := tc.input
			if tc.translated {
				identityBody = `{}`
			}
			resolveTracedCodexRequestSession(c, []byte(identityBody), []byte(tc.input))
			ctx := c.Request.Context()
			beginUpstreamTrace(ctx, &auth.Account{DBID: 1}, "", true)(&http.Response{StatusCode: 200})
			RecordDiagnosticWebsocketRequest(ctx, []byte(tc.frame))
			input := &database.UsageLogInput{AccountID: 1, StatusCode: 200}
			(&Handler{}).logUsageForRequest(c, input)
			want := tc.want
			if want.OutboundKeyFingerprint != "" {
				want.OutboundKeyFingerprint = diagnosticFingerprint("codex-prompt-cache:PRIVATE_SENTINEL_OUTBOUND")
			}
			if got := readPromptCacheDiagnostic(t, input); got != want {
				t.Fatalf("got %+v; want %+v", got, want)
			}
		})
	}
}

func TestDiagnosticPromptCacheUsesAttemptSnapshot(t *testing.T) {
	installDiagnosticTestSink(t)
	c := diagnosticTestContext()
	resolveTracedCodexRequestSession(c, []byte(`{}`), []byte(`{}`))
	ctx := c.Request.Context()
	account := &auth.Account{DBID: 1}
	beginUpstreamTrace(ctx, account, "", false)(&http.Response{StatusCode: 200})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream.invalid", strings.NewReader(`{"prompt_cache_key":"PRIVATE_SENTINEL_FIRST"}`))
	if err != nil {
		t.Fatal(err)
	}
	noteDiagnosticHTTPRequest(req)
	first := snapshotUpstreamTrace(ctx)
	beginUpstreamTrace(ctx, account, "", true)(&http.Response{StatusCode: 200})
	RecordDiagnosticWebsocketRequest(ctx, []byte(`{"prompt_cache_key":"PRIVATE_SENTINEL_SECOND"}`))

	old := &database.UsageLogInput{AccountID: 1, StatusCode: 200, HiddenContinuationRound: true}
	first.apply(old)
	(&Handler{}).logUsageForRequest(c, old)
	if got := readPromptCacheDiagnostic(t, old); got.OutboundKeyFingerprint != diagnosticFingerprint("codex-prompt-cache:PRIVATE_SENTINEL_FIRST") {
		t.Fatal("old round lost its own HTTP cache key fingerprint")
	}
	latest := &database.UsageLogInput{AccountID: 1, StatusCode: 400}
	(&Handler{}).logUsageForRequest(c, latest)
	if got := decodeUsageDiagnostic(t, latest).Attempt.PromptCache; got == nil || got.OutboundKeyFingerprint != diagnosticFingerprint("codex-prompt-cache:PRIVATE_SENTINEL_SECOND") {
		t.Fatal("failed attempt lost its own WebSocket cache key fingerprint")
	}
}

func readPromptCacheDiagnostic(t *testing.T, input *database.UsageLogInput) diagnosticPromptCache {
	t.Helper()
	var saved struct {
		PromptCache *diagnosticPromptCache `json:"prompt_cache"`
	}
	if strings.Contains(input.DiagnosticContext, "PRIVATE_SENTINEL") {
		t.Fatal("raw session value persisted")
	}
	if err := json.Unmarshal([]byte(input.DiagnosticContext), &saved); err != nil || saved.PromptCache == nil {
		t.Fatalf("missing prompt-cache diagnostic: %v", err)
	}
	return *saved.PromptCache
}
