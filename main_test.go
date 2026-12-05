package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codex2api/api"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

func TestConfigureTrustedProxiesRejectsForwardedForSpoofing(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	if err := configureTrustedProxies(r, nil); err != nil {
		t.Fatalf("configureTrustedProxies() error = %v", err)
	}
	r.GET("/client-ip", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/client-ip", nil)
	req.RemoteAddr = "203.0.113.10:12345"
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("X-Real-IP", "127.0.0.1")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if got := strings.TrimSpace(w.Body.String()); got != "203.0.113.10" {
		t.Fatalf("ClientIP() = %q, want remote addr and not spoofed loopback", got)
	}
}

func TestConfigureTrustedProxiesHonorsTrustedProxyList(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	if err := configureTrustedProxies(r, []string{"10.0.0.0/8", "192.168.1.1"}); err != nil {
		t.Fatalf("configureTrustedProxies() error = %v", err)
	}
	r.GET("/client-ip", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/client-ip", nil)
	req.RemoteAddr = "10.1.2.3:12345"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	r.ServeHTTP(w, req)
	if got := strings.TrimSpace(w.Body.String()); got != "198.51.100.7" {
		t.Fatalf("trusted proxy ClientIP() = %q, want forwarded client 198.51.100.7", got)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/client-ip", nil)
	req.RemoteAddr = "203.0.113.10:12345"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	r.ServeHTTP(w, req)
	if got := strings.TrimSpace(w.Body.String()); got != "203.0.113.10" {
		t.Fatalf("untrusted source ClientIP() = %q, want remote addr 203.0.113.10", got)
	}
}

func TestConfigureTrustedProxiesRejectsInvalidEntry(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	if err := configureTrustedProxies(r, []string{"not-an-ip"}); err == nil {
		t.Fatal("configureTrustedProxies() error = nil, want error for invalid proxy entry")
	}
}

func TestConfigureTrustedProxiesAllowsLoopbackWAF(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	if err := configureTrustedProxies(r, []string{"127.0.0.1", "::1"}); err != nil {
		t.Fatalf("configureTrustedProxies() error = %v", err)
	}
	r.GET("/client-ip", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/client-ip", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Forwarded-For", "203.0.113.42")
	req.Header.Set("X-Real-IP", "127.0.0.1")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if got := strings.TrimSpace(w.Body.String()); got != "203.0.113.42" {
		t.Fatalf("ClientIP() = %q, want forwarded client IP from trusted loopback proxy", got)
	}
}

func TestConfigureTrustedProxiesAllowsDockerWAF(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	if err := configureTrustedProxies(r, []string{"127.0.0.1", "::1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}); err != nil {
		t.Fatalf("configureTrustedProxies() error = %v", err)
	}
	r.GET("/client-ip", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/client-ip", nil)
	req.RemoteAddr = "172.18.0.2:12345"
	req.Header.Set("X-Forwarded-For", "203.0.113.42")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if got := strings.TrimSpace(w.Body.String()); got != "203.0.113.42" {
		t.Fatalf("ClientIP() = %q, want forwarded client IP from trusted Docker proxy", got)
	}
}

func TestLoggerMiddlewareRedactsSensitiveContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logs bytes.Buffer
	previousOutput := log.Writer()
	previousFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})

	r := gin.New()
	r.Use(loggerMiddleware())
	r.GET("/probe", func(c *gin.Context) {
		c.Set("x-account-email", "alice@example.com")
		c.Set("x-account-proxy", "http://user:secret@proxy.example:8080")
		c.Set("x-model", "gpt-5.5")
		c.Set("x-reasoning-effort", "medium")
		c.Set("x-service-tier", "fast")
		c.Status(http.StatusAccepted)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/probe", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusAccepted)
	}

	got := logs.String()
	for _, forbidden := range []string{"alice@example.com", "secret"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("log output leaked %q: %s", forbidden, got)
		}
	}
	for _, expected := range []string{"GET /probe 202", "gpt-5.5", "effort=medium", "fast"} {
		if !strings.Contains(got, expected) {
			t.Fatalf("log output missing %q: %s", expected, got)
		}
	}
}

func TestLoggerMiddlewareUsesStreamingOutcomeOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logs bytes.Buffer
	previousOutput := log.Writer()
	previousFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})

	r := gin.New()
	r.Use(loggerMiddleware())
	r.POST("/v1/responses", func(c *gin.Context) {
		// 模拟 SSE 已提交 200 后才发现下游断开；真实 HTTP 状态无法回写，
		// 但访问日志必须记录最终内部结果 499。
		c.Status(http.StatusOK)
		c.Set(proxy.AccessLogStatusContextKey, 499)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("wire status = %d, want %d", w.Code, http.StatusOK)
	}
	if got := logs.String(); !strings.Contains(got, "POST /v1/responses 499") {
		t.Fatalf("access log must use stream outcome override: %s", got)
	}
}

func TestRequestObservabilityCorrelatesLocalFailures(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("LOG_DISABLED", "true")
	var logs bytes.Buffer
	previousOutput := log.Writer()
	previousFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})

	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "observability.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r := gin.New()
	configureRequestObservability(r, nil, db)
	r.Use(api.RequestContextMiddleware(), api.VersionMiddleware())
	configureRequestBodyMiddleware(r, 512)
	r.POST("/v1/responses", func(c *gin.Context) { c.Status(http.StatusAccepted) })
	r.POST("/v1/models", func(c *gin.Context) { c.Status(http.StatusAccepted) })
	r.GET("/v1/videos/:id", func(c *gin.Context) { c.Status(http.StatusNotFound) })
	r.GET("/v1/panic", func(c *gin.Context) { panic("test panic") })
	r.GET("/v1/committed-panic", func(c *gin.Context) {
		c.String(http.StatusOK, "committed")
		panic("test committed panic")
	})
	r.GET("/api/admin/health", func(c *gin.Context) { c.Status(http.StatusOK) })

	type testCase struct {
		name, method, target, body, route, match, stage string
		wireStatus, outcomeStatus                       int
	}
	cases := []testCase{
		{"unmatched API route", http.MethodPost, "/v1/responses/SECRET_PATH?key=SECRET_QUERY", "", "/v1/responses/:segment", "unmatched", "route_not_found", 404, 404},
		{"wrong method on known path", http.MethodGet, "/v1/models", "", "/v1/models", "unmatched", "route_not_found", 404, 404},
		{"handler 404", http.MethodGet, "/v1/videos/SECRET_PATH?key=SECRET_QUERY", "", "/v1/videos/:id", "matched", "local_or_gateway", 404, 404},
		{"early reject", http.MethodPost, "/v1/responses", strings.Repeat("a", 513), "/v1/responses", "matched", "local_or_gateway", 413, 413},
		{"panic", http.MethodGet, "/v1/panic", "", "/v1/panic", "matched", "panic", 500, 500},
		{"committed panic", http.MethodGet, "/v1/committed-panic", "", "/v1/committed-panic", "matched", "panic", 200, 500},
	}
	byID := make(map[string]testCase, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer SECRET_BEARER")
			req.Header.Set("X-Request-ID", "SECRET_FOREIGN_ID")
			req.Header.Set("X-Codex2API-Request-ID", "SECRET_GATEWAY_SPOOF")
			req.Header.Set("User-Agent", "diagnostic-test/1.0")
			r.ServeHTTP(w, req)
			if w.Code != tc.wireStatus {
				t.Fatalf("wire status %d, want %d", w.Code, tc.wireStatus)
			}
			id := w.Header().Get("X-Codex2API-Request-ID")
			if id == "" || strings.Contains(id, "SECRET_") {
				t.Fatalf("missing gateway-generated response ID: %q", id)
			}
			if tc.name == "early reject" {
				var reject struct {
					Error struct {
						RequestID string `json:"request_id"`
					} `json:"error"`
				}
				if json.Unmarshal(w.Body.Bytes(), &reject) != nil || reject.Error.RequestID != id || !strings.Contains(logs.String(), `"request_id":"`+id+`"`) {
					t.Fatalf("413 body, size diagnostics and gateway ID differ: %s", w.Body.String())
				}
			}
			if _, duplicate := byID[id]; duplicate {
				t.Fatalf("gateway reused request ID %q", id)
			}
			byID[id] = tc
			line := fmt.Sprintf("%s %s %d ", tc.method, tc.route, tc.outcomeStatus)
			if got := logs.String(); strings.Count(got, line) != 1 || !strings.Contains(got, "request_id="+id) || strings.Contains(got, "SECRET_") {
				t.Fatalf("access log does not safely correlate %q: %s", id, got)
			}
		})
	}
	for _, scan := range []struct{ target, safeShape string }{
		{"/SECRET_PATH/SECRET_TAIL?key=SECRET_QUERY", "/:segment/:segment"},
		{"/api/admin/SECRET_PATH", "/api/admin/:segment"},
		{"/admin/SECRET_PATH", "/admin/:segment"},
		{"/v10/SECRET_PATH", "/:segment/:segment"},
	} {
		logs.Reset()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, scan.target, nil)
		req.Header.Set("X-Request-ID", "SECRET_FOREIGN_ID")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound || !strings.Contains(logs.String(), "GET "+scan.safeShape+" 404 ") || strings.Contains(logs.String(), "SECRET_") {
			t.Fatalf("non-API scan should have only a redacted access log: status=%d log=%s", w.Code, logs.String())
		}
	}
	logs.Reset()
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/admin/health", nil))
	if logs.Len() != 0 {
		t.Fatalf("successful admin health polling must stay quiet: %s", logs.String())
	}

	db.FlushUsageLogs()
	rows, err := db.ListRecentUsageLogs(context.Background(), 20)
	if err != nil || len(rows) != len(cases) {
		t.Fatalf("got %d usage rows for %d failures: %v", len(rows), len(cases), err)
	}
	for _, row := range rows {
		tc, ok := byID[row.RequestID]
		if !ok {
			t.Fatalf("unexpected usage request ID %q", row.RequestID)
		}
		delete(byID, row.RequestID)
		var diagnostic struct {
			RequestID       string `json:"request_id"`
			Method          string `json:"method"`
			RouteMatch      string `json:"route_match"`
			RouteShape      string `json:"route_shape"`
			Fingerprint     string `json:"route_fingerprint"`
			Stage           string `json:"stage"`
			Summary         string `json:"summary"`
			UpstreamUAState string `json:"upstream_ua_state"`
			HTTPStatus      int    `json:"downstream_http_status"`
		}
		if err := json.Unmarshal([]byte(row.DiagnosticContext), &diagnostic); err != nil {
			t.Fatalf("%s: decode usage diagnostic: %v", tc.name, err)
		}
		if diagnostic.RequestID != row.RequestID || diagnostic.Method != tc.method || diagnostic.RouteMatch != tc.match || diagnostic.RouteShape != tc.route || diagnostic.Stage != tc.stage || diagnostic.HTTPStatus != tc.wireStatus {
			t.Fatalf("%s: incorrect usage diagnostic: %+v", tc.name, diagnostic)
		}
		if (diagnostic.Fingerprint != "") != strings.Contains(tc.route, ":segment") || strings.Contains(row.DiagnosticContext+row.Endpoint+row.ErrorMessage, "SECRET_") {
			t.Fatalf("%s: unsafe or missing redaction evidence: %+v", tc.name, row)
		}
		if tc.match == "unmatched" && (row.Endpoint != tc.route || !strings.Contains(diagnostic.Summary, "No route matched "+tc.method+" "+tc.route)) {
			t.Fatalf("%s: missing readable route summary: %+v", tc.name, row)
		}
		if tc.name == "handler 404" && !strings.Contains(diagnostic.Summary, "on matched route") {
			t.Fatalf("matched 404 not distinguished: %q", diagnostic.Summary)
		}
		if row.StatusCode != tc.outcomeStatus || row.ClientUserAgent != "diagnostic-test/1.0" || row.UpstreamUserAgent != "" || diagnostic.UpstreamUAState != "not_observed" || row.TotalTokens != 0 || row.AccountBilled != 0 || row.UserBilled != 0 {
			t.Fatalf("%s: bad local usage metadata or unexpected billing: %+v", tc.name, row)
		}
	}
}
