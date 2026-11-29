package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
)

func TestTrainingOptOutTransport(t *testing.T) {
	account := &auth.Account{DBID: 17, CodexUserAgent: "raw:test-codex/1", CustomHeaders: map[string]string{
		"User-Agent":         "pinned-codex/1",
		"Originator":         "test-originator",
		"Authorization":      "must-not-forward",
		"ChatGPT-Account-ID": "must-not-override",
	}}
	const target = "https://chatgpt.com/backend-api/settings/account_user_setting?feature=training_allowed&value=false"
	for _, tc := range []struct {
		name                    string
		code                    int
		contentType, body, want string
	}{
		{"confirmed", 200, "application/json; charset=utf-8", ` { "training_allowed" : false } `, "confirmed"},
		{"accepted JSON", 200, "application/json", `{"success":true}`, "submitted"},
		{"accepted empty", 202, "", "", "submitted"},
		{"no content", 204, "", "", "submitted"},
		{"training still enabled", 200, "application/json", `{"training_allowed":true}`, ""},
		{"string boolean", 200, "application/json", `{"training_allowed":"false"}`, ""},
		{"conflicting acknowledgement", 200, "application/json", `{"success":true,"training_allowed":true}`, ""},
		{"acknowledgement with error", 200, "application/json", `{"success":true,"error":"denied"}`, ""},
		{"contradictory state", 200, "application/json", `{"training_allowed":true,"training_allowed":false}`, ""},
		{"duplicate acknowledgement", 200, "application/json", `{"success":false,"success":true}`, ""},
		{"trailing JSON", 200, "application/json", `{"training_allowed":false} {}`, ""},
		{"HTML challenge", 200, "text/html", `<html>challenge</html>`, ""},
		{"empty HTML", 202, "text/html", "", ""},
		{"challenge header", 202, "", "", ""},
		{"wrong media type", 200, "text/html", `{"training_allowed":false}`, ""},
		{"malformed media type", 200, "application/json; broken", `{"training_allowed":false}`, ""},
		{"generic JSON", 200, "application/json", `{}`, ""},
		{"empty 200", 200, "", "", ""},
		{"202 with error", 202, "application/json", `{"error":"denied"}`, ""},
		{"oversize", 200, "application/json", `{"training_allowed":false}` + strings.Repeat(" ", trainingOptOutResponseLimit), ""},
		{"unauthorized", 401, "application/json", `{"training_allowed":false}`, ""},
		{"rate limited", 429, "application/json", `{"success":true}`, ""},
		{"same host downgrade", 307, "", "", ""},
		{"other host redirect", 302, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := diagnosticRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 || req.Method != http.MethodPatch || req.URL.String() != target || req.Body != nil {
					t.Fatal("expected one PATCH with no body and the fixed URL")
				}
				if req.Header.Get("Authorization") != "Bearer synthetic-token" || req.Header.Get("ChatGPT-Account-ID") != "original-workspace" ||
					req.Header.Get("User-Agent") != "pinned-codex/1" || req.Header.Get("Originator") != "test-originator" || req.Header.Get("Cookie") != "" {
					t.Fatal("request did not carry only the expected identity")
				}
				header := make(http.Header)
				header.Set("Content-Type", tc.contentType)
				if tc.name == "challenge header" {
					header.Set("Cf-Mitigated", "challenge")
				}
				switch tc.code {
				case 307:
					header.Set("Location", "http://chatgpt.com/downgrade")
				case 302:
					header.Set("Location", "https://other.example/redirect")
				}
				return &http.Response{StatusCode: tc.code, Header: header, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			status, err := submitTrainingOptOut(ctx, transport, CodexEgress{URL: trainingOptOutURL}, account, "synthetic-token", "original-workspace")
			if calls != 1 || status != tc.want || (tc.want == "") != errors.Is(err, errTrainingOptOutUpstream) || (tc.want != "" && err != nil) {
				t.Fatalf("calls=%d status=%q error=%v; want one call and status=%q", calls, status, err, tc.want)
			}
		})
	}
}

func TestTrainingOptOutProxyTransport(t *testing.T) {
	req, err := http.NewRequest(http.MethodPatch, trainingOptOutURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	const expected = "https://account-proxy.example:8080"
	transport, err := newTrainingOptOutTransport(expected)
	if err != nil || transport.Proxy == nil || !transport.DisableKeepAlives || transport.Protocols.HTTP2() {
		t.Fatal("expected a bound, single-use transport")
	}
	proxyURL, err := transport.Proxy(req)
	if err != nil || proxyURL == nil || proxyURL.String() != expected {
		t.Fatal("configured proxy is not the transport's actual route")
	}
	if transport, err := newTrainingOptOutTransport("unsupported://proxy.example"); transport != nil || !errors.Is(err, ErrTrainingOptOutEgress) {
		t.Fatal("invalid proxy configuration must fail closed")
	}
	t.Setenv("HTTPS_PROXY", expected)
	if transport, err := newTrainingOptOutTransport(""); err != nil || transport.Proxy != nil {
		t.Fatal("an authorized direct route must not pick up an environment proxy")
	}
}

func TestTrainingOptOutAccountEgress(t *testing.T) {
	previous := GetResinConfig()
	SetResinConfig(nil)
	t.Cleanup(func() { SetResinConfig(previous); clearMaintenanceClients(t) })
	store := &auth.Store{}
	store.SetProxyPoolEnabled(true)
	account := &auth.Account{DBID: 17}
	if _, _, err := trainingOptOutEgress(store, account); !errors.Is(err, ErrTrainingOptOutEgress) {
		t.Fatal("unavailable mandatory proxy must not become direct")
	}
	const pin = "http://bound.example:8080"
	account.ProxyURL = pin
	if egress, route, err := trainingOptOutEgress(store, account); err != nil || route != pin || egress.URL != trainingOptOutURL {
		t.Fatal("did not preserve pinned egress")
	}
	SetResinConfig(&ResinConfig{BaseURL: "http://resin.example/token", PlatformName: "test"})
	egress, route, err := trainingOptOutEgress(store, account)
	const target = "http://resin.example/token/test/https/chatgpt.com/backend-api/settings/account_user_setting?feature=training_allowed&value=false"
	headers := make(http.Header)
	egress.ApplyHeaders(headers)
	if err != nil || route != "" || !egress.ViaResin() || egress.URL != target || headers.Get("X-Resin-Account") != "17" {
		t.Fatal("did not preserve account-specific Resin egress")
	}
}
