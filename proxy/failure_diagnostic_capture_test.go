package proxy

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

// Two upstreams, one client request. The first fails before any downstream
// content; only the second turn determines the disposition of both attempts.
func TestFailureDiagnosticRetentionMatrix(t *testing.T) {
	for _, full := range []bool{false, true} {
		for _, diag := range []bool{false, true} {
			for _, fail := range []bool{false, true} {
				t.Run(fmt.Sprintf("prompt=%t/diagnostic=%t/finalFailure=%t", full, diag, fail), func(t *testing.T) {
					h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
					setPromptRequestScopeForTest(store, full, "full")
					store.SetErrorDiagnosticsEnabled(diag)
					ctx := t.Context()
					ingress := " {\"model\":\"gpt-5.5\",\"input\":\"synthetic complete context\"}\n"
					submitted := []string{`{"try":1}`, `{"try":2}`}
					faults := []string{`{"error":{"message":"first fixture failure"}}`, `{"error":{"message":"last fixture failure"}}`}
					r := gin.New()
					r.Use(RequestDiagnosticMiddleware(store, h.db), security.RequestSizeLimiter(1<<20))
					var receipt promptArchiveReceipt
					var spool *continuousRetryReplay
					r.POST("/responses", h.RecordModelRequest, func(c *gin.Context) {
						value, _ := c.Get(promptArchiveReceiptKey)
						receipt, _ = value.(promptArchiveReceipt)
						if a := failureCapture(c); a != nil {
							spool = a.spool
						}
						for i := range submitted {
							status := 400
							if i == 1 && !fail {
								status = 200
							}
							client := &http.Client{Transport: diagnosticRoundTripper(func(req *http.Request) (*http.Response, error) {
								return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(faults[i])), Request: req}, nil
							})}
							req, _ := http.NewRequestWithContext(c.Request.Context(), "POST", "https://fixture.invalid", strings.NewReader(submitted[i]))
							acc := &auth.Account{DBID: int64(i + 1)}
							resp, err := doTracedUpstreamRequest(client, req, acc, "")
							if err != nil {
								t.Fatal(err)
							}
							if status >= 400 {
								_, _ = readUpstreamErrorBody(c.Request.Context(), resp.Body)
							}
							_ = resp.Body.Close()
							h.logUsageForRequest(c, &database.UsageLogInput{AccountID: acc.DBID, Endpoint: "/responses", Model: "gpt-5.5", StatusCode: status, AttemptIndex: i + 1, IsRetryAttempt: i == 0})
						}
						if !full && diag {
							if _, err := h.db.FailureDiagnosticBody(ctx, receipt.CaptureID, "ingress", ""); !errors.Is(err, sql.ErrNoRows) {
								t.Fatal("premature publish", err)
							}
						}
						c.Header("Content-Type", "text/event-stream")
						if fail {
							_, _ = c.Writer.WriteString("data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"downstream fixture\"}}}\n\n")
						} else {
							_, _ = c.Writer.WriteString("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
						}
					})
					w := httptest.NewRecorder()
					r.ServeHTTP(w, httptest.NewRequest("POST", "/responses", strings.NewReader(ingress)))
					if w.Code != 200 {
						t.Fatal(w.Code)
					}
					if diag && (spool == nil || !spool.closed) {
						t.Fatal("transient request not released")
					}
					h.db.FlushUsageLogs()
					logs, err := h.db.ListRecentUsageLogs(ctx, 8)
					if err != nil || len(logs) != 2 {
						t.Fatalf("changed usage counts: %d %v", len(logs), err)
					}
					records, err := h.db.ListPromptRequests(ctx, 0, 8)
					if err != nil || (full && len(records) != 1) || (!full && len(records) != 0) {
						t.Fatalf("Prompt history affected: %d %v", len(records), err)
					}
					if full {
						p, err := h.db.GetPromptRequest(ctx, records[0].ID)
						if err != nil || string(p.Body) != ingress {
							t.Fatal("independent full archive lost ingress", err)
						}
						reply, err := h.db.GetPromptRequestResponse(ctx, records[0].ID)
						if err != nil || reply == nil {
							t.Fatal("full archive lost reply", err)
						}
					}
					if !diag && receipt.Status != "diagnostics_off" {
						t.Fatal("switch ignored", receipt.Status)
					}
					if diag && !full {
						body, err := h.db.FailureDiagnosticBody(ctx, receipt.CaptureID, "ingress", "")
						if fail {
							if err != nil || string(body) != ingress {
								t.Fatal("no standalone ingress", err)
							}
						} else if !errors.Is(err, sql.ErrNoRows) {
							t.Fatal("recovery retained request", err)
						}
					}
					for _, l := range logs {
						if l.StatusCode < 400 {
							continue
						}
						p := gjson.Get(l.DiagnosticContext, "prompt_archive")
						i := l.AttemptIndex - 1
						if i < 0 || i > 1 {
							t.Fatal(l.AttemptIndex)
						}
						if !diag {
							if p.Get("status").Str != "diagnostics_off" || p.Get("submitted_digest").Exists() {
								t.Fatal(p.Raw)
							}
							continue
						}
						if full && p.Get("record_id").Int() != records[0].ID {
							t.Fatal("not the shared archive")
						}
						if !full && p.Get("capture_id").Str != receipt.CaptureID {
							t.Fatal("retry not linked")
						}
						for _, part := range []struct{ name, ref, want string }{{"submitted", "submitted_digest", submitted[i]}, {"error_raw", "error_digest", faults[i]}} {
							digest := p.Get(part.ref).Str
							if len(digest) != 64 {
								t.Fatalf("missing %s for %d: %s", part.ref, i, p.Raw)
							}
							var out []byte
							var err error
							if full {
								out, err = h.db.PromptDiagnosticBody(ctx, records[0].ID, part.name, digest)
							} else {
								out, err = h.db.FailureDiagnosticBody(ctx, receipt.CaptureID, part.name, digest)
							}
							if fail {
								if err != nil || string(out) != part.want {
									t.Fatalf("wrong %s attempt %d: %v", part.name, i, err)
								}
							} else if !errors.Is(err, sql.ErrNoRows) {
								t.Fatalf("discard failed: %s", part.name)
							}
						}
					}
				})
			}
		}
	}
}

func TestFailureDiagnosticWebSocketTurnIsolation(t *testing.T) {
	h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
	setPromptRequestScopeForTest(store, false, "events")
	old := WebsocketExecuteFunc
	defer func() { WebsocketExecuteFunc = old }()
	WebsocketExecuteFunc = func(context.Context, *auth.Account, []byte, string, string, string, *DeviceProfileConfig, http.Header, string) (*http.Response, error) {
		return responsesWSMultiplexResponse("resp_standalone_success"), nil
	}
	done := make(chan struct{})
	r := gin.New()
	r.Use(func(c *gin.Context) { defer close(done); c.Next() }, RequestDiagnosticMiddleware(store, h.db), security.RequestSizeLimiter(1<<20))
	h.RegisterRoutes(r)
	server := httptest.NewServer(r)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	responsesWSMultiplexSend(t, conn, "test", "good turn")
	responsesWSMultiplexReadTerminal(t, conn, "test", "resp_standalone_success")
	bad := []byte(`{"type":"response.create","stream_id":"test","input":"bad turn without model"}`)
	if err := conn.WriteMessage(websocket.TextMessage, bad); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var frame []byte
	for {
		_, frame, err = conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(frame, "type").Str == "error" {
			break
		}
	}
	_ = conn.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not finish")
	}
	h.db.FlushUsageLogs()
	rows, err := h.db.ListRecentUsageLogs(t.Context(), 8)
	if err != nil {
		t.Fatal(err)
	}
	var success, failed bool
	for _, row := range rows {
		if row.StatusCode < 400 {
			success = true
			if _, err := h.db.FailureDiagnosticBody(t.Context(), row.RequestID, "ingress", ""); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("successful turn archived", err)
			}
			continue
		}
		p := gjson.Get(row.DiagnosticContext, "prompt_archive")
		id := p.Get("capture_id").Str
		in, err := h.db.FailureDiagnosticBody(t.Context(), id, "ingress", "")
		if err != nil || !bytes.Equal(in, bad) {
			t.Fatal("wrong failed turn", err)
		}
		out, err := h.db.FailureDiagnosticBody(t.Context(), id, "error_raw", p.Get("error_digest").Str)
		if err != nil || !bytes.Equal(out, frame) {
			t.Fatal("wrong websocket error bytes", err)
		}
		failed = true
	}
	if !success || !failed {
		t.Fatalf("missing turn rows: success=%v failed=%v", success, failed)
	}
}

func TestFailureDiagnosticLateFailureAfterBilledSuccess(t *testing.T) {
	h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
	setPromptRequestScopeForTest(store, false, "events")
	r := gin.New()
	r.Use(RequestDiagnosticMiddleware(store, h.db), security.RequestSizeLimiter(1<<20))
	const fault = `{"error":{"message":"late delivery failure"}}`
	r.POST("/responses/compact", h.RecordModelRequest, func(c *gin.Context) {
		h.logUsageForRequest(c, &database.UsageLogInput{StatusCode: 200, Endpoint: "/v1/responses/compact", Model: "gpt-5.5", AttemptIndex: 1, InputTokens: 7, TotalTokens: 7})
		c.Data(200, "application/json", []byte(fault))
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/responses/compact", strings.NewReader(`{"input":"fixture"}`)))
	h.db.FlushUsageLogs()
	rows, err := h.db.ListRecentUsageLogs(t.Context(), 5)
	if err != nil || len(rows) != 2 {
		t.Fatalf("missing usage or terminal receipt: %d, %v", len(rows), err)
	}
	var normal, terminal int
	for _, row := range rows {
		if row.StatusCode == 200 {
			normal++
			if row.TotalTokens != 7 {
				t.Fatal("changed billed row")
			}
			continue
		}
		terminal++
		if row.InternalReason != "dispatch_terminal_diagnostic" || row.TotalTokens != 0 || row.AccountBilled != 0 || row.UserBilled != 0 {
			t.Fatal("extra billed row")
		}
		p := gjson.Get(row.DiagnosticContext, "prompt_archive")
		b, err := h.db.FailureDiagnosticBody(t.Context(), p.Get("capture_id").Str, "error_raw", p.Get("error_digest").Str)
		if err != nil || string(b) != fault {
			t.Fatal("terminal row lost raw evidence", err)
		}
	}
	if normal != 1 || terminal != 1 {
		t.Fatal(normal, terminal)
	}
}

func TestFailureDiagnosticSpoolFailureDoesNotPublishPartialOrPanic(t *testing.T) {
	h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
	setPromptRequestScopeForTest(store, false, "events")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/responses", nil)
	a := h.startFailureCapture(c, []byte("input"), 0)
	a.stage("error_raw", []byte("copy before spill"))
	_ = a.spool.Close() // backing storage lost before the transaction runs
	finishFailureArchive(c, true)
	receipt, _ := c.Get(promptArchiveReceiptKey)
	if receipt.(promptArchiveReceipt).Status != "write_failed" {
		t.Fatal("storage failure not surfaced")
	}
	if _, err := h.db.FailureDiagnosticBody(t.Context(), a.captureID, "ingress", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("partial receipt committed", err)
	}
}

func TestFailureDiagnosticStreamTerminalAndDiskCleanup(t *testing.T) {
	h, store, _ := setupLifecycleTestHandler(t, "", "", "gpt-5.5")
	setPromptRequestScopeForTest(store, false, "events")
	for _, terminal := range []string{"response.failed", "response.completed"} {
		r := gin.New()
		r.Use(RequestDiagnosticMiddleware(store, h.db), security.RequestSizeLimiter(1<<20))
		var id, digest string
		var spool *continuousRetryReplay
		data := bytes.Repeat([]byte{0x41, 0, 0xfe}, 120000)
		frame := `{"type":"` + terminal + `"}`
		r.POST("/responses", h.RecordModelRequest, func(c *gin.Context) {
			a := failureCapture(c)
			if a == nil {
				t.Fatal("default off")
			}
			id = a.captureID
			spool = a.spool
			digest, _ = a.stage("submitted", data)
			if spool.file == nil {
				t.Fatal("expected disk staging")
			}
			c.Header("Content-Type", "text/event-stream")
			_, _ = c.Writer.WriteString("data: " + frame + "\n\ndata: [DONE]\n\n")
		})
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/responses", strings.NewReader(`{"input":"fixture"}`)))
		got, err := h.db.FailureDiagnosticBody(t.Context(), id, "submitted", digest)
		if terminal == "response.failed" {
			if err != nil || !bytes.Equal(got, data) {
				t.Fatal("business failure was discarded", err)
			}
			h.db.FlushUsageLogs()
			rows, err := h.db.ListRecentUsageLogs(t.Context(), 5)
			if err != nil || len(rows) != 1 {
				t.Fatal("missing SSE error row", err)
			}
			e := gjson.Get(rows[0].DiagnosticContext, "prompt_archive.error_digest").Str
			raw, err := h.db.FailureDiagnosticBody(t.Context(), id, "error_raw", e)
			if err != nil || string(raw) != frame {
				t.Fatal("incorrect SSE error", err)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("successful stream retained", err)
		}
		if !spool.closed || spool.file != nil {
			t.Fatal("spool not released")
		}
	}
}
