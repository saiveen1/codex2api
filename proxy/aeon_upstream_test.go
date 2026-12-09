package proxy

// Aeon 通道的闭环测试：用 httptest 起一个假的 ASB 服务端，
// 按真实信封格式回 Prewarm / Attach / AddUserMessage，
// 验证 ExecuteAeonResponsesRequest 能把一次请求跑成标准 Responses SSE。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

// fakeASBServer 模拟 codex-cloud-backend 的 /grpc 单端点。
func fakeASBServer(t *testing.T, reply string) (*httptest.Server, *int32) {
	t.Helper()
	var addCalls int32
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
			flusher, _ := w.(http.Flusher)
			lines := []string{
				`{"result":{"notification":{"turnStarted":{"params":{"turn":{"id":"turn_1"}}}}}}`,
				`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"delta":"你好","itemId":"i1"}}}}}`,
				`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"delta":"，大肥鱼","itemId":"i1"}}}}}`,
				`{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"tokenUsage":{"last":{"inputTokens":11,"cachedInputTokens":3,"outputTokens":7,"reasoningOutputTokens":2,"totalTokens":18}}}}}}}`,
				`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1","status":"TURN_STATUS_COMPLETED","durationMs":42}}}}}}`,
			}
			for _, line := range lines {
				_, _ = w.Write([]byte(line + "\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
			// 发完就关流：客户端按换行逐行读，挂住不关会让读取一直等。

		case aeonMethodAddMessage:
			atomic.AddInt32(&addCalls, 1)
			if got := gjson.GetBytes(raw, "request.mode").Int(); got != aeonAddUserMessageStartIfIdle {
				t.Errorf("AddUserMessage mode = %d, want %d", got, aeonAddUserMessageStartIfIdle)
			}
			if got := gjson.GetBytes(raw, "request.input.values.0.text.text").String(); got == "" {
				t.Errorf("AddUserMessage 未带上 input 文本")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"turn":{"id":"turn_1"},"admissionOutcome":"ADMISSION_OUTCOME_STARTED"}`))

		default:
			// 未预期的方法也回 200，避免误判
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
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

	// 关键帧必须在
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		`"delta":"你好，大肥鱼"`,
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
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("空输入状态码 = %d, want 502", resp.StatusCode)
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
	// 普通 Codex 账号：只有 access_token / account_id，没有任何 aeon 专有配置。
	// 真实 Codex 官方账号：只额外加了 aeon_grpc_url 就复用原有 access_token。
	acc := &auth.Account{
		DBID:        902,
		AccessToken: "codex-access-token",
		AccountID:   "acct-codex-9",
		Aeon:        auth.AeonCredential{GRPCURL: srv.URL},
	}

	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.mu.Unlock()

	if !acc.IsAeon() {
		t.Fatal("带 access_token 的 Codex 账号应可走 Aeon 通道")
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
		if base(upstream).IsAeon() {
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
	enabled := base("")
	enabled.Aeon = auth.AeonCredential{GRPCURL: "https://codex-cloud-backend.chatgpt.com/grpc"}
	if !enabled.IsAeon() {
		t.Fatal("显式配置 Aeon 端点的 Codex 账号应可复用")
	}
	if (&auth.Account{UpstreamType: auth.UpstreamOpenAIResponses, AccessToken: "tk", BaseURL: "https://api.openai.com", APIKey: "sk"}).IsAeon() {
		t.Fatal("OpenAI Responses 中转账号不应被改写成私有协议")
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
	if !aeonAccountSupportsModel(acc, "aeon/gpt-6.1-terra") {
		t.Fatal("带前缀的可见模型应可路由")
	}
	if aeonAccountSupportsModel(acc, "gpt-4o") {
		t.Fatal("非 Aeon 模型不应路由")
	}
	// 显式列表收窄
	acc.Models = []string{"gpt-6-luna"}
	if aeonAccountSupportsModel(acc, "gpt-6.2-sol") {
		t.Fatal("显式列表外的模型不应路由")
	}
	if !aeonAccountSupportsModel(acc, "gpt-6-luna") {
		t.Fatal("列表内模型应可路由")
	}
}

// TestAeonHandlerUsesExistingCodexAccount 走真实 /v1/responses 入口：
// 池里只放一个只有 access_token 的普通账号，验证请求能打到私有线程通道。
func TestAeonHandlerUsesExistingCodexAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv, addCalls := fakeASBServer(t, "")

	store := auth.NewStore(nil, nil, &database.SystemSettings{
		MaxConcurrency:      2,
		MaxRetries:          0,
		MaxRateLimitRetries: 0,
	})
	store.AddAccount(&auth.Account{
		DBID:         903,
		UpstreamType: auth.UpstreamAeon,
		AccessToken:  "codex-at-1",
		AccountID:    "acct-codex-handler",
		Models:       []string{"gpt-6.2-sol"},
		Aeon:         auth.AeonCredential{GRPCURL: srv.URL},
	})
	handler := NewHandler(store, nil, nil, nil)

	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.mu.Unlock()

	body := []byte(`{"model":"gpt-6.2-sol","input":"ping","stream":true}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = req

	handler.Responses(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	sse := recorder.Body.String()
	if !strings.Contains(sse, "你好，大肥鱼") || !strings.Contains(sse, "response.completed") {
		t.Fatalf("下游 SSE 未包含上游结果: %s", sse)
	}
	if atomic.LoadInt32(addCalls) == 0 {
		t.Fatal("未走到 AddUserMessage：请求没有进入 Aeon 通道")
	}
}
