package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

func TestWSBusyWaitBudgetFallbackAndCharge(t *testing.T) {
	const limit = 30 * time.Second
	parent := context.Background()
	ChargeWSBusyWait(parent, limit)
	if got := WSBusyWaitRemaining(parent, limit); got != limit {
		t.Fatalf("unmarked remaining = %v, want %v", got, limit)
	}
	ctx := withNewWSBusyWaitBudget(parent)
	ChargeWSBusyWait(context.WithoutCancel(ctx), 10*time.Second)
	ChargeWSBusyWait(ctx, -time.Second)
	if got := WSBusyWaitRemaining(ctx, limit); got != 20*time.Second {
		t.Fatalf("remaining = %v, want 20s", got)
	}
	ChargeWSBusyWait(ctx, time.Duration(1<<63-1))
	ChargeWSBusyWait(ctx, time.Second)
	if got := WSBusyWaitRemaining(ctx, limit); got != 0 {
		t.Fatalf("exhausted remaining = %v, want zero", got)
	}
}

var errTestWSBusyWait = errors.New("acquire websocket connection timed out waiting for busy session")

func setupWSBusyBudgetTest(t *testing.T) (*Handler, *auth.Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	enableCatchAllContinuousRetry(t)
	settings := CurrentRuntimeSettings()
	settings.CodexForceWebsocket = true
	ApplyRuntimeSettings(settings)
	previousExec := WebsocketExecuteFunc
	t.Cleanup(func() { WebsocketExecuteFunc = previousExec })
	h, store := newRetryTestHandler(t)
	store.SetRetryIntervalMS(10_000) // Busy failover must not sleep through this backoff.
	store.SetTransportRetryPolicy(transportRetryPolicySticky)
	return h, store
}

func TestWSBusyHTTPResponsesBudgetAndHardExclusion(t *testing.T) {
	const limit = 30 * time.Second
	for _, tc := range []struct {
		name       string
		allBusy    bool
		pinnedTurn bool
	}{
		{name: "healthy alternative"},
		{name: "hard exclusions exhaust pool", allBusy: true},
		{name: "continuation stays bound", pinnedTurn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store := setupWSBusyBudgetTest(t)
			for id := int64(1); id <= 2; id++ {
				store.AddAccount(&auth.Account{DBID: id, AccessToken: "test-token", PlanType: "pro", AccountID: fmt.Sprintf("ws-busy-account-%d", id)})
			}
			attempts := make(map[int64]bool)
			const sessionID = "ws-busy-http-test-session"
			key := sessionAffinityKey(sessionID, 0)
			WebsocketExecuteFunc = func(ctx context.Context, account *auth.Account, _ []byte, _, _, _ string, _ *DeviceProfileConfig, _ http.Header, _ string) (*http.Response, error) {
				if !HasWSAccountAdmission(ctx, account) {
					t.Error("selected account admission missing from HTTP upstream attempt")
				}
				if attempts[account.ID()] {
					t.Errorf("busy account %d was retried", account.ID())
					return nil, context.Canceled
				}
				first := len(attempts) == 0
				attempts[account.ID()] = true
				want := time.Duration(0)
				if first {
					want = limit
				}
				if budget := wsBusyWaitBudgetFromContext(ctx); budget == nil || WSBusyWaitRemaining(ctx, limit) != want {
					t.Errorf("HTTP upstream attempt %d remaining = %v (marked=%v), want %v", len(attempts), WSBusyWaitRemaining(ctx, limit), budget != nil, want)
				}
				if first || tc.allBusy {
					ChargeWSBusyWait(ctx, WSBusyWaitRemaining(ctx, limit))
					return nil, errTestWSBusyWait
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: sseBody(
					`{"type":"response.created","response":{"id":"resp_ws_busy_budget"}}`,
					`{"type":"response.output_text.delta","delta":"healthy alternative"}`,
					`{"type":"response.completed","response":{"id":"resp_ws_busy_budget","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				)}, nil
			}
			recorder := invokeResponsesHandlerWithContext(t, func(c *gin.Context) {
				ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
				t.Cleanup(cancel)
				c.Request = c.Request.WithContext(ctx)
				if tc.pinnedTurn {
					c.Request.Header.Set("Session-Id", sessionID)
					c.Request.Header.Set(codexTurnStateHeader, "ws-busy-http-test-turn")
					identity := resolveRequestSessionIdentity(c.Request.Header, nil)
					key = sessionAffinityKey(identity.affinityID, 0)
					for _, account := range store.Accounts() {
						if account.ID() == 1 {
							store.BindSessionAffinity(key, account, "")
						}
					}
				}
			}, h.Responses, []byte(`{"model":"gpt-5.5","input":"hello","stream":true}`))
			if tc.pinnedTurn {
				if len(attempts) != 1 || !attempts[1] {
					t.Fatalf("continuation changed account: %v", attempts)
				}
				if bound, ok := store.SessionAffinityAccountID(key); !ok || bound != 1 {
					t.Fatalf("busy continuation lost its binding: account=%d ok=%v", bound, ok)
				}
			} else if len(attempts) != 2 {
				t.Fatalf("upstream attempt accounts = %v, want both accounts; body=%s", attempts, recorder.Body.String())
			}
			if tc.pinnedTurn || tc.allBusy {
				if recorder.Code != http.StatusServiceUnavailable {
					t.Fatalf("busy pool status=%d body=%s", recorder.Code, recorder.Body.String())
				}
			} else if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "response.completed") {
				t.Fatalf("healthy failover status=%d body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestWSBusyNativeResponsesTurnsIsolateBudgetAndDoNotPenalize(t *testing.T) {
	const limit = 30 * time.Second
	h, store := setupWSBusyBudgetTest(t)
	account := &auth.Account{DBID: 1, AccessToken: "test-token", PlanType: "pro", AccountID: "ws-busy-turn-test"}
	store.AddAccount(account)
	var calls atomic.Int32
	WebsocketExecuteFunc = func(ctx context.Context, selected *auth.Account, _ []byte, _, _, _ string, _ *DeviceProfileConfig, _ http.Header, _ string) (*http.Response, error) {
		if selected != account || !HasWSAccountAdmission(ctx, selected) {
			t.Error("selected account admission missing from native WS upstream attempt")
		}
		call := calls.Add(1)
		if budget := wsBusyWaitBudgetFromContext(ctx); budget == nil || WSBusyWaitRemaining(ctx, limit) != limit {
			t.Errorf("native upstream call %d remaining = %v (marked=%v), want %v", call, WSBusyWaitRemaining(ctx, limit), budget != nil, limit)
		}
		ChargeWSBusyWait(ctx, limit)
		return nil, errTestWSBusyWait
	}
	router := gin.New()
	h.RegisterRoutes(router)
	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := 1; i <= 2; i++ {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.5","input":"hello"}`)); err != nil {
			t.Fatal(err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, frame, err := conn.ReadMessage(); err != nil || gjson.GetBytes(frame, "type").String() != "error" {
			t.Fatalf("turn %d: expected a terminal error without closing the connection, frame=%s err=%v", i, frame, err)
		}
		if got := calls.Load(); got != int32(i) {
			t.Fatalf("turn %d: upstream calls = %d, want %d", i, got, i)
		}
	}
	account.Mu().RLock()
	streak, kind, lastFailure := account.FailureStreak, account.LastFailureKind, account.LastFailureAt
	account.Mu().RUnlock()
	if streak != 0 || kind != "" || !lastFailure.IsZero() {
		t.Fatalf("busy timeout penalized healthy account: streak=%d kind=%q lastFailure=%v", streak, kind, lastFailure)
	}
}
