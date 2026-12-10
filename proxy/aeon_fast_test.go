package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestAeonFastHTTP(t *testing.T) {
	router, db, store, group, owner := newAeonMessagesTestRouter(t, 0)
	const forceKey = "sk-asb-fast-fixture"
	forcedOwner, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{
		Name: forceKey, Key: forceKey, AllowedGroupIDs: []int64{group},
		Limits: database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon, ForceFast: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	prewarms := make(map[string]string)
	var additions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		root := gjson.ParseBytes(raw)
		req := root.Get("request")
		thread := req.Get("threadId").String()
		switch root.Get("method").String() {
		case aeonMethodPrewarm:
			wire := req.Get("serviceTier").Raw
			mu.Lock()
			thread := fmt.Sprintf("fast-http-%d", len(prewarms)+1)
			prewarms[thread] = wire
			mu.Unlock()
			if wire == `{"string":"flex"}` || wire == `{"string":"ultrafast"}` {
				fmt.Fprintf(w, `{"thread":{"id":%q},"serviceTier":%s}`, thread, wire)
			} else {
				fmt.Fprintf(w, `{"thread":{"id":%q}}`, thread)
			}
		case aeonMethodAddMessage:
			wire := req.Get("serviceTier").Raw
			mu.Lock()
			prewarm, ok := prewarms[thread]
			additions = append(additions, wire)
			mu.Unlock()
			if !ok || prewarm != wire {
				t.Errorf("AddUserMessage tier %q does not match Prewarm %q on %s", wire, prewarm, thread)
			}
			if strings.Contains(req.Get("input.values.0.text.text").String(), "confirmed-default") {
				fmt.Fprintf(w, `{"turn":{"id":%q,"serviceTier":{"null":{}}}}`, thread)
			} else {
				fmt.Fprintf(w, `{"turn":{"id":%q}}`, thread)
			}
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			writeAeonFastCompleted(w, thread)
		default:
			t.Errorf("unexpected RPC: %s", root.Get("method").String())
			http.Error(w, "unexpected RPC", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	account := addAeonMessagesTestAccount(t, db, store, srv.URL, group, true, owner, forcedOwner)
	other := addAeonMessagesTestAccount(t, db, store, srv.URL, group, true, owner+1000)
	store.ApplyAccountForceFast(other.ID(), true) // never select this account for either key

	const responses = "/v1/responses"
	const chat = "/v1/chat/completions"
	const messages = "/v1/messages"
	const responseBody = `{"model":"gpt-6.2-sol","input":"test","store":false`
	const chatBody = `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"test"}]`
	const messagesBody = `{"model":"gpt-6.2-sol","max_tokens":32,"messages":[{"role":"user","content":"confirmed-default"}]`
	const messagesHeaderBody = `{"model":"gpt-6.2-sol","max_tokens":32,"messages":[{"role":"user","content":"test"}]`
	cases := []struct {
		name, path, body, header, forcedScope, requested, actual string
	}{
		{"ordinary", responses, responseBody, "", "", "", ""},
		{"explicit null beats alias and header", responses, responseBody + `,"service_tier":null,"serviceTier":"fast"`, "fast", "", "default", ""},
		{"unknown tier does not promote", responses, responseBody + `,"service_tier":"unknown"`, "fast", "", "", ""},
		{"priority alias is not confirmation", responses, responseBody + `,"service_tier":" PRIORITY "`, "", "", "fast", ""},
		{"Responses keeps flex", responses, responseBody + `,"service_tier":"flex"`, "", "", "flex", "flex"},
		{"Responses keeps ultrafast", responses, responseBody + `,"service_tier":"ultrafast"`, "", "", "ultrafast", "ultrafast"},
		{"Responses default wins over header", responses, responseBody + `,"service_tier":"default"`, "fast", "", "default", ""},
		{"key override", chat, chatBody + `,"service_tier":"flex"`, "", "key", "fast", ""},
		{"camel case wins and confirmation reaches SSE", chat, chatBody + `,"serviceTier":"flex","speed":"fast","stream":true`, "fast", "", "flex", "flex"},
		{"selected group override and upstream default", messages, messagesBody + `,"speed":"ultrafast"`, "", "group", "fast", "default"},
		{"header tier", messages, messagesHeaderBody, "ultrafast", "", "ultrafast", "ultrafast"},
		{"selected account overrides opt-out", responses, responseBody + `,"speed":"off"`, "", "account", "fast", ""},
	}
	type tierLog struct{ endpoint, requested, actual string }
	wantLogs := make(map[tierLog]int)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store.SetGroupForceFast(group, tc.forcedScope == "group")
			store.ApplyAccountForceFast(account.ID(), tc.forcedScope == "account")
			key := aeonMessagesTestKey
			if tc.forcedScope == "key" {
				key = forceKey
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body+"}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Anthropic-Version", "2023-06-01")
			req.Header.Set("X-Codex-Service-Tier", tc.header)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ASB tier answer") {
				t.Fatalf("%d: %s", rec.Code, rec.Body)
			}
			wantWire := ""
			if tc.requested != "" && tc.requested != "default" {
				wantWire = fmt.Sprintf(`{"string":%q}`, tc.requested)
			}
			mu.Lock()
			gotAdds := append([]string(nil), additions...)
			mu.Unlock()
			if len(gotAdds) != i+1 || gotAdds[i] != wantWire {
				t.Fatalf("AddUserMessage calls/tiers = %q, want call %d to send %q", gotAdds, i+1, wantWire)
			}
			if tc.path != messages {
				if tc.actual == "" && strings.Contains(rec.Body.String(), `"service_tier"`) || tc.actual != "" && !strings.Contains(rec.Body.String(), fmt.Sprintf(`"service_tier":%q`, tc.actual)) {
					t.Fatalf("downstream actual tier should be %q: %s", tc.actual, rec.Body)
				}
			}
			wantLogs[tierLog{tc.path, tc.requested, tc.actual}]++
		})
	}
	db.FlushUsageLogs()
	logs, err := db.ListRecentUsageLogs(t.Context(), 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range logs {
		if row.Channel != database.UpstreamChannelAeon || row.AccountID != account.ID() || row.StatusCode != http.StatusOK {
			t.Fatalf("unexpected usage row: %+v", row)
		}
		k := tierLog{row.Endpoint, row.RequestedServiceTier, row.ActualServiceTier}
		wantLogs[k]--
	}
	for k, extra := range wantLogs {
		if extra != 0 {
			t.Errorf("usage tier tuple %+v count differs by %d", k, extra)
		}
	}
}

func writeAeonFastCompleted(w io.Writer, turn string) {
	fmt.Fprintf(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":%q,"itemId":"item","delta":"ASB tier answer"}}}}}`+"\n", turn)
	fmt.Fprintf(w, `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":%q,"tokenUsage":{"last":{"inputTokens":5,"outputTokens":3}}}}}}}`+"\n", turn)
	fmt.Fprintf(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":%q}}}}}}`+"\n", turn)
}

type aeonFastRoundTripper func(*http.Request) (*http.Response, error)

func (f aeonFastRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAeonFastStandbyIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := &aeonSessionPool{replenish: make(map[string]bool)}
		cfg := newAeonTestAccount("http://asb.test").AeonConfig()
		var mu sync.Mutex
		prewarms := make(map[string]int)
		client := &http.Client{Transport: aeonFastRoundTripper(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			raw, _ := io.ReadAll(r.Body)
			root := gjson.ParseBytes(raw)
			if root.Get("method").String() != aeonMethodPrewarm {
				t.Errorf("unexpected RPC: %s", raw)
			}
			wire := root.Get("request.serviceTier")
			tier := wire.Get("string").String()
			mu.Lock()
			prewarms[tier]++
			id := fmt.Sprintf("%s-%d", tier, prewarms[tier])
			mu.Unlock()
			body := fmt.Sprintf(`{"thread":{"id":%q}}`, id)
			if tier == "fast" {
				body = fmt.Sprintf(`{"thread":{"id":%q},"serviceTier":{"string":"fast"}}`, id)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		cases := []struct {
			tier, id string
			prewarms int
		}{{"fast", "fast-1", 2}, {"", "-1", 2}, {"fast", "fast-2", 3}, {"", "-2", 3}}
		for _, tc := range cases {
			thread, err := pool.take(t.Context(), client, cfg, "model", tc.tier, nil)
			if err != nil || thread.id != tc.id || thread.confirmedTier != tc.tier {
				t.Errorf("take(%q) = %+v, %v; want %q, tier %q", tc.tier, thread, err, tc.id, tc.tier)
			}
			synctest.Wait() // wait for the async replenishment to register its thread
			mu.Lock()
			got := prewarms[tc.tier]
			mu.Unlock()
			if got != tc.prewarms {
				t.Errorf("after take(%q), Prewarm calls = %d, want %d", tc.tier, got, tc.prewarms)
			}
		}
	})
}

func TestAeonFastContinuations(t *testing.T) {
	var resumes, attaches, adds, replies atomic.Int32
	const thread = "tier-thread"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		root := gjson.ParseBytes(raw)
		req := root.Get("request")
		if root.Get("method").String() != aeonMethodPrewarm && req.Get("threadId").String() != thread {
			t.Errorf("continuation opened another thread: %s", raw)
		}
		switch root.Get("method").String() {
		case aeonMethodPrewarm:
			if req.Get("serviceTier").Raw != `{"string":"fast"}` {
				t.Errorf("Prewarm missing fast tier: %s", raw)
			}
			fmt.Fprintf(w, `{"thread":{"id":%q},"serviceTier":{"string":"fast"}}`, thread)
		case aeonMethodResume:
			resumes.Add(1)
			fmt.Fprintf(w, `{"thread":{"id":%q}}`, thread)
		case aeonMethodAddMessage:
			n := adds.Add(1)
			wanted := []string{`{"string":"fast"}`, `{"string":"fast"}`, `{"string":"flex"}`, `{"null":{}}`, `{"string":"fast"}`}
			if n > int32(len(wanted)) || req.Get("serviceTier").Raw != wanted[n-1] || req.Get("input.values.0.text.text").String() != fmt.Sprintf("ask%d", n) {
				t.Errorf("wrong tier/input or replayed message on AddUserMessage #%d: %s", n, raw)
			}
			if n == 3 {
				fmt.Fprintf(w, `{"turn":{"id":"turn-%d","serviceTier":{"string":"flex"}}}`, n)
			} else {
				fmt.Fprintf(w, `{"turn":{"id":"turn-%d"}}`, n)
			}
		case aeonMethodAttach:
			n := attaches.Add(1)
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			if n == 5 {
				fmt.Fprintln(w, `{"result":{"serverRequest":{"itemToolCall":{"id":{"string":"tier-call"},"params":{"turnId":"turn-5","tool":"lookup","arguments":{"x":1}}}}}}`)
			} else if n == 6 {
				writeAeonFastCompleted(w, "turn-5")
			} else {
				writeAeonFastCompleted(w, fmt.Sprintf("turn-%d", n))
			}
		case aeonMethodRespond:
			replies.Add(1)
			if req.Get("serviceTier").Exists() || req.Get("requestId").String() != "tier-call" {
				t.Errorf("tool reply tried to change the running turn: %s", raw)
			}
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected RPC: %s", raw)
			http.Error(w, "unexpected RPC", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	account := newAeonTestAccount(srv.URL)
	ctx := withAeonOwner(t.Context(), 581321)
	post := func(body string, status int, requested, actual string) gjson.Result {
		t.Helper()
		resp, err := ExecuteAeonResponsesRequest(ctx, account, []byte(body), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != status || resp.Header.Get(aeonRequestedTierHeader) != requested || gjson.GetBytes(raw, "service_tier").String() != actual {
			t.Fatalf("status=%d requested=%q, want status=%d requested=%q actual=%q; body=%s", resp.StatusCode, resp.Header.Get(aeonRequestedTierHeader), status, requested, actual, raw)
		}
		return gjson.ParseBytes(raw)
	}
	first := post(`{"input":"ask1","service_tier":"fast"}`, 200, "fast", "fast")
	second := post(fmt.Sprintf(`{"input":"ask2","previous_response_id":%q}`, first.Get("id").String()), 200, "fast", "")
	third := post(fmt.Sprintf(`{"input":"ask3","previous_response_id":%q,"service_tier":"flex"}`, second.Get("id").String()), 200, "flex", "flex")
	post(fmt.Sprintf(`{"input":"ask4","previous_response_id":%q,"service_tier":null,"store":false}`, third.Get("id").String()), 200, "default", "")
	park := post(`{"input":"ask5","service_tier":"fast","tools":[{"type":"function","name":"lookup"}]}`, 200, "fast", "fast")
	call := park.Get("output.0.call_id").String()
	if call == "" {
		t.Fatalf("no parked tool call: %s", park.Raw)
	}
	prefix := fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":"ok"}]`, park.Get("id").String(), call)
	post(prefix+`,"service_tier":"flex"}`, 400, "flex", "")
	if replies.Load() != 0 || attaches.Load() != 5 {
		t.Fatal("conflicting tier reached upstream before being rejected")
	}
	post(prefix+`}`, 200, "fast", "fast")
	post(prefix+`}`, 400, "", "")
	if adds.Load() != 5 || resumes.Load() != 0 || replies.Load() != 1 || attaches.Load() != 6 {
		t.Fatalf("continuation replayed or left its thread: add=%d resume=%d reply=%d attach=%d", adds.Load(), resumes.Load(), replies.Load(), attaches.Load())
	}
}
