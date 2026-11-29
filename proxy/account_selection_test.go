package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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
	WebsocketExecuteFunc = func(_ context.Context, selected *auth.Account, _ []byte, _, _, _ string, _ *DeviceProfileConfig, _ http.Header, _ string) (*http.Response, error) {
		if selected != account {
			t.Errorf("unexpected upstream account %d", selected.ID())
		}
		if calls.Add(1) == 2 {
			return nil, errors.New("read tcp 127.0.0.1:443: connection reset by peer")
		}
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
		} else if !row.IsRetryAttempt || row.TotalTokens != 0 || row.AccountBilled != 0 || row.UserBilled != 0 || row.InternalReason != "dispatch_terminal_diagnostic" {
			t.Fatalf("supplemental failure was not diagnostic-only: %+v", row)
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
