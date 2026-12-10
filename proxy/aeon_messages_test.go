package proxy

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const aeonMessagesTestKey = "sk-asb-messages-owner"
const aeonMessagesOtherKey = "sk-asb-messages-other"

func newAeonMessagesTestRouter(t *testing.T, maxModelRequests int64) (*gin.Engine, *database.DB, *auth.Store, int64, int64) {
	t.Helper()
	db := newTestModelRegistryDB(t)
	store := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2, MaxRetries: 3, MaxRateLimitRetries: 3})
	t.Cleanup(store.Stop)
	group, err := db.CreateAccountGroup(t.Context(), "messages-scope", "", "", 0, 0, sql.NullInt64{})
	if err != nil {
		t.Fatal(err)
	}
	var owner int64
	limits := database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon, ModelAllow: []string{"gpt-6.2-sol"}}
	if maxModelRequests > 0 {
		limits.ModelRequestLimits = []database.APIKeyModelRequestLimit{{Model: "gpt-6.2-sol", MaxRequests: maxModelRequests}}
	}
	for _, key := range []string{aeonMessagesTestKey, aeonMessagesOtherKey} {
		id, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{
			Name: key, Key: key, AllowedGroupIDs: []int64{group}, Limits: limits,
		})
		if err != nil {
			t.Fatal(err)
		}
		if key == aeonMessagesTestKey {
			owner = id
		}
	}
	router := gin.New()
	NewHandler(store, db, nil, nil).RegisterRoutes(router)
	return router, db, store, group, owner
}

func addAeonMessagesTestAccount(t *testing.T, db *database.DB, store *auth.Store, endpoint string, group int64, enabled bool, allowedKeys ...int64) *auth.Account {
	t.Helper()
	id, err := db.InsertAccountWithCredentials(t.Context(), "messages fixture", map[string]any{
		"access_token": "synthetic", database.AeonEnabledCredentialKey: enabled,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	account := &auth.Account{
		DBID: id, AccessToken: "synthetic", AccountID: fmt.Sprintf("messages-%d", id), GroupIDs: []int64{group},
		Aeon: auth.AeonCredential{GRPCURL: endpoint, Enabled: enabled},
	}
	account.SetAllowedAPIKeyIDs(allowedKeys)
	store.AddAccount(account)
	return account
}

func postAeonMessagesTest(router *gin.Engine, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-api-key", key)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestAeonMessagesTextImageAndUsage(t *testing.T) {
	router, db, store, group, owner := newAeonMessagesTestRouter(t, 0)
	var adds, unwanted atomic.Int32
	imageData := base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 255))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(body, "method").String() {
		case aeonMethodPrewarm:
			fmt.Fprint(w, `{"thread":{"id":"messages-text-thread"}}`)
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"text-turn","itemId":"text","delta":"ASB answer"}}}}}`)
			fmt.Fprintln(w, `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":"text-turn","tokenUsage":{"last":{"inputTokens":13,"outputTokens":3,"cachedInputTokens":2}}}}}}}`)
			fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"text-turn"}}}}}}`)
		case aeonMethodAddMessage:
			n := adds.Add(1)
			values := gjson.GetBytes(body, "request.input.values")
			if gjson.GetBytes(body, "request.model").String() != "gpt-6.2-sol" || !strings.Contains(values.Get("0.text.text").String(), "explain") || !strings.Contains(values.Get("0.text.text").String(), "first") {
				t.Errorf("bad ASB text or model: %s", body)
			}
			if n == 2 && (values.Get("1.image.image.url").String() != "data:image/png;base64,"+imageData || values.Get("2.text.text").String() != "last") {
				t.Errorf("mixed text/image order was not preserved: %s", values.Raw)
			}
			fmt.Fprint(w, `{"turn":{"id":"text-turn"}}`)
		default:
			t.Errorf("unexpected ASB RPC: %s", body)
		}
	}))
	defer server.Close()
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unwanted.Add(1)
		http.Error(w, "unexpected account or file fetch", http.StatusBadGateway)
	}))
	defer forbidden.Close()
	addAeonMessagesTestAccount(t, db, store, forbidden.URL, group, false)
	addAeonMessagesTestAccount(t, db, store, forbidden.URL, group+1, true)
	addAeonMessagesTestAccount(t, db, store, forbidden.URL, group, true, owner+1000)
	account := addAeonMessagesTestAccount(t, db, store, server.URL, group, true, owner)

	plain := `{"model":"gpt-6.2-sol","max_tokens":256,"system":"explain","messages":[{"role":"user","content":"first"}]}`
	if r := postAeonMessagesTest(router, "invalid-key", plain); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized request: %d %s", r.Code, r.Body)
	}
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, strings.Replace(plain, "gpt-6.2-sol", "gpt-6.1-terra", 1)); r.Code != http.StatusForbidden {
		t.Fatalf("model limit: %d %s", r.Code, r.Body)
	}
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, plain); r.Code != http.StatusOK || gjson.Get(r.Body.String(), "content.0.text").String() != "ASB answer" || gjson.Get(r.Body.String(), "usage.output_tokens").Int() != 3 {
		t.Fatalf("nonstream: %d %s", r.Code, r.Body)
	}
	mixed := fmt.Sprintf(`{"model":"gpt-6.2-sol","max_tokens":256,"stream":true,"system":"explain","messages":[{"role":"user","content":[{"type":"text","text":"first"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}},{"type":"text","text":"last"}]}]}`, imageData)
	r := postAeonMessagesTest(router, aeonMessagesTestKey, mixed)
	if r.Code != http.StatusOK || !strings.Contains(r.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(r.Body.String(), `"text":"ASB answer"`) || !strings.Contains(r.Body.String(), "event: message_stop") {
		t.Fatalf("stream: %d %s", r.Code, r.Body)
	}

	for _, block := range []string{
		fmt.Sprintf(`{"type":"image","source":{"type":"url","url":%q}}`, forbidden.URL),
		fmt.Sprintf(`{"type":"document","source":{"type":"url","url":%q}}`, forbidden.URL),
		`{"type":"image","source":{"type":"file","file_id":"file_1"}}`,
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"no-image"}}`,
	} {
		bad := `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":[{"type":"text","text":"first"},` + block + `]}]}`
		if r := postAeonMessagesTest(router, aeonMessagesTestKey, bad); r.Code != http.StatusBadRequest || gjson.Get(r.Body.String(), "type").String() != "error" {
			t.Fatalf("unsupported attachment: %d %s", r.Code, r.Body)
		}
	}
	hosted := strings.Replace(plain, `"messages":`, `"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":`, 1)
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, hosted); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "client tools") {
		t.Fatalf("hosted tool: %d %s", r.Code, r.Body)
	}
	if adds.Load() != 2 || unwanted.Load() != 0 {
		t.Fatalf("wrong dispatch: adds=%d other/fetch=%d", adds.Load(), unwanted.Load())
	}
	db.FlushUsageLogs()
	logs, err := db.ListRecentUsageLogs(t.Context(), 30)
	if err != nil {
		t.Fatal(err)
	}
	var successes int
	for _, row := range logs {
		if row.StatusCode != http.StatusOK {
			continue
		}
		successes++
		if row.AccountID != account.ID() || row.APIKeyID != owner || row.Channel != database.UpstreamChannelAeon || row.Endpoint != "/v1/messages" || row.InboundEndpoint != "/v1/messages" || row.UpstreamEndpoint != server.URL || row.TotalTokens != 16 {
			t.Errorf("wrong accounting: %+v", row)
		}
	}
	if successes != 2 {
		t.Fatalf("success log count = %d, want 2", successes)
	}
}

func TestAeonMessagesToolContinuation(t *testing.T) {
	for _, intro := range []string{"", "Checking now"} {
		t.Run(fmt.Sprintf("assistantText=%t", intro != ""), func(t *testing.T) {
			testAeonMessagesToolContinuation(t, intro)
		})
	}
}

func testAeonMessagesToolContinuation(t *testing.T, intro string) {
	t.Helper()
	router, db, store, group, owner := newAeonMessagesTestRouter(t, 0)
	var adds, answers, attaches, otherAccountRPCs atomic.Int32
	answered := make(chan struct{})
	imageData := base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 127))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request := gjson.GetBytes(body, "request")
		switch gjson.GetBytes(body, "method").String() {
		case aeonMethodPrewarm:
			if request.Get("dynamicTools.values.0.function.name").String() != "Read" {
				t.Errorf("missing client tool: %s", body)
			}
			fmt.Fprint(w, `{"thread":{"id":"messages-tool-thread"}}`)
		case aeonMethodAttach:
			if request.Get("threadId").String() != "messages-tool-thread" {
				t.Errorf("wrong original thread: %s", body)
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			if attaches.Add(1) == 1 {
				if intro != "" {
					fmt.Fprintf(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"turn-x","itemId":"intro","delta":%q}}}}}`+"\n", intro)
				}
				fmt.Fprintln(w, `{"result":{"serverRequest":{"itemToolCall":{"id":{"string":"request-x"},"params":{"turnId":"turn-x","tool":"Read","arguments":{"file_path":"/x","pages":""}}}}}}`)
				return
			}
			select {
			case <-answered:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"turn-x","itemId":"result","delta":"finished"}}}}}`)
			fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn-x"}}}}}}`)
		case aeonMethodAddMessage:
			adds.Add(1)
			fmt.Fprint(w, `{"turn":{"id":"turn-x"}}`)
		case aeonMethodRespond:
			values := request.Get("result.dynamicToolCallResponse.contentItems.values")
			if request.Get("threadId").String() != "messages-tool-thread" || request.Get("requestId").String() != "request-x" || request.Get("result.dynamicToolCallResponse.success").Type != gjson.False || values.Get("0.inputText.text").String() != "client-result" || values.Get("1.inputImage.imageUrl").String() != "data:image/png;base64,"+imageData {
				t.Errorf("bad same-turn tool answer: %s", body)
			}
			fmt.Fprint(w, `{}`)
			if answers.Add(1) == 1 {
				close(answered)
			}
		default:
			t.Errorf("unexpected ASB RPC: %s", body)
		}
	}))
	defer server.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherAccountRPCs.Add(1)
		http.Error(w, "wrong continuation account", http.StatusBadGateway)
	}))
	defer other.Close()
	addAeonMessagesTestAccount(t, db, store, server.URL, group, true)

	const prefix = `{"model":"gpt-6.2-sol","system":"Use the lookup tool","max_tokens":256,"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"look it up"}`
	first := postAeonMessagesTest(router, aeonMessagesTestKey, prefix+`]}`)
	content := gjson.Get(first.Body.String(), "content")
	if content.Get("0.text").Str != intro {
		t.Fatalf("missing assistant text before tool use: %s", first.Body)
	}
	blocks := content.Array()
	if len(blocks) == 0 {
		t.Fatalf("missing content: %s", first.Body)
	}
	call := blocks[len(blocks)-1]
	if first.Code != http.StatusOK || gjson.Get(first.Body.String(), "stop_reason").String() != "tool_use" || call.Get("type").String() != "tool_use" || call.Get("name").String() != "Read" || call.Get("input.file_path").Str != "/x" || call.Get("input.pages").Raw != `""` || !strings.HasPrefix(call.Get("id").String(), "call_aeon_") {
		t.Fatalf("expected an Anthropic tool_use: %d %s", first.Code, first.Body)
	}
	addAeonMessagesTestAccount(t, db, store, other.URL, group, true)
	follow := prefix + `,{"role":"assistant","content":` + content.Raw + `},{"role":"user","content":[` + fmt.Sprintf(`{"type":"tool_result","tool_use_id":%q,"is_error":true,"content":[{"type":"text","text":"client-result"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}`, call.Get("id").String(), imageData) + `]}],"stream":true}`
	if r := postAeonMessagesTest(router, aeonMessagesOtherKey, follow); r.Code != http.StatusBadRequest || answers.Load() != 0 {
		t.Fatalf("tool reply crossed key boundary: %d %s", r.Code, r.Body)
	}
	changes := [][2]string{
		{"Use the lookup tool", "Use different instructions"},
		{`"role":"assistant","content":[`, `"role":"assistant","content":[{"type":"text","text":"Summary"},`},
		{`"file_path":"/x"`, `"file_path":"/y"`},
	}
	if intro != "" {
		changes = append(changes, [2]string{intro, "Checking later"}, [2]string{blocks[0].Raw + ",", blocks[0].Raw + `]},{"role":"assistant","content":[`})
	}
	for _, change := range changes {
		changed := strings.Replace(follow, change[0], change[1], 1)
		if changed == follow {
			t.Fatalf("fixture lacks %q", change[0])
		}
		if r := postAeonMessagesTest(router, aeonMessagesTestKey, changed); r.Code != http.StatusBadRequest || answers.Load() != 0 {
			t.Fatalf("changed replay %q: %d %s", change[0], r.Code, r.Body)
		}
	}
	bare := `{"model":"gpt-6.2-sol","messages":[` + gjson.Get(follow, "messages.2").Raw + `]}`
	body, err := prepareAeonMessages([]byte(bare), "gpt-6.2-sol")
	if err != nil {
		t.Fatal(err)
	}
	if account, err := aeonContinuationAccount(owner, body); err != nil || account == 0 {
		t.Fatalf("bare result did not resolve the parked turn: account=%d err=%v", account, err)
	}
	for _, system := range []string{"Use the lookup tool", "Changed policy"} {
		withPolicy := strings.Replace(bare, `"messages":`, `"system":"`+system+`","messages":`, 1)
		body, err := prepareAeonMessages([]byte(withPolicy), "gpt-6.2-sol")
		if err != nil {
			t.Fatal(err)
		}
		_, err = aeonContinuationAccount(owner, body)
		if (err == nil) != (system == "Use the lookup tool") {
			t.Fatalf("bare result with system %q: %v", system, err)
		}
	}
	mixed := strings.Replace(follow, `]}],"stream":true}`, `,{"type":"text","text":"new prompt"}]}],"stream":true}`, 1)
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, mixed); r.Code != http.StatusBadRequest || answers.Load() != 0 {
		t.Fatalf("mixed continuation silently dropped user content: %d %s", r.Code, r.Body)
	}
	badFlag := strings.Replace(follow, `"is_error":true`, `"is_error":"true"`, 1)
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, badFlag); r.Code != http.StatusBadRequest || answers.Load() != 0 {
		t.Fatalf("non-boolean tool error flag was accepted: %d %s", r.Code, r.Body)
	}
	disabled := strings.Replace(follow, `"tools":[{"name":"Read","input_schema":{"type":"object"}}]`, `"tool_choice":{"type":"none","disable_parallel_tool_use":true}`, 1)
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, disabled); r.Code != http.StatusBadRequest || answers.Load() != 0 {
		t.Fatalf("inherited client tools silently ignored tool controls: %d %s", r.Code, r.Body)
	}
	if intro == "" {
		follow = strings.Replace(follow, `{"role":"assistant","content":[`, `{"role":"assistant","content":"Summary"},{"role":"assistant","content":[`, 1)
	}
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, follow); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"text":"finished"`) || !strings.Contains(r.Body.String(), "event: message_stop") {
		t.Fatalf("failed tool continuation: %d %s", r.Code, r.Body)
	}
	if r := postAeonMessagesTest(router, aeonMessagesTestKey, follow); r.Code != http.StatusBadRequest {
		t.Fatalf("parked turn was reusable: %d %s", r.Code, r.Body)
	}
	if adds.Load() != 1 || answers.Load() != 1 || attaches.Load() != 2 || otherAccountRPCs.Load() != 0 {
		t.Fatalf("duplicated or misrouted tool reply: adds=%d answers=%d attaches=%d other=%d", adds.Load(), answers.Load(), attaches.Load(), otherAccountRPCs.Load())
	}
}

func TestAeonMessagesFailureDoesNotRetryOrCooldown(t *testing.T) {
	router, db, store, group, _ := newAeonMessagesTestRouter(t, 1)
	var allRPCs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allRPCs.Add(1)
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "method").String() != aeonMethodPrewarm {
			t.Errorf("wrong executor: %s", body)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"busy ASB fixture"}}`)
	}))
	defer server.Close()
	first := addAeonMessagesTestAccount(t, db, store, server.URL, group, true)
	second := addAeonMessagesTestAccount(t, db, store, server.URL, group, true)
	const body = `{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	r := postAeonMessagesTest(router, aeonMessagesTestKey, body)
	if r.Code != http.StatusTooManyRequests || gjson.Get(r.Body.String(), "error.type").String() != "rate_limit_error" || allRPCs.Load() != 1 {
		t.Fatalf("ASB error was retried or changed: %d %s, RPCs=%d", r.Code, r.Body, allRPCs.Load())
	}
	if first.HasActiveCooldown() || second.HasActiveCooldown() {
		t.Fatal("ASB failure cooled a shared Codex account")
	}
	r = postAeonMessagesTest(router, aeonMessagesTestKey, body)
	if r.Code != http.StatusTooManyRequests || !strings.Contains(r.Body.String(), "weekly model request limit") || allRPCs.Load() != 1 {
		t.Fatalf("weekly request limit did not prevent another ASB attempt: %d %s, RPCs=%d", r.Code, r.Body, allRPCs.Load())
	}
}
