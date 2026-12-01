package wsrelay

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
	"github.com/codex2api/proxy"
	"github.com/gorilla/websocket"
)

func admittedOverflowFixture(t *testing.T) (*Manager, *auth.Account, string, *atomic.Int64, *atomic.Bool) {
	t.Helper()
	setBusyRuntimeSettings(t, func(s *proxy.RuntimeSettings) {
		s.CodexWSBusyOverflow = true
		s.CodexWSBusyPatienceSec = 0
	})
	var calls atomic.Int64
	var deny atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if deny.Load() {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	m := NewManager()
	t.Cleanup(m.Stop)
	return m, &auth.Account{DBID: 42, AccessToken: "synthetic", KeepConcurrencyOnDegrade: true}, "ws" + strings.TrimPrefix(srv.URL, "http"), &calls, &deny
}

func TestAdmittedOverflowFiftyConnectionsOneAccount(t *testing.T) {
	m, account, url, calls, _ := admittedOverflowFixture(t)
	store := auth.NewStore(nil, nil, nil)
	t.Cleanup(store.Stop)
	store.SetMaxConcurrency(50)
	store.AddAccount(account)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		wc  *WsConnection
		err error
	}
	results := make(chan result, 50)
	for range 50 {
		a := store.TakePreferredAccountWithDispatch(account.ID(), 0, nil, nil, auth.DispatchPolicyStandard)
		if a != account {
			t.Fatal("scheduler unexpectedly rejected an available slot")
		}
		t.Cleanup(func() { store.Release(a) })
		go func() {
			wc, _, err := m.AcquireConnection(proxy.WithWSAccountAdmission(ctx, a), a, url, "same-session", nil, "")
			results <- result{wc, err}
		}()
	}
	if extra := store.TakePreferredAccountWithDispatch(account.ID(), 0, nil, nil, auth.DispatchPolicyStandard); extra != nil {
		store.Release(extra)
		t.Fatal("scheduler admitted a 51st request")
	}
	seen := make(map[*WsConnection]bool)
	for range 50 {
		r := <-results
		if r.err != nil {
			t.Errorf("admitted acquire: %v", r.err)
			continue
		}
		if r.wc == nil || r.wc.session.PendingCount() != 1 || seen[r.wc] {
			t.Error("requests shared or lost a read lease")
		}
		seen[r.wc] = true
	}
	if len(seen) != 50 || calls.Load() != 50 {
		t.Fatalf("distinct sockets=%d handshakes=%d; want 50 each", len(seen), calls.Load())
	}
}

func TestAdmittedOverflowProtectedSiblingsAndHandshakeFailure(t *testing.T) {
	m, a, url, calls, deny := admittedOverflowFixture(t)
	m.probeFunc = func(*WsConnection) bool { return true }
	const lane = "busy-lane"
	main, _ := newBusyTestConnection(t, m, a, url, lane)
	bindings := map[string]*WsConnection{}
	for i := 1; i <= 2; i++ {
		key := fmt.Sprintf("%s#ovf-%d", lane, i)
		wc, pr := newBusyTestConnection(t, m, a, url, key)
		wc.session.RemovePendingRequest(pr.RequestID)
		wc.session.markUserContext()
		m.BindResponseConn(key, wc, key, a.ID(), "key")
		bindings[key] = wc
	}
	ctx := proxy.WithWSAccountAdmission(t.Context(), a)
	for _, other := range []context.Context{t.Context(), proxy.WithWSAccountAdmission(t.Context(), &auth.Account{DBID: a.ID()}), proxy.WithCodexDetectorRequest(ctx), withConnectionCapacityKind(ctx, nil, []byte(`{"generate":false}`))} {
		wc, _, why, err := m.tryAcquireBusyOverflow(other, a, url, lane, nil, "")
		if wc != nil || err != nil || why != busyOverflowBindingProtected || calls.Load() != 0 {
			t.Fatalf("ineligible request bypassed protected slots: %v %s %v", wc, why, err)
		}
	}
	wc, pr, err := m.AcquireConnection(ctx, a, url, lane, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if wc == main || !isOneShotPoolConn(wc) || calls.Load() != 1 {
		t.Fatal("expected a private fourth connection")
	}
	wc.cancelUnsentReadLease(pr.RequestID)
	wc.session.RemovePendingRequest(pr.RequestID)
	// Same unwind as a model quota rejection before response.create is written.
	m.releaseUnusedChatCapacity(wc)
	if _, pooled := m.connections.Load(wc.PoolKey); pooled || wc.IsConnected() || !wc.capacitySlot.Load().released.Load() {
		t.Fatal("unused private socket or dial reservation survived a rejected send")
	}
	deny.Store(true)
	_, _, err = m.AcquireConnection(ctx, a, url, lane, nil, "")
	var hs *HandshakeHTTPError
	if !errors.As(err, &hs) || hs.StatusCode != 429 || hs.Header.Get("Retry-After") != "3" || calls.Load() != 2 {
		t.Fatalf("lost dynamic dial rejection: %v", err)
	}
	for id, original := range bindings {
		if got, _ := m.lookupResponseConn(id, a.ID(), "key"); got != original {
			t.Fatal("overflow displaced an existing response binding")
		}
	}
	if main.session.PendingCount() != 1 {
		t.Fatal("overflow displaced the primary request")
	}
}

func TestAdmittedOverflowLeaseFailureDoesNotHideNextHandshake(t *testing.T) {
	m, a, url, calls, deny := admittedOverflowFixture(t)
	const lane = "lease-race"
	newBusyTestConnection(t, m, a, url, lane)
	first, held := newBusyTestConnection(t, m, a, url, lane+"#ovf-1")
	first.session.RemovePendingRequest(held.RequestID)
	// The reader can be arbitrating a late idle frame when BeginReadLease runs.
	m.probeFunc = func(wc *WsConnection) bool {
		state := wc.ensureReadState()
		state.mu.Lock()
		state.idleSniffing = true
		state.mu.Unlock()
		return true
	}
	deny.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _, err := m.AcquireConnection(proxy.WithWSAccountAdmission(ctx, a), a, url, lane, nil, "")
	var hs *HandshakeHTTPError
	if !errors.As(err, &hs) || hs.StatusCode != 429 || hs.Header.Get("Retry-After") != "3" || calls.Load() != 1 || first.IsConnected() {
		t.Fatalf("expected lease rollback followed by a visible upstream 429; dials=%d err=%v", calls.Load(), err)
	}
}
