package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestNativeCodexSelectionReasonsPersistPerAttempt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("LOG_DISABLED", "true")
	previousExec, previousSettings := WebsocketExecuteFunc, CurrentRuntimeSettings()
	t.Cleanup(func() {
		WebsocketExecuteFunc = previousExec
		ApplyRuntimeSettings(previousSettings)
	})
	settings := previousSettings
	settings.CodexForceWebsocket = true
	settings.ContinuousRetryPolicy = database.ContinuousRetryPolicy{}
	ApplyRuntimeSettings(settings)

	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "selection.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2, MaxRetries: 1})
	t.Cleanup(store.Stop)
	store.SetAffinityMode(auth.AffinityModeStrict)
	store.SetRetryIntervalMS(0)
	store.SetTransportRetryPolicy("sticky")
	account := &auth.Account{DBID: 11, AccessToken: "synthetic-token", PlanType: "pro", AccountID: "synthetic-account"}
	store.AddAccount(account)
	h := NewHandler(store, db, &config.Config{}, nil)
	var calls atomic.Int64
	WebsocketExecuteFunc = func(ctx context.Context, selected *auth.Account, _ []byte, _, _, _ string, _ *DeviceProfileConfig, _ http.Header, _ string) (*http.Response, error) {
		if selected != account {
			t.Errorf("unexpected upstream account %d", selected.ID())
		}
		if calls.Add(1) == 2 {
			RecordUpstreamUserAgent(ctx, "failed-handshake/1.0")
			return nil, fmt.Errorf("websocket handshake failed: dial PRIVATE_SELECTION_ADDRESS: %w", io.EOF)
		}
		RecordUpstreamUserAgent(ctx, "successful-handshake/1.0")
		body := sseBody(`{"type":"response.created"}`, `{"type":"response.output_text.delta","delta":"hi"}`,
			`{"type":"response.completed","response":{"id":"resp_selection","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
	}

	const session = "PRIVATE_SELECTION_SESSION"
	const payload = "PRIVATE_SELECTION_INPUT"
	call := func(continuation bool) string {
		t.Helper()
		recorder := invokeResponsesHandlerWithContext(t, func(c *gin.Context) {
			attachUpstreamTrace(c, store)
			c.Request.Header.Set("Session-Id", session)
			c.Request.Header.Set("User-Agent", "selection-client/1.0")
			if continuation {
				c.Request.Header.Set(codexTurnStateHeader, "PRIVATE_SELECTION_TURN")
			}
		}, h.Responses, []byte(`{"model":"gpt-5.5","input":"`+payload+`","stream":true}`))
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "response.completed") {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		return recorder.Header().Get("X-Codex2API-Request-ID")
	}
	freshID, affinityID, continuationID := call(false), call(false), call(true)
	if calls.Load() != 4 {
		t.Fatalf("upstream calls = %d, want 4", calls.Load())
	}

	db.FlushUsageLogs()
	rows, err := db.ListRecentUsageLogs(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	type position struct {
		requestID string
		index     int
	}
	type expected struct {
		reason string
		status int
	}
	want := map[position]expected{
		{freshID, 1}:        {"fresh", http.StatusOK},
		{affinityID, 1}:     {"affinity", logStatusUpstreamStreamBreak},
		{affinityID, 2}:     {"affinity", http.StatusOK},
		{continuationID, 1}: {"continuation", http.StatusOK},
	}
	for _, row := range rows {
		key := position{row.RequestID, row.AttemptIndex}
		w, ok := want[key]
		if !ok {
			t.Fatalf("unexpected or duplicate attempt: %+v", key)
		}
		delete(want, key)
		if row.AccountID != account.ID() || row.StatusCode != w.status || gjson.Get(row.DiagnosticContext, "selection_reason").String() != w.reason {
			t.Fatalf("%+v: account=%d status=%d diagnostics=%s", key, row.AccountID, row.StatusCode, row.DiagnosticContext)
		}
		if strings.Contains(row.DiagnosticContext, "PRIVATE_SELECTION_") || gjson.Get(row.DiagnosticContext, "account_changed").Exists() {
			t.Fatalf("private or inferred metadata in diagnostic_context: %s", row.DiagnosticContext)
		}
		if w.status == http.StatusOK {
			if gjson.Get(row.DiagnosticContext, "response_timing.first_effective_ms").Int() < 1 || row.UpstreamErrorKind != "" {
				t.Fatalf("success lost timings or gained an error: %s", row.DiagnosticContext)
			}
		} else {
			if !row.IsRetryAttempt || row.TotalTokens != 0 || row.AccountBilled != 0 || row.UserBilled != 0 || row.InternalReason != "dispatch_terminal_diagnostic" {
				t.Fatalf("supplemental failure was not diagnostic-only: %+v", row)
			}
			diagnostic := gjson.Parse(row.DiagnosticContext)
			if diagnostic.Get("stage").String() != "upstream_handshake" || diagnostic.Get("attempt.transport").String() != "eof" ||
				diagnostic.Get("attempt.http_status").Exists() || diagnostic.Get("upstream_ua_state").String() != "observed" ||
				row.ErrorMessage != "upstream_handshake · eof" || !row.ViaWebsocket || row.UpstreamErrorKind != "transport" ||
				row.ClientUserAgent != "selection-client/1.0" || row.UpstreamUserAgent != "failed-handshake/1.0" || !row.UserAgentOverridden {
				t.Fatalf("incorrect handshake evidence: %+v", row)
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing rows: %+v", want)
	}
}

func TestCodexSelectionDiagnosticPreservesExistingContext(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	account := &auth.Account{DBID: 12}
	const existing = `{"schema":2,"error":{"code":"overloaded"},"response_timing":{"first_frame_ms":5}}`
	setCodexSelectionAttempt(c, account, 2, auth.AccountSelectionOverflow, "/v1/responses", "gpt-5.5", true)
	for _, row := range []database.UsageLogInput{
		{AccountID: 12, AttemptIndex: 1},
		{AccountID: 13, AttemptIndex: 2},
		{AccountID: 12, AttemptIndex: 2, HiddenContinuationRound: true},
		{AccountID: 12},
	} {
		row.DiagnosticContext = existing
		applyCodexSelectionUsage(c, &row)
		if row.DiagnosticContext != existing {
			t.Fatal("selection carried over to a different attempt")
		}
	}
	row := &database.UsageLogInput{AccountID: 12, AttemptIndex: 2, DiagnosticContext: existing}
	applyCodexSelectionUsage(c, row)
	if gjson.Get(row.DiagnosticContext, "selection_reason").String() != "overflow" ||
		gjson.Get(row.DiagnosticContext, "error.code").String() != "overloaded" ||
		gjson.Get(row.DiagnosticContext, "response_timing.first_frame_ms").Int() != 5 {
		t.Fatalf("existing diagnostics were not preserved: %s", row.DiagnosticContext)
	}
}

func TestCodexSelectionDiagnosticRespectsUsageLogModes(t *testing.T) {
	for _, mode := range []string{database.UsageLogModeFull, database.UsageLogModeErrors, database.UsageLogModeOff} {
		t.Run(mode, func(t *testing.T) {
			db, err := database.New("sqlite", filepath.Join(t.TempDir(), "selection-mode.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			db.SetUsageLogConfig(mode, 200, 5)
			h := &Handler{db: db}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			account := &auth.Account{DBID: 12}
			setCodexSelectionAttempt(c, account, 1, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", false)
			noteCodexSelectionFailure(c, http.StatusOK, "", false)
			h.finishCodexSelectionAttempt(c, true)
			setCodexSelectionAttempt(c, account, 2, selectionRetainedHTTPFallback, "/v1/responses", "gpt-5.5", false)
			noteCodexSelectionRequestError(c, io.EOF, "", false)
			h.finishCodexSelectionAttempt(c, false)
			db.FlushUsageLogs()
			rows, err := db.ListRecentUsageLogs(t.Context(), 20)
			if err != nil {
				t.Fatal(err)
			}
			if mode == database.UsageLogModeOff {
				if len(rows) != 0 {
					t.Fatalf("logging disabled, got %d rows", len(rows))
				}
				return
			}
			if len(rows) != 1 || rows[0].AttemptIndex != 2 || rows[0].StatusCode != logStatusUpstreamStreamBreak ||
				gjson.Get(rows[0].DiagnosticContext, "selection_reason").String() != "retained_http_fallback" {
				t.Fatalf("mode %q: expected only the fallback failure; got %+v", mode, rows)
			}
		})
	}
}

func TestCodexSelectionFailureSnapshotsUAAndSafeEvidence(t *testing.T) {
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "selection-evidence.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &Handler{db: db}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	attachUserAgentAudit(c)
	baseCtx := c.Request.Context()
	RecordUpstreamUserAgent(baseCtx, "prior-request-audit/1.0")
	account := &auth.Account{DBID: 12}
	const private = "PRIVATE_SELECTION_EVIDENCE"

	start := func(index int, reason auth.AccountSelectionReason) {
		t.Helper()
		c.Request.Header.Set("User-Agent", fmt.Sprintf("client/%d", index))
		setCodexSelectionAttempt(c, account, index, reason, "/v1/responses", "gpt-5.5", true)
	}
	start(1, auth.AccountSelectionFresh)
	setIngressRequestBodyIfAbsent(c, []byte(`{"reasoning":{"effort":"low"},"tools":[{"type":"web_search"}],"input":"`+private+`"}`))
	setRawRequestBody(c, []byte(`{"reasoning":{"effort":"minimal"}}`))
	firstAttemptCtx := c.Request.Context()
	RecordUpstreamUserAgent(firstAttemptCtx, "handshake/1.0")
	noteCodexSelectionRequestError(c, continuousRetryTestHTTPError{
		status: http.StatusBadRequest,
		body:   []byte(`{"error":{"code":"invalid_request_error","message":"The following tools cannot be used with reasoning.effort 'minimal': web_search.","` + private + `":"` + private + `"}}`),
	}, "transport", true)
	// The row should reflect the failure, not modifications between it and finish.
	RecordUpstreamUserAgent(firstAttemptCtx, "changed-after-failure/1.0")
	c.Request.Header.Set("User-Agent", "changed-after-failure/1.0")
	h.finishCodexSelectionAttempt(c, true)
	if c.Request.Context() != baseCtx {
		t.Fatal("attempt context was not detached after finishing")
	}

	start(2, selectionRetainedHTTPFallback)
	// Simulate an abandoned WS worker reporting into its former context after retry.
	RecordUpstreamUserAgent(firstAttemptCtx, "late-prior-attempt/1.0")
	noteCodexSelectionHTTPFailure(c, http.StatusServiceUnavailable,
		[]byte(`{"error":{"code":"`+private+`","type":"`+private+`","message":"`+private+`"}}`), io.ErrUnexpectedEOF, false)
	h.finishCodexSelectionAttempt(c, true)

	start(3, auth.AccountSelectionOverflow)
	RecordUpstreamUserAgent(c.Request.Context(), "")
	outcome := classifyResponseFailedOutcome([]byte(`{"type":"response.failed","response":{"error":{"type":"usage_limit_reached","message":"` + private + `"}}}`))
	noteCodexSelectionStreamFailure(c, outcome, http.StatusOK, nil, true)
	h.finishCodexSelectionAttempt(c, false)

	db.FlushUsageLogs()
	rows, err := db.ListRecentUsageLogs(t.Context(), 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	type expectation struct {
		stage, uaState, ua, protocol string
		status, upstreamStatus       int
		overridden                   bool
	}
	want := map[int]expectation{
		1: {"upstream_handshake", "observed", "handshake/1.0", "websocket", http.StatusBadRequest, http.StatusBadRequest, true},
		2: {"upstream_http", "not_observed", "", "http", http.StatusServiceUnavailable, http.StatusServiceUnavailable, false},
		3: {"upstream_stream", "explicit_empty", "", "websocket", http.StatusTooManyRequests, 0, true},
	}
	for _, row := range rows {
		w, ok := want[row.AttemptIndex]
		delete(want, row.AttemptIndex)
		d := gjson.Parse(row.DiagnosticContext)
		if !ok || row.StatusCode != w.status || d.Get("attempt.http_status").Int() != int64(w.upstreamStatus) ||
			d.Get("stage").String() != w.stage || d.Get("upstream_ua_state").String() != w.uaState ||
			d.Get("attempt.protocol").String() != w.protocol || row.ClientUserAgent != fmt.Sprintf("client/%d", row.AttemptIndex) ||
			row.UpstreamUserAgent != w.ua || row.UserAgentOverridden != w.overridden {
			t.Fatalf("wrong attempt snapshot: %+v, want %+v", row, w)
		}
		if row.ErrorMessage == "" || row.ErrorMessage != d.Get("summary").String() || d.Get("attempt.transport").Exists() ||
			strings.Contains(row.ErrorMessage+row.DiagnosticContext, private) || row.InternalReason != "dispatch_terminal_diagnostic" ||
			row.AccountBilled != 0 || row.UserBilled != 0 || row.TotalTokens != 0 || row.IsRetryAttempt != (row.AttemptIndex < 3) {
			t.Fatalf("invalid or unsafe supplemental row: %+v", row)
		}
		if d.Get("request.reasoning_effort").String() != "low" || d.Get("request.tool_types.web_search").Int() != 1 || d.Get("attempt.request").Exists() {
			t.Fatalf("failure did not use the original safe ingress or inferred a nonexistent send: %s", row.DiagnosticContext)
		}
		switch row.AttemptIndex {
		case 1:
			if d.Get("error.code").String() != "invalid_request_error" || d.Get("error.message_class").String() != "web_search_requires_higher_reasoning_effort" ||
				!strings.Contains(row.ErrorMessage, "web_search tool is unavailable with minimal reasoning effort") {
				t.Fatalf("known upstream rejection lost: %+v", row)
			}
		case 2:
			if !d.Get("error.code_redacted").Bool() || !d.Get("error.type_redacted").Bool() ||
				d.Get("error.message_class").String() != "message_omitted" || d.Get("error.read_error").String() != "eof" {
				t.Fatalf("unsafe or missing error-body evidence: %+v", row)
			}
		case 3:
			if d.Get("error.type").String() != "usage_limit_reached" || !strings.Contains(row.ErrorMessage, "Upstream error event") {
				t.Fatalf("stream error evidence lost: %+v", row)
			}
		}
	}
}

func TestCodexSelectionRequestFailureSeparatesHTTPAndTransport(t *testing.T) {
	for _, tt := range []struct {
		name, stage, transport string
		err                    error
		status, upstreamStatus int
	}{
		{"gateway_timeout", "upstream_transport", "timeout", firstTokenTimeoutError(time.Second), http.StatusGatewayTimeout, 0},
		{"bad_upgrade_with_http_200", "upstream_handshake", "", continuousRetryTestHTTPError{status: http.StatusOK}, logStatusUpstreamStreamBreak, http.StatusOK},
		{"ws_pool_busy", "upstream_transport", upstreamErrorKindWsBusyAcquire, NewWSBusyAcquireError(time.Second, "7", "business", "slots_busy"), logStatusUpstreamStreamBreak, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			setCodexSelectionAttempt(c, &auth.Account{DBID: 12}, 1, auth.AccountSelectionFresh, "/v1/responses", "gpt-5.5", true)
			noteCodexSelectionRequestError(c, tt.err, classifyTransportFailure(tt.err), true)
			e := currentCodexSelectionAttempt(c).failure
			if e.Stage != tt.stage || e.Attempt.Transport != tt.transport || e.Attempt.HTTPStatus != tt.upstreamStatus || e.OutcomeStatus != tt.status {
				t.Fatalf("unexpected %s evidence: %+v", tt.name, e)
			}
			if tt.name == "ws_pool_busy" {
				busy := e.Attempt.WSBusy
				if busy == nil || busy.ConnectionID != "7" || busy.Holder != "business" || busy.Overflow != "slots_busy" {
					t.Fatalf("missing busy evidence: %+v", busy)
				}
			}
		})
	}
}
