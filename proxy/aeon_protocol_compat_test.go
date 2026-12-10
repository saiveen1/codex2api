package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func newAeonProtocolRequest(ctx context.Context, method, url, key, body string) *http.Request {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	return req
}

func TestAeonScopedCustomModelReasoningAndQuota(t *testing.T) {
	router, db, store, group, _ := newAeonMessagesTestRouter(t, 0)
	const owner, other = "sk-asb-model-allowed", "sk-asb-model-unscoped"
	limits := database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon, ChatCompletionsPolicy: database.ChatCompletionsPolicyAllow}
	ownerLimits := limits
	ownerLimits.ModelAllow = []string{"foo"}
	ownerLimits.ModelRequestLimits = []database.APIKeyModelRequestLimit{{Model: "foo", MaxRequests: 3}}
	ownerID, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{Key: owner, Name: owner, AllowedGroupIDs: []int64{group}, Limits: ownerLimits})
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{Key: other, Name: other, AllowedGroupIDs: []int64{group}, Limits: limits})
	if err != nil {
		t.Fatal(err)
	}
	store.SetAPIKeyAllowedGroups(ownerID, []int64{group})
	store.SetAPIKeyAllowedGroups(otherID, []int64{group})
	store.SetModelMapping(`{"foo":"gpt-6.2-sol","alias-for-foo":"foo"}`)
	var adds atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(body, "method").String() {
		case aeonMethodPrewarm:
			fmt.Fprint(w, `{"thread":{"id":"custom-model-thread"}}`)
		case aeonMethodAddMessage:
			n := adds.Add(1)
			request := gjson.GetBytes(body, "request")
			want := map[int32]string{1: "xhigh", 2: "ultra", 3: "medium"}[n]
			if request.Get("model").String() != "foo" || request.Get("effort").String() != want {
				t.Errorf("custom model or normalized effort lost on RPC %d: %s", n, request.Raw)
			}
			fmt.Fprint(w, `{"turn":{"id":"custom-turn"}}`)
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"custom-turn","itemId":"item","delta":"custom-ok"}}}}}`)
			fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"custom-turn"}}}}}}`)
		default:
			t.Errorf("unexpected ASB RPC: %s", body)
		}
	}))
	defer server.Close()
	addAccount := func(keyID int64, models []string) {
		// Missing candidates trigger asynchronous reconciliation; configure the
		// persisted scope as well as its in-memory snapshot.
		accountID, err := db.InsertAccountWithCredentials(t.Context(), "ASB scoped model", map[string]any{
			"access_token": "synthetic", "models": models, "allowed_api_key_ids": []int64{keyID}, database.AeonEnabledCredentialKey: true,
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetAccountGroups(t.Context(), accountID, []int64{group}); err != nil {
			t.Fatal(err)
		}
		account := &auth.Account{DBID: accountID, AccessToken: "synthetic", Models: models, GroupIDs: []int64{group}, Aeon: auth.AeonCredential{GRPCURL: server.URL, Enabled: true}}
		account.SetAllowedAPIKeyIDs([]int64{keyID})
		store.AddAccount(account)
	}
	addAccount(ownerID, []string{"foo"})
	addAccount(otherID, nil)

	request := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := newAeonProtocolRequest(t.Context(), method, "http://proxy.test"+path, key, body)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if res := request(http.MethodGet, "/v1/models", owner, ""); res.Code != http.StatusOK || gjson.Get(res.Body.String(), "data.#").Int() != 1 || gjson.Get(res.Body.String(), "data.0.id").String() != "foo" {
		t.Fatalf("explicit model catalog: %d %s", res.Code, res.Body)
	}
	if res := request(http.MethodGet, "/v1/models", other, ""); res.Code != http.StatusOK || gjson.Get(res.Body.String(), "data.#").Int() != 8 || strings.Contains(res.Body.String(), `"foo"`) {
		t.Fatalf("fallback catalog or account scope: %d %s", res.Code, res.Body)
	}
	const responses = `{"model":"foo","input":"hello","store":false,"reasoning":{"effort":"extra_high"},"tool_choice":"none","parallel_tool_calls":false}`
	const chat = `{"model":"foo","messages":[{"role":"user","content":"hello"}],"reasoning_effort":"ultra","tool_choice":"none","parallel_tool_calls":false}`
	const messages = `{"model":"foo","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"tool_choice":{"type":"none","disable_parallel_tool_use":true}}`
	for _, tc := range []struct{ path, body string }{{"/v1/responses", responses}, {"/v1/chat/completions", chat}, {"/v1/messages", messages}} {
		if res := request(http.MethodPost, tc.path, other, tc.body); res.Code != http.StatusServiceUnavailable || adds.Load() != 0 {
			t.Fatalf("%s selected an out-of-scope account: %d %s", tc.path, res.Code, res.Body)
		}
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", strings.Replace(responses, `"extra_high"`, `"not-an-effort"`, 1)},
		{"/v1/responses", strings.Replace(responses, `"effort":"extra_high"`, `"effort":"high","effort":"low"`, 1)},
		{"/v1/chat/completions", strings.Replace(chat, `"ultra"`, `true`, 1)},
		{"/v1/chat/completions", strings.Replace(chat, `"reasoning_effort":"ultra"`, `"reasoning":{"effort":"high"}`, 1)},
	} {
		if res := request(http.MethodPost, tc.path, owner, tc.body); res.Code != http.StatusBadRequest || adds.Load() != 0 {
			t.Fatalf("%s admitted unsupported reasoning: %d %s", tc.path, res.Code, res.Body)
		}
	}
	for _, tc := range []struct{ path, body string }{{"/v1/responses", responses}, {"/v1/chat/completions", chat}, {"/v1/messages", messages}} {
		if res := request(http.MethodPost, tc.path, owner, tc.body); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "custom-ok") {
			t.Fatalf("%s could not route visible model: %d %s", tc.path, res.Code, res.Body)
		}
	}
	if res := request(http.MethodPost, "/v1/responses", owner, responses); res.Code != http.StatusTooManyRequests || adds.Load() != 3 {
		t.Fatalf("Responses did not enforce the shared model quota: %d %s; adds=%d", res.Code, res.Body, adds.Load())
	}
}

func TestAeonProtocolsFlushTextBeforeUpstreamCompletion(t *testing.T) {
	for _, tc := range []struct{ path, body, delta, terminal string }{
		{"/v1/responses", `{"model":"gpt-6.2-sol","stream":true,"store":false,"input":"stream"}`, `"delta":"first-visible"`, `"type":"response.completed"`},
		{"/v1/chat/completions", `{"model":"gpt-6.2-sol","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"stream"}]}`, `"content":"first-visible"`, `"finish_reason":"stop"`},
		{"/v1/messages", `{"model":"gpt-6.2-sol","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"stream"}]}`, `"text":"first-visible"`, `"type":"message_stop"`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			router, db, store, group, _ := newAeonMessagesTestRouter(t, 0)
			previous := CurrentRuntimeSettings()
			settings := previous
			settings.ContinuousRetryPolicy = database.ContinuousRetryPolicy{Enabled: true, CatchAll: true}
			settings.StreamFlushPolicy = StreamFlushPolicyCoalesce
			ApplyRuntimeSettings(settings)
			t.Cleanup(func() { ApplyRuntimeSettings(previous) })
			finish := make(chan struct{})
			var adds, attaches atomic.Int32
			late := make(chan struct{})
			var wireUA atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch gjson.GetBytes(body, "method").String() {
				case aeonMethodPrewarm:
					fmt.Fprint(w, `{"thread":{"id":"incremental-thread"}}`)
				case aeonMethodAddMessage:
					adds.Add(1)
					fmt.Fprint(w, `{"turn":{"id":"incremental-turn"}}`)
				case aeonMethodAttach:
					attaches.Add(1)
					wireUA.Store(r.UserAgent())
					w.Header().Set("Content-Type", "application/x-ndjson")
					w.(http.Flusher).Flush()
					fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"incremental-turn","itemId":"text","delta":"first-visible"}}}}}`)
					w.(http.Flusher).Flush()
					select {
					case <-finish:
					case <-r.Context().Done():
						return
					}
					fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"incremental-turn","serviceTier":{"string":"fast"}}}}}}}`)
					w.(http.Flusher).Flush()
					select {
					case <-late:
					case <-r.Context().Done():
						return
					}
					for i := 0; i < 2; i++ {
						fmt.Fprintln(w, `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":"incremental-turn","tokenUsage":{"last":{"inputTokens":11,"outputTokens":2,"totalTokens":13}}}}}}}`)
					}
				default:
					t.Errorf("unexpected ASB RPC: %s", body)
				}
			}))
			defer upstream.Close()
			addAeonMessagesTestAccount(t, db, store, upstream.URL, group, true)
			const key = "sk-asb-incremental"
			keyID, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{Key: key, Name: key, AllowedGroupIDs: []int64{group}, Limits: database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon, ChatCompletionsPolicy: database.ChatCompletionsPolicyAllow}})
			if err != nil {
				t.Fatal(err)
			}
			store.SetAPIKeyAllowedGroups(keyID, []int64{group})
			downstream := httptest.NewServer(router)
			defer downstream.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resp, err := downstream.Client().Do(newAeonProtocolRequest(ctx, http.MethodPost, downstream.URL+tc.path, key, tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var delta, terminal int
			var stream strings.Builder
			err = ReadSSEStreamWithEvent(resp.Body, func(_ string, data []byte) bool {
				frame := string(data)
				stream.WriteString(frame)
				if strings.Contains(frame, tc.delta) {
					delta++
					if delta == 1 {
						close(finish) // Upstream cannot finish until the client sees real text.
					}
				}
				if strings.Contains(frame, tc.terminal) {
					terminal++
					if terminal == 1 {
						close(late)
					}
				}
				return true
			})
			if err == nil {
				_, err = io.Copy(io.Discard, resp.Body)
			}
			if err != nil || resp.StatusCode != http.StatusOK || delta != 1 || terminal != 1 || adds.Load() != 1 || attaches.Load() != 1 {
				t.Fatalf("status=%d read=%v deltas=%d terminals=%d adds=%d attaches=%d stream=%s", resp.StatusCode, err, delta, terminal, adds.Load(), attaches.Load(), stream.String())
			}
			db.DrainBackgroundTasks(2 * time.Second)
			db.FlushUsageLogs()
			logs, err := db.ListRecentUsageLogs(t.Context(), 10)
			if err != nil || len(logs) != 1 || logs[0].TotalTokens != 13 || logs[0].ActualServiceTier != "fast" || gjson.Get(logs[0].DiagnosticContext, "asb_usage_state").String() != "reconciled" || logs[0].UpstreamUserAgent == "" || logs[0].UpstreamUserAgent != wireUA.Load() {
				t.Fatalf("missing terminal usage/tier in log: %+v (%v)", logs, err)
			}
		})
	}
}
