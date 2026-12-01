package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/codex2api/internal/oauthgateway/service"
)

func TestOAuthGatewayPerAccountRuntimeProxyValidation(t *testing.T) {
	h, r, _ := newOAuthGatewayAdminFixture(t)
	good := "http://one-runtime.example.invalid:8080"
	other := "http://two-runtime.example.invalid:8080"
	if _, err := h.db.InsertProxy(t.Context(), good, "one"); err != nil {
		t.Fatal(err)
	}
	id, err := h.db.InsertProxy(t.Context(), other, "two")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = (oauthGatewayTarget{h}).ValidateRuntimeDestination(t.Context(), nil, map[string]struct{}{good: {}, other: {}}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"unknown", "disabled", "failed"} {
		t.Run(mode, func(t *testing.T) {
			candidate := other
			enabled := true
			if err := h.db.UpdateProxy(t.Context(), id, nil, nil, &enabled); err != nil {
				t.Fatal(err)
			}
			if err := h.db.UpdateProxyTestResult(t.Context(), id, other, "untested", "", "", 0); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "unknown":
				candidate = "http://missing.example.invalid:8080"
			case "disabled":
				enabled = false
				if err := h.db.UpdateProxy(t.Context(), id, nil, nil, &enabled); err != nil {
					t.Fatal(err)
				}
			case "failed":
				if err := h.db.UpdateProxyTestResult(t.Context(), id, other, "error", "", "", 0); err != nil {
					t.Fatal(err)
				}
			}
			in := service.Input{RequestID: "runtime-validation", RuntimeProxy: good, Accounts: []service.InputAccount{{Identifier: "one@example.invalid", Password: "synthetic", TOTPSecret: "JBSWY3DPEHPK3PXP", RuntimeProxy: candidate}}}
			raw, _ := json.Marshal(in)
			for _, endpoint := range []string{"preview", "jobs"} {
				w := oauthGatewayRequest(r, "POST", endpoint, string(raw))
				if w.Code != 400 || !strings.Contains(w.Body.String(), "runtime_proxy_unavailable") {
					t.Fatalf("%s %s accepted: %d %s", mode, endpoint, w.Code, w.Body.String())
				}
			}
		})
	}
	in := service.Input{RequestID: "repair-pin", RecoveryAccountID: 42, Accounts: []service.InputAccount{{Identifier: "one@example.invalid", Password: "synthetic", TOTPSecret: "JBSWY3DPEHPK3PXP", RuntimeProxy: good}}}
	raw, _ := json.Marshal(in)
	w := oauthGatewayRequest(r, "POST", "jobs", string(raw))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_recovery_destination") {
		t.Fatalf("repair allowed runtime pin: %d %s", w.Code, w.Body.String())
	}
}

func TestOAuthGatewayAllowsMultipleAccountsOnExclusiveRuntimeProxy(t *testing.T) {
	h, r, state := newOAuthGatewayAdminFixture(t)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/oauth/capabilities":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"protocol":{"name":"codex-account-gateway.oauth","version":1,"revision":3},"oauth_methods":["password_totp"],"features":{"result_item_mapping":true,"request_id_lookup":true},"countries":["auto"],"environments":["auto"],"proxy_modes":["system"],"workspace_policies":["team_preferred"],"max_batch_size":100,"max_upload_bytes":1048576}}`))
		case "/api/v1/oauth/preview":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"valid":true,"count":2,"rows":[{"line":1,"identifier_masked":"o***@example.invalid"},{"line":2,"identifier_masked":"t***@example.invalid"}],"errors":[]}}`))
		default:
			t.Errorf("unexpected gateway path: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gateway.Close()
	if _, err := h.oauthGateway.app.SaveSettings(service.Settings{OAuthURL: gateway.URL, OAuthToken: "synthetic-token"}); err != nil {
		t.Fatal(err)
	}
	const proxy = "http://exclusive-runtime.example.invalid:8080"
	id, err := h.db.InsertProxy(t.Context(), proxy, "exclusive")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := h.db.InsertAccount(t.Context(), "owner", "synthetic-refresh", proxy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateProxyAccess(t.Context(), id, true, []int64{owner}); err != nil {
		t.Fatal(err)
	}
	first := service.InputAccount{Identifier: "one@example.invalid", Password: "synthetic", TOTPSecret: "JBSWY3DPEHPK3PXP"}
	second := service.InputAccount{Identifier: "two@example.invalid", Password: "synthetic", TOTPSecret: "JBSWY3DPEHPK3PXP", RuntimeProxy: proxy}
	for i, in := range []service.Input{
		{RuntimeProxy: proxy, SourceText: "one@example.invalid----synthetic----JBSWY3DPEHPK3PXP\n\ntwo@example.invalid----synthetic----JBSWY3DPEHPK3PXP"},
		{RuntimeProxy: proxy, Accounts: []service.InputAccount{first, second}},
		{Accounts: []service.InputAccount{{Identifier: first.Identifier, Password: first.Password, TOTPSecret: first.TOTPSecret, RuntimeProxy: proxy}, second}},
	} {
		in.RequestID = "exclusive-multi-" + strconv.Itoa(i)
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		w := oauthGatewayRequest(r, "POST", "preview", string(raw))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"valid":true`) {
			t.Fatalf("preview rejected shared use of an exclusive proxy: %d %s", w.Code, w.Body.String())
		}
		w = oauthGatewayRequest(r, "POST", "jobs", string(raw))
		if w.Code != http.StatusAccepted {
			t.Fatalf("create rejected shared use of an exclusive proxy: %d %s", w.Code, w.Body.String())
		}
		stored, err := state.View()
		if err != nil || len(stored.Jobs) != 1 || !slices.Equal(stored.Jobs[0].Groups[0].ExclusiveProxyIDs, []int64{id, id}) {
			t.Fatalf("missing explicit assignments for both rows: %v", err)
		}
		if err := state.Update(func(s *service.State) error { s.Jobs = nil; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	// The local importer can append another account even though the proxy already has a binding.
	account := json.RawMessage(`{"platform":"openai","type":"oauth","name":"new","credentials":{"email":"third@example.invalid","access_token":"synthetic-at","refresh_token":"synthetic-rt","chatgpt_user_id":"user-third","chatgpt_account_id":"workspace-third","workspace_name":"Fixture","plan_type":"plus"}}`)
	h.store.SetImportUsageProbeEnabled(false)
	result, err := (oauthGatewayTarget{h}).ImportExclusive(t.Context(), account, nil, proxy, id, false)
	if err != nil || len(result.CreatedIDs) != 1 || !h.store.ProxyAllowedForAccount(owner, proxy) || !h.store.ProxyAllowedForAccount(result.CreatedIDs[0], proxy) || h.store.ProxyAllowedForAccount(0, proxy) {
		t.Fatalf("runtime grants were not appended without changing pool access: %+v %v", result, err)
	}
}
