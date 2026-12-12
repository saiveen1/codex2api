package proxy

// Aeon 通道的闭环测试：用 httptest 起一个假的 ASB 服务端，
// 按真实信封格式回 Prewarm / Attach / AddUserMessage，
// 验证 ExecuteAeonResponsesRequest 能把一次请求跑成标准 Responses SSE。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

// fakeASBServer 模拟 codex-cloud-backend 的 /grpc 单端点。
func fakeASBServer(t *testing.T, reply string, afterFirstDelta ...func(context.Context)) (*httptest.Server, *int32) {
	t.Helper()
	var addCalls int32
	admitted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		method := gjson.GetBytes(raw, "method").String()

		// 校验身份头，少一个就 401——和上游行为一致。
		if r.Header.Get("Authorization") == "" ||
			r.Header.Get("X-OpenAI-Product-Sku") != auth.AeonProductSKU ||
			r.Header.Get("originator") != auth.AeonOriginator {
			http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if r.Header.Get("ChatGPT-Account-Id") == "" {
			http.Error(w, `{"message":"missing account id"}`, http.StatusUnauthorized)
			return
		}

		switch method {
		case aeonMethodPrewarm:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"thread":{"id":"thr_test_1"}}`))

		case aeonMethodAttach:
			// 长连接 NDJSON：先给响应头，再逐行推事件。
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			select {
			case <-admitted:
			case <-r.Context().Done():
				return
			}
			lines := []string{
				`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"stale_turn","delta":"must not leak"}}}}}`,
				`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"stale_turn","status":"TURN_STATUS_COMPLETED"}}}}}}`,
				`{"result":{"notification":{"turnStarted":{"params":{"turn":{"id":"turn_1"}}}}}}`,
				`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"delta":"你好","itemId":"i1"}}}}}`,
				`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"delta":"，大肥鱼","itemId":"i1"}}}}}`,
				`{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"tokenUsage":{"last":{"inputTokens":11,"cachedInputTokens":3,"outputTokens":7,"reasoningOutputTokens":2,"totalTokens":18}}}}}}}`,
				`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1","status":"TURN_STATUS_COMPLETED","durationMs":42}}}}}}`,
			}
			if reply != "" {
				lines = append(lines[:3], strings.Split(reply, "\n")...)
			}
			for _, line := range lines {
				_, _ = w.Write([]byte(line + "\n"))
				flusher.Flush()
				if len(afterFirstDelta) != 0 && strings.Contains(line, `"delta":"你好"`) {
					afterFirstDelta[0](r.Context())
				}
			}

		case aeonMethodAddMessage:
			atomic.AddInt32(&addCalls, 1)
			if got := gjson.GetBytes(raw, "request.summary.string").String(); got != "REASONING_SUMMARY_STRING_AUTO" {
				t.Errorf("unexpected summary sent to AddUserMessage: %q", got)
			}
			if _, err := uuid.Parse(gjson.GetBytes(raw, "request.clientUserMessageId").String()); err != nil || gjson.GetBytes(raw, "request.effort").String() != "medium" {
				t.Error("AddUserMessage must include a message UUID and default effort")
			}
			if got := gjson.GetBytes(raw, "request.mode").Int(); got != aeonAddUserMessageStartIfIdle {
				t.Errorf("AddUserMessage mode = %d, want %d", got, aeonAddUserMessageStartIfIdle)
			}
			switch gjson.GetBytes(raw, "request.input.values.0.text.text").String() {
			case "":
				t.Errorf("AddUserMessage 未带上 input 文本")
			case "asb-numeric-admission-fixture":
				_, _ = io.WriteString(w, `{"admissionOutcome":1}`)
				return
			case "asb-rate-limit-fixture":
				http.Error(w, `{"message":"ASB rate limited"}`, http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"admissionOutcome":"ADD_USER_MESSAGE_ADMISSION_OUTCOME_STARTED"}`))
			select {
			case admitted <- struct{}{}:
			case <-r.Context().Done():
			}

		default:
			t.Errorf("unexpected ASB method: %s", method)
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &addCalls
}

func newAeonTestAccount(grpcURL string) *auth.Account {
	return &auth.Account{
		DBID:         901,
		UpstreamType: auth.UpstreamAeon,
		AccessToken:  "test-access-token",
		Models:       nil,
		Aeon: auth.AeonCredential{
			GRPCURL:   grpcURL,
			AccountID: "acct-test-1",
		},
	}
}

func TestAeonResponsesRequestEndToEnd(t *testing.T) {
	srv, _ := fakeASBServer(t, "")
	acc := newAeonTestAccount(srv.URL)

	// 清空 standby 池，保证走 Prewarm 现开路径
	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.replenish = map[string]bool{}
	globalAeonPool.mu.Unlock()

	body := []byte(`{
		"model": "gpt-6.2-sol",
		"stream": true,
		"instructions": "你是大肥鱼",
		"input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"说说原理"}]}]
	}`)

	resp, err := ExecuteAeonResponsesRequest(context.Background(), acc, body, "", nil)
	if err != nil {
		t.Fatalf("ExecuteAeonResponsesRequest 返回错误: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if tid := resp.Header.Get("X-Aeon-Thread-Id"); tid != "thr_test_1" {
		t.Fatalf("X-Aeon-Thread-Id = %q, want thr_test_1", tid)
	}

	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("读取响应体失败: %v", readErr)
	}
	sse := string(raw)
	if got := strings.Count(sse, "event: response.output_text.delta"); got != 2 {
		t.Fatalf("SSE delta count = %d, want 2: %s", got, sse)
	}

	// 关键帧必须在
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		`"delta":"你好"`,
		`"delta":"，大肥鱼"`,
		`"text":"你好，大肥鱼"`,
		"event: response.completed",
		`"input_tokens":11`,
		`"cached_tokens":3`,
		`"reasoning_tokens":2`,
		"data: [DONE]",
	} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE 缺少 %q\n实际:\n%s", want, sse)
		}
	}
}

func TestAeonPromptFromResponsesFlattens(t *testing.T) {
	model, prompt, stream := aeonPromptFromResponses([]byte(`{
		"model":"gpt-6.1-terra","stream":false,
		"instructions":"系统提示",
		"input":[
			{"type":"message","role":"user","content":"第一句"},
			{"type":"function_call_output","output":"工具结果"}
		]
	}`))
	if model != "gpt-6.1-terra" {
		t.Fatalf("model = %q", model)
	}
	if stream {
		t.Fatal("stream 应为 false")
	}
	for _, want := range []string{"系统提示", "第一句", "[tool result]", "工具结果"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt 缺少 %q，实际: %q", want, prompt)
		}
	}
}

func TestAeonRejectsEmptyPrompt(t *testing.T) {
	srv, _ := fakeASBServer(t, "")
	acc := newAeonTestAccount(srv.URL)

	resp, err := ExecuteAeonResponsesRequest(context.Background(), acc, []byte(`{"model":"gpt-6.2-sol","stream":false,"input":[]}`), "", nil)
	if err != nil {
		t.Fatalf("不应返回 transport 错误: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("空输入状态码 = %d, want 400", resp.StatusCode)
	}
}

func TestAeonSurfacesUnauthorized(t *testing.T) {
	srv, _ := fakeASBServer(t, "")
	acc := newAeonTestAccount(srv.URL)
	// 剥掉 account_id，模拟上游拒绝
	acc.Aeon.AccountID = ""
	acc.AccessToken = ""

	resp, err := ExecuteAeonResponsesRequest(context.Background(), acc, []byte(`{"input":"hi"}`), "", nil)
	if err == nil {
		// 没有 access_token 应该直接回落 CtrlNoAvailableAccount
		if resp != nil {
			t.Fatalf("无凭据时不应返回响应")
		}
	}
}

func TestAeonReusesExistingCodexAccountCredentials(t *testing.T) {
	srv, _ := fakeASBServer(t, "")
	// The endpoint override is test-only; routing does not depend on it.
	acc := &auth.Account{
		DBID:        902,
		AccessToken: "codex-access-token",
		AccountID:   "acct-codex-9",
		Aeon:        auth.AeonCredential{GRPCURL: srv.URL, Enabled: true},
	}

	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.mu.Unlock()

	if acc.IsRelayStyle() || !acc.CanUseAeon() {
		t.Fatal("Codex OAuth should remain native and be eligible for ASB")
	}
	resp, err := ExecuteAeonResponsesRequest(context.Background(), acc,
		[]byte(`{"model":"gpt-6.2-sol","stream":false,"input":"hi"}`), "", nil)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "你好，大肥鱼") {
		t.Fatalf("未拿到上游结果: %s", raw)
	}

	// 反过来：Grok 账号不能被当成 Aeon，防止串凭据。
	grok := &auth.Account{UpstreamType: auth.UpstreamGrok, AccessToken: "x"}
	if grok.IsAeon() {
		t.Fatal("专用通道账号不应被当作 Aeon")
	}
}

func TestAeonNonStreamJSONShape(t *testing.T) {
	srv, _ := fakeASBServer(t, "")
	acc := newAeonTestAccount(srv.URL)

	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.mu.Unlock()

	resp, err := ExecuteAeonResponsesRequest(context.Background(), acc,
		[]byte(`{"model":"gpt-6.2-sol","stream":false,"input":"你好"}`), "", nil)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	if unmarshalErr := json.Unmarshal(raw, &parsed); unmarshalErr != nil {
		t.Fatalf("非流式响应不是合法 JSON: %v\n%s", unmarshalErr, string(raw))
	}
	if parsed["object"] != "response" {
		t.Fatalf("object = %v", parsed["object"])
	}
	output := parsed["output"].([]any)
	msg := output[0].(map[string]any)
	content := msg["content"].([]any)
	text := content[0].(map[string]any)["text"]
	if text != "你好，大肥鱼" {
		t.Fatalf("text = %v", text)
	}
}

// TestAeonChannelIsolation 确认新通道不会抢走其他专用通道的账号。
func TestAeonChannelIsolation(t *testing.T) {
	base := func(upstream string) *auth.Account {
		return &auth.Account{UpstreamType: upstream, AccessToken: "tk", APIKey: "sk"}
	}
	for _, upstream := range []string{auth.UpstreamGrok, auth.UpstreamKiro, auth.UpstreamClaude, auth.UpstreamAntigravity, auth.UpstreamOpenCode} {
		if base(upstream).CanUseAeon() {
			t.Fatalf("%s 账号不应被当成 Aeon", upstream)
		}
	}
	// 只靠 refresh_token 的 Codex 账号没 AT，也不应该被当可用。
	if (&auth.Account{UpstreamType: auth.UpstreamOpenAIResponses, RefreshToken: "rt"}).IsAeon() {
		t.Fatal("没有 access_token 的账号不应被视为可用")
	}
	if base("").IsAeon() {
		t.Fatal("没有显式配置的 Codex 账号不应被改写通道")
	}
	oauth := &auth.Account{AccessToken: "tk"}
	if oauth.IsAeon() || oauth.CanUseAeon() {
		t.Fatal("ordinary OAuth must not be eligible for ASB by default")
	}
	oauth.Aeon.Enabled = true
	if oauth.IsAeon() || !oauth.CanUseAeon() || oauth.IsRelayStyle() {
		t.Fatal("opting in to ASB must not change normal Codex routing")
	}
	if (&auth.Account{UpstreamType: auth.UpstreamOpenAIResponses, AccessToken: "tk", BaseURL: "https://api.openai.com", APIKey: "sk"}).IsAeon() {
		t.Fatal("OpenAI Responses 中转账号不应被改写成私有协议")
	}
}

func TestAeonReadsFinalTextWithoutDeltas(t *testing.T) {
	srv, _ := fakeASBServer(t, `{"result":{"notification":{"itemCompleted":{"params":{"turnId":"turn_1","item":{"agentMessage":{"id":"final","text":"final text"}}}}}}}`+"\n"+`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1","status":"TURN_STATUS_COMPLETED"}}}}}}`)
	resp, err := ExecuteAeonResponsesRequest(t.Context(), newAeonTestAccount(srv.URL), []byte(`{"model":"gpt-6.2-sol","input":"ping"}`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || gjson.GetBytes(body, "output.0.content.0.text").String() != "final text" || gjson.GetBytes(body, "usage").Exists() {
		t.Fatalf("expected final text; status=%d body=%s err=%v", resp.StatusCode, body, err)
	}
}

func TestAeonReconcilesSnapshotAndLateUsage(t *testing.T) {
	srv, _ := fakeASBServer(t, strings.Join([]string{
		`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"turn_1","itemId":"final","delta":"A"}}}}}`,
		`{"result":{"notification":{"itemCompleted":{"params":{"turnId":"turn_1","item":{"agentMessage":{"id":"final","text":"AB"}}}}}}}`,
		`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1","status":"TURN_STATUS_COMPLETED"}}}}}}`,
		`{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":"stale_turn","tokenUsage":{"last":{"inputTokens":99}}}}}}}`,
		`{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":"turn_1","tokenUsage":{"last":{"inputTokens":3,"outputTokens":2}}}}}}}`,
	}, "\n"))
	resp, err := ExecuteAeonResponsesRequest(t.Context(), newAeonTestAccount(srv.URL), []byte(`{"model":"gpt-6.2-sol","input":"ping"}`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || gjson.GetBytes(body, "output.0.content.0.text").String() != "AB" || gjson.GetBytes(body, "usage.total_tokens").Int() != 5 {
		t.Fatalf("expected reconciled text and late usage; status=%d body=%s err=%v", resp.StatusCode, body, err)
	}
}

func TestAeonFirstTextNotifiesBeforeTurnCompleted(t *testing.T) {
	firstText := make(chan struct{})
	srv, _ := fakeASBServer(t, "", func(ctx context.Context) {
		select {
		case <-firstText: // Allow further frames only after the adapter observed the first delta.
		case <-ctx.Done():
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	guard := newFirstTokenTimeoutGuard(time.Second, cancel)
	defer guard.Stop()
	resp, err := executeAeonResponsesRequest(ctx, newAeonTestAccount(srv.URL), []byte(`{"model":"gpt-6.2-sol","input":"ping","stream":true}`), "", func() {
		guard.MarkFirstToken()
		close(firstText)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || guard.TimedOut() {
		t.Fatalf("expected completed response without a false first-token timeout; status=%d", resp.StatusCode)
	}
}

func TestAeonUnknownNumericAdmissionStaysRejected(t *testing.T) {
	srv, _ := fakeASBServer(t, "")
	resp, err := ExecuteAeonResponsesRequest(t.Context(), newAeonTestAccount(srv.URL), []byte(`{"model":"gpt-6.2-sol","input":"asb-numeric-admission-fixture"}`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusConflict || !strings.Contains(gjson.GetBytes(body, "error.message").String(), "numeric admission outcome: 1") {
		t.Fatalf("expected rejected numeric admission with its diagnostic; status=%d body=%s err=%v", resp.StatusCode, body, err)
	}
}

func TestAeonExplicitOverload(t *testing.T) {
	detail := `{"codexErrorInfo":{"string":"CODEX_ERROR_INFO_STRING_SERVER_OVERLOADED"},"message":"sensitive fixture"}`
	for _, tc := range []struct {
		name, frame string
		overloaded  bool
	}{
		{"retrying", `{"error":{"params":{"turnId":"turn_1","willRetry":true,"error":` + detail + `}}}`, true},
		{"terminal", `{"turnCompleted":{"params":{"turn":{"id":"turn_1","error":` + detail + `}}}}`, true},
		{"unattributed", `{"error":{"params":{"willRetry":false,"error":` + detail + `}}}`, false},
		{"stale", `{"error":{"params":{"turnId":"stale","willRetry":true,"error":` + detail + `}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := `{"result":{"notification":` + tc.frame + `}}`
			if tc.name == "stale" {
				frames += "\n" + `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"turn_1","delta":"OK"}}}}}` + "\n" + `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1","status":"TURN_STATUS_COMPLETED"}}}}}}`
			}
			srv, adds := fakeASBServer(t, frames)
			resp, err := ExecuteAeonResponsesRequest(t.Context(), newAeonTestAccount(srv.URL), []byte(`{"input":"ping"}`), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			want := http.StatusBadGateway
			if tc.overloaded {
				want = http.StatusServiceUnavailable
			} else if tc.name == "stale" {
				want = http.StatusOK
				if gjson.GetBytes(body, "output.0.content.0.text").String() != "OK" {
					t.Fatalf("lost current turn: %s", body)
				}
			}
			if err != nil || (gjson.GetBytes(body, "error.code").String() == "asb_server_overloaded") != tc.overloaded || resp.StatusCode != want || strings.Contains(string(body), "sensitive fixture") || atomic.LoadInt32(adds) != 1 {
				t.Fatalf("status=%d body=%s adds=%d err=%v", resp.StatusCode, body, atomic.LoadInt32(adds), err)
			}
		})
	}
}

func TestAeonDeadlineBoundsOpenAttachStream(t *testing.T) {
	submitted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(raw, "method").String() {
		case aeonMethodPrewarm:
			_, _ = io.WriteString(w, `{"thread":{"id":"thr_stalled"}}`)
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case aeonMethodAddMessage:
			_, _ = io.WriteString(w, `{"turn":{"id":"turn_stalled"},"admissionOutcome":"ADMISSION_OUTCOME_STARTED"}`)
			submitted <- struct{}{}
		}
	}))
	defer srv.Close()
	cfg := auth.AeonAccountConfig{AccessToken: "stalled-fixture", GRPCURL: srv.URL}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	res, err := executeAeonSingleTurn(ctx, srv.Client(), cfg, "asb-stalled-test", "ping", nil, nil)
	rpcErr, ok := err.(*AeonRPCError)
	if res != nil || !ok || rpcErr.Method != aeonMethodAttach || rpcErr.HTTPStatus != http.StatusGatewayTimeout || !strings.Contains(rpcErr.Message, "admitted=true bound=true frames=0 mismatch=0 last=none") || len(submitted) != 1 {
		t.Fatalf("expected one admitted request to hit the Attach deadline; got %v, %v", res, err)
	}
}

func TestAeonStandbyKeyAndProxyIsolation(t *testing.T) {
	cfg := auth.AeonAccountConfig{AccessToken: "first", GRPCURL: "http://localhost:1"}
	key := aeonStandbyKey(cfg, "model", nil)
	cfg.AccessToken = "second"
	if key == aeonStandbyKey(cfg, "model", nil) {
		t.Fatal("different credentials must not share threads")
	}
	cfg.ProxyURL = "://invalid"
	if client, err := aeonHTTPClient(cfg); client != nil || err == nil {
		t.Fatal("invalid proxy must not leave a direct transport available")
	}
}

func TestAeonChannelSupportsModel(t *testing.T) {
	acc := &auth.Account{
		UpstreamType: auth.UpstreamAeon,
		AccessToken:  "tk",
		Aeon:         auth.AeonCredential{DefaultModel: "gpt-6.2-sol"},
	}
	if !aeonAccountSupportsModel(acc, "gpt-6.2-sol") {
		t.Fatal("默认模型应可路由")
	}
	if !aeonAccountSupportsModel(acc, "aeon/gpt-6.3-astra") {
		t.Fatal("default catalog must route GPT-6.3 Astra")
	}
	if !aeonAccountSupportsModel(acc, "aeon/gpt-6.1-terra") {
		t.Fatal("带前缀的可见模型应可路由")
	}
	if aeonAccountSupportsModel(acc, "gpt-4o") {
		t.Fatal("非 Aeon 模型不应路由")
	}
	// 显式列表收窄
	acc.Models = []string{"gpt-6-luna"}
	if aeonAccountSupportsModel(acc, "gpt-6.2-sol") || aeonAccountSupportsModel(acc, "gpt-6.3-astra") {
		t.Fatal("显式列表外的模型不应路由")
	}
	if !aeonAccountSupportsModel(acc, "gpt-6-luna") {
		t.Fatal("列表内模型应可路由")
	}
}

// TestAeonHandlerUsesExistingCodexAccount 走真实 /v1/responses 入口：
// 无外部调度或指定账号头，ASB Key 只能选显式开启的普通 OAuth 账号。
func TestAeonHandlerUsesExistingCodexAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv, addCalls := fakeASBServer(t, "")

	db := newTestModelRegistryDB(t)
	const key = "sk-test-codex-asb-key"
	keyID, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{
		Key: key, Name: "ASB", Limits: database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon},
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.GetAPIKeyByID(t.Context(), keyID)
	if err != nil || row == nil || row.Limits.ResolveUpstreamChannel() != database.UpstreamChannelAeon {
		t.Fatalf("ASB key channel did not round-trip: %v", err)
	}
	store := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2})
	t.Cleanup(store.Stop)
	accountID, err := db.InsertAccountWithCredentials(t.Context(), "codex-oauth", map[string]any{"access_token": "codex-at-1", database.AeonEnabledCredentialKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	account := &auth.Account{
		DBID: accountID, AccessToken: "codex-at-1", AccountID: "acct-codex-handler",
		Models: []string{"gpt-6.2-sol"}, Aeon: auth.AeonCredential{GRPCURL: srv.URL, Enabled: true},
	}
	store.AddAccount(account)
	router := gin.New()
	NewHandler(store, db, nil, nil).RegisterRoutes(router)
	request := func(method, endpoint, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, endpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if enabled, err := db.ASBEnabled(t.Context()); err != nil || !enabled {
		t.Fatalf("ASB must default to enabled, got %v (%v)", enabled, err)
	}
	if err := db.SetASBEnabled(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	// A separate key on the same gateway must still use ordinary Codex.
	const ordinaryKey = "sk-test-non-asb"
	if _, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{
		Key: ordinaryKey, Name: "Codex", Limits: database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelCodex},
	}); err != nil {
		t.Fatal(err)
	}
	ordinaryReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ordinaryReq.Header.Set("Authorization", "Bearer "+ordinaryKey)
	ordinary := httptest.NewRecorder()
	router.ServeHTTP(ordinary, ordinaryReq)
	if ordinary.Code != http.StatusOK {
		t.Fatalf("ordinary Codex key blocked: %d %s", ordinary.Code, ordinary.Body)
	}
	for _, route := range [][2]string{
		{"GET", "/v1/models"}, {"POST", "/responses"}, {"POST", "/v1/chat/completions"},
		{"POST", "/v1/messages"}, {"POST", "/v1/files"}, {"DELETE", "/files/example"},
	} {
		rec := request(route[0], route[1], "{}")
		if rec.Code != http.StatusServiceUnavailable || gjson.GetBytes(rec.Body.Bytes(), "error.code").String() != "asb_disabled" || atomic.LoadInt32(addCalls) != 0 {
			t.Fatalf("disabled ASB %v: %d %s", route, rec.Code, rec.Body)
		}
	}
	if err := db.SetASBEnabled(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	models := request(http.MethodGet, "/v1/models", "")
	if models.Code != http.StatusOK || gjson.Get(models.Body.String(), "data.0.id").String() != "gpt-6.2-sol" {
		t.Fatalf("ASB model list: %d %s", models.Code, models.Body)
	}
	if rec := request(http.MethodPost, "/v1/responses", `{"model":"gpt-6.2-sol","input":"ping","reasoning":{"summary":"detailed"}}`); rec.Code != 400 || gjson.Get(rec.Body.String(), "error.code").String() != "unsupported_parameter" || atomic.LoadInt32(addCalls) != 0 {
		t.Fatalf("unsupported summary reached ASB: %d %s", rec.Code, rec.Body)
	}
	for _, rec := range []*httptest.ResponseRecorder{
		request(http.MethodGet, "/v1/responses", ""),
		request(http.MethodPost, "/v1/responses", `{"model":"gpt-6.2-sol","input":"ping","tools":[{"type":"unknown_tool"}]}`),
	} {
		if rec.Code != http.StatusBadRequest || atomic.LoadInt32(addCalls) != 0 {
			t.Fatalf("unsupported request escaped ASB gate: %d %s", rec.Code, rec.Body)
		}
	}

	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.mu.Unlock()

	recorder := request(http.MethodPost, "/v1/responses", `{"model":"gpt-6.2-sol","input":"ping","stream":true,"reasoning":{"summary":"auto"}}`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	sse := recorder.Body.String()
	if !strings.Contains(sse, "你好，大肥鱼") || !strings.Contains(sse, "response.completed") {
		t.Fatalf("下游 SSE 未包含上游结果: %s", sse)
	}
	if atomic.LoadInt32(addCalls) != 1 || account.IsRelayStyle() {
		t.Fatal("ASB must dispatch exactly once without reclassifying the Codex account")
	}
	db.FlushUsageLogs()
	now := time.Now()
	logs, err := db.ListUsageLogsByFilter(t.Context(), database.UsageLogFilter{
		Start: now.Add(-time.Minute), End: now.Add(time.Minute), Channel: database.UpstreamChannelAeon,
	})
	if err != nil || len(logs) != 1 || logs[0].AccountID != accountID || logs[0].APIKeyID != keyID || logs[0].InputTokens != 11 {
		t.Fatalf("expected one ASB usage row with the selected key, account and tokens; rows=%d err=%v", len(logs), err)
	}

	failure := request(http.MethodPost, "/v1/responses", `{"model":"gpt-6.2-sol","input":"asb-rate-limit-fixture","stream":true}`)
	if failure.Code != http.StatusTooManyRequests || atomic.LoadInt32(addCalls) != 2 || !account.IsAvailable() {
		t.Fatalf("ASB rejection must not replay or penalize the shared account: %d %s", failure.Code, failure.Body)
	}
	db.FlushUsageLogs()
	failed, err := db.ListUsageLogsByFilter(t.Context(), database.UsageLogFilter{
		Start: now.Add(-time.Minute), End: now.Add(time.Minute), Channel: database.UpstreamChannelAeon, StatusCode: http.StatusTooManyRequests,
	})
	if err != nil || len(failed) != 1 || failed[0].UpstreamErrorKind != "asb_addusermessage" {
		t.Fatalf("expected one failed ASB usage row with the RPC stage; rows=%d err=%v", len(failed), err)
	}
}
