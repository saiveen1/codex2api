package wsrelay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/proxy"
	"github.com/gorilla/websocket"
)

func TestReusablePoolBaseKeyWithModelIsolatesTemplateIdentity(t *testing.T) {
	if got := reusablePoolBaseKeyWithModel("cache-key", "gpt-5.4"); got != "cache-key|m:gpt-5.4" {
		t.Fatalf("got %q", got)
	}
	if got := reusablePoolBaseKeyWithModel("cache-key", "gpt-5.4-mini"); got != "cache-key|m:gpt-5.4-mini" {
		t.Fatalf("got %q", got)
	}
	if reusablePoolBaseKeyWithModel("cache-key", "gpt-5.4") == reusablePoolBaseKeyWithModel("cache-key", "gpt-5.4-mini") {
		t.Fatal("different models must not share reusable base key")
	}
	if got := reusablePoolBaseKeyWithModel("cache-key", ""); got != "cache-key" {
		t.Fatalf("empty model should preserve base key, got %q", got)
	}
	if got := reusablePoolBaseKeyWithModel("", "gpt-5.4"); got != "" {
		t.Fatalf("empty base key stays empty, got %q", got)
	}
	// Matching identity preserves reuse.
	a := reusablePoolBaseKeyWithModel("cache-key", "gpt-5.4")
	b := reusablePoolBaseKeyWithModel("cache-key", "gpt-5.4")
	if a != b {
		t.Fatalf("same identity must match: %q vs %q", a, b)
	}
}

func TestWSBusyDetectorPoolIsolatedFromBusiness(t *testing.T) {
	t.Setenv("CODEX_WS_STATELESS_ONESHOT", "false")
	t.Setenv("CODEX_DISABLE_GENERATED_ATTESTATION", "true")
	setBusyRuntimeSettings(t, func(s *proxy.RuntimeSettings) {
		s.CodexWSStatelessSlots = 1
		s.CodexWSDownstreamKeepaliveSlots = 4
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if strings.Contains(string(frame), "codex-detector:") || strings.Contains(r.Header.Get("Session-Id"), "codex-detector:") || strings.Contains(r.Header.Get("Conversation-Id"), "codex-detector:") {
				t.Error("local detector namespace leaked into the upstream request")
			}
			// No response ID: live continuation bindings protect their original slots.
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	previous := proxy.GetResinConfig()
	proxy.SetResinConfig(&proxy.ResinConfig{BaseURL: server.URL, PlatformName: "test"})
	t.Cleanup(func() { proxy.SetResinConfig(previous) })
	manager := NewManager()
	t.Cleanup(manager.Stop)
	executor := NewExecutorWithManager(manager)
	account := &auth.Account{DBID: 42, AccessToken: "fixture-token"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	detector := proxy.WithCodexDetectorRequest(ctx)
	run := func(ctx context.Context, sessionID string, owner pendingOwner) *WsConnection {
		t.Helper()
		body := []byte(`{"model":"gpt-5.4","input":"hello","prompt_cache_key":"shared-upstream-cache"}`)
		resp, err := executor.ExecuteRequestViaWebsocket(ctx, account, body, sessionID, "", "fixture", nil, nil, "shared-base")
		if err != nil {
			t.Fatal(err)
		}
		httpResp := websocketResponseToHTTP(ctx, resp, http.StatusOK, nil)
		defer httpResp.Body.Close()
		if resp.pendingReq.owner != owner {
			t.Fatalf("pending owner = %q, want %q", resp.pendingReq.owner, owner)
		}
		if _, err := io.Copy(io.Discard, httpResp.Body); err != nil {
			t.Fatal(err)
		}
		return resp.conn
	}
	for _, sessionID := range []string{"shared-explicit-session", "stateless-shared-fixture"} {
		business := run(ctx, sessionID, pendingOwnerBusiness)
		first := run(detector, sessionID, pendingOwnerIntelligenceCheck)
		second := run(detector, sessionID, pendingOwnerIntelligenceCheck)
		if business == first || first != second {
			t.Fatalf("detector/business isolation or detector reuse failed for %q", sessionID)
		}
	}
	t.Setenv("CODEX_WS_STATELESS_ONESHOT", "true")
	first := run(detector, "stateless-shared-fixture", pendingOwnerIntelligenceCheck)
	second := run(detector, "stateless-shared-fixture", pendingOwnerIntelligenceCheck)
	if first.PoolKey == second.PoolKey || !isOneShotPoolConn(first) || !isOneShotPoolConn(second) {
		t.Fatal("detector stateless fallback keys must be one-shot and distinct even for the same input")
	}
}
