package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

func TestTrainingOptOutAdminRoute(t *testing.T) {
	h, id, serve := trainingOptOutAdminFixture(t, nil)
	calls := 0
	var result string
	var submitErr error
	h.trainingOptOutSubmit = func(ctx context.Context, store *auth.Store, account *auth.Account, token, workspace string) (string, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 15*time.Second {
			t.Fatal("missing or excessive request deadline")
		}
		if account.ID() != id || token != "synthetic-bearer" || workspace != "original-workspace" {
			t.Fatal("submission did not use the original account identity")
		}
		if route, usable := store.ResolveUsableForwardProxyForAccount(account); !usable || route != "http://account-proxy.example:8080" {
			t.Fatal("submission did not receive the original account's egress configuration")
		}
		return result, submitErr
	}
	const confirmed = `{"confirmed":true}`
	for _, tc := range []struct {
		name, method, contentType, body string
		auth                            bool
		status                          int
	}{
		{"get", http.MethodGet, "application/json", confirmed, true, 404},
		{"unauthorized", http.MethodPost, "application/json", confirmed, false, 401},
		{"missing", http.MethodPost, "application/json", "", true, 400},
		{"false", http.MethodPost, "application/json", `{"confirmed":false}`, true, 400},
		{"string", http.MethodPost, "application/json", `{"confirmed":"true"}`, true, 400},
		{"duplicate", http.MethodPost, "application/json", `{"confirmed":false,"confirmed":true}`, true, 400},
		{"extra URL", http.MethodPost, "application/json", `{"confirmed":true,"url":"https://other.example"}`, true, 400},
		{"trailing JSON", http.MethodPost, "application/json", confirmed + `{}`, true, 400},
		{"oversized", http.MethodPost, "application/json", confirmed + strings.Repeat(" ", 512), true, 400},
		{"non JSON", http.MethodPost, "text/plain", confirmed, true, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := serve(tc.method, id, tc.contentType, tc.body, tc.auth); rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
		})
	}
	if rec := serve(http.MethodPost, -1, "application/json", confirmed, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid ID returned %d, want 400", rec.Code)
	}
	if calls != 0 {
		t.Fatal("a request bypassed the method, auth, or confirmation gate")
	}
	for _, tc := range []struct {
		result string
		err    error
		status int
	}{
		{"confirmed", nil, 200},
		{"submitted", nil, 200},
		{"", proxy.ErrTrainingOptOutEgress, 409},
		{"", context.DeadlineExceeded, 504},
		{"confirmed", errors.New("synthetic upstream secret"), 502},
		{"unknown", nil, 502},
	} {
		result, submitErr = tc.result, tc.err
		before := calls
		rec := serve(http.MethodPost, id, "application/json", " { \"confirmed\" : true } ", true)
		var reply map[string]string
		if rec.Code != tc.status || calls != before+1 || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || len(reply) != 1 {
			t.Fatalf("status=%d body=%s calls=%d; want %d and one call", rec.Code, rec.Body.String(), calls-before, tc.status)
		}
		if tc.status == http.StatusOK && reply["status"] != tc.result ||
			tc.status != http.StatusOK && (reply["error"] == "" || strings.Contains(reply["error"], "synthetic")) {
			t.Fatalf("unexpected response: %s", rec.Body.String())
		}
	}
}

func TestTrainingOptOutAccountScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		creds  map[string]any
		alter  func(*Handler, int64) error
		status int
	}{
		{name: "relay", creds: map[string]any{"upstream_type": auth.UpstreamOpenAIResponses}, status: 409},
		{name: "api key", creds: map[string]any{"api_key": "synthetic-api-key"}, status: 409},
		{name: "custom base", creds: map[string]any{"base_url": "https://relay.example"}, status: 409},
		{name: "claude", creds: map[string]any{"upstream_type": auth.UpstreamClaude}, status: 409},
		{name: "grok", creds: map[string]any{"upstream_type": auth.UpstreamGrok}, status: 409},
		{name: "other provider", creds: map[string]any{"upstream_type": "other"}, status: 409},
		{name: "agent identity", creds: map[string]any{"auth_mode": auth.CodexAuthModeAgentIdentity}, status: 409},
		{name: "expired bearer", creds: map[string]any{"expires_at": "2000-01-01T00:00:00Z"}, status: 409},
		{name: "missing workspace", creds: map[string]any{"account_id": ""}, status: 409},
		{name: "disabled in database", alter: func(h *Handler, id int64) error {
			return h.db.SetAccountEnabled(context.Background(), id, false)
		}, status: 409},
		{name: "locked in database", alter: func(h *Handler, id int64) error {
			return h.db.SetAccountLocked(context.Background(), id, true)
		}, status: 409},
		{name: "stale runtime proxy binding", alter: func(h *Handler, id int64) error {
			return h.db.UpdateAccountProxyURL(context.Background(), id, "http://new-proxy.example:8080")
		}, status: 409},
		{name: "removed from runtime", alter: func(h *Handler, id int64) error {
			h.store.RemoveAccount(id)
			return nil
		}, status: 404},
		{name: "deleted in database with stale runtime", alter: func(h *Handler, id int64) error {
			return h.db.SoftDeleteAccount(context.Background(), id)
		}, status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id, serve := trainingOptOutAdminFixture(t, tc.creds)
			h.trainingOptOutSubmit = func(context.Context, *auth.Store, *auth.Account, string, string) (string, error) {
				t.Fatal("ineligible account reached upstream submission")
				return "", nil
			}
			if tc.alter != nil {
				if err := tc.alter(h, id); err != nil {
					t.Fatal(err)
				}
			}
			rec := serve(http.MethodPost, id, "application/json", `{"confirmed":true}`, true)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"error":`) {
				t.Fatalf("status=%d body=%s; want %d and an error", rec.Code, rec.Body.String(), tc.status)
			}
		})
	}
}

func trainingOptOutAdminFixture(t *testing.T, overrides map[string]any) (*Handler, int64, func(string, int64, string, string, bool) *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h, db := newSelfServiceHandler(t, false)
	credentials := map[string]any{
		"access_token":   "synthetic-bearer",
		"account_id":     "original-workspace",
		"custom_headers": map[string]string{"ChatGPT-Account-ID": "overridden-workspace"},
	}
	for key, value := range overrides {
		credentials[key] = value
	}
	ctx := context.Background()
	id, err := db.InsertAccountWithCredentials(ctx, "synthetic-account", credentials, "http://account-proxy.example:8080")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	h.RegisterRoutes(router)
	serve := func(method string, id int64, contentType, body string, authenticate bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/admin/accounts/"+strconv.FormatInt(id, 10)+"/training-opt-out", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		if authenticate {
			req.Header.Set("X-Admin-Key", "admin-secret")
		}
		router.ServeHTTP(rec, req)
		return rec
	}
	return h, id, serve
}
