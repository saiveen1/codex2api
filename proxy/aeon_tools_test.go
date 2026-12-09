package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/tidwall/gjson"
)

// 工具撞云端内置名要加 client_ 前缀，回填时要还原。
func TestAeonDynamicToolsAliasAndRestore(t *testing.T) {
	body := []byte(`{"tools":[
		{"type":"function","function":{"name":"apply_patch","description":"patch","parameters":{"type":"object"}}},
		{"type":"function","function":{"name":"mytool","description":"do it","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}},
		{"type":"custom","name":"exec","description":"run"}
	]}`)

	dyn := aeonDynamicTools(body)
	if len(dyn) != 3 {
		t.Fatalf("dynamicTools = %d, want 3", len(dyn))
	}
	names := map[string]bool{}
	for _, item := range dyn {
		fn := item.(map[string]any)["function"].(map[string]any)
		names[fn["name"].(string)] = true
	}
	if !names["client_apply_patch"] || !names["mytool"] || !names["client_exec"] {
		t.Fatalf("工具名映射不对: %v", names)
	}
	if got := aeonRestoreToolName("client_apply_patch", body); got != "apply_patch" {
		t.Fatalf("还原 = %q, want apply_patch", got)
	}
	if got := aeonRestoreToolName("mytool", body); got != "mytool" {
		t.Fatalf("还原 = %q, want mytool", got)
	}
}

// custom 工具在 Cloud 侧收成 input 字符串。
func TestAeonCustomToolSchema(t *testing.T) {
	body := []byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`)
	dyn := aeonDynamicTools(body)
	fn := dyn[0].(map[string]any)["function"].(map[string]any)
	schema := fn["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if _, ok := props["input"]; !ok {
		t.Fatalf("custom 工具应只有一个 input 字段: %v", schema)
	}
}

// 工具调用要落进 SSE 的 completed.output。
func TestAeonToolCallStreamsFunctionCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(raw, "method").String() {
		case aeonMethodPrewarm:
			// 带工具的线程才会回 itemToolCall，这里顺带校验注册生效。
			if !gjson.GetBytes(raw, "request.dynamicTools.values").IsArray() {
				t.Error("Prewarm 没带上 dynamicTools")
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"thread":{"id":"thr_tool"}}`))
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(200)
			lines := []string{
				`{"result":{"serverRequest":{"itemToolCall":{"params":{"callId":"call_1","tool":"client_apply_patch","arguments":"{\"input\":\"*** Begin Patch\"}"}}}}}`,
				`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1"}}}}}}`,
			}
			for _, line := range lines {
				w.Write([]byte(line + "\n"))
			}
		case aeonMethodAddMessage:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"turn":{"id":"turn_1"}}`))
		}
	}))
	defer srv.Close()

	globalAeonPool.mu.Lock()
	globalAeonPool.standby = nil
	globalAeonPool.mu.Unlock()

	acc := &auth.Account{UpstreamType: auth.UpstreamAeon, AccessToken: "tk",
		Aeon: auth.AeonCredential{GRPCURL: srv.URL, AccountID: "a1"}}

	body := []byte(`{"model":"gpt-6.2-sol","stream":true,"input":"改代码",
		"tools":[{"type":"function","function":{"name":"apply_patch","parameters":{"type":"object"}}}]}`)
	resp, err := ExecuteAeonResponsesRequest(context.Background(), acc, body, "", nil)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	sse := string(raw)
	for _, want := range []string{
		`"type":"function_call"`,
		`"call_id":"call_1"`,
		`"name":"apply_patch"`,
		"response.function_call_arguments.delta",
	} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE 缺少 %q\n%s", want, sse)
		}
	}
	if strings.Contains(sse, "client_apply_patch") {
		t.Fatalf("回填时未还原 client_ 前缀:\n%s", sse)
	}
}

// 纯 aeon 账号没有原通道，不应伪造回落。
func TestAeonWithoutAeon(t *testing.T) {
	pure := &auth.Account{UpstreamType: auth.UpstreamAeon, AccessToken: "tk",
		Aeon: auth.AeonCredential{GRPCURL: "http://x"}}
	if pure.WithoutAeon() != nil {
		t.Fatal("纯 aeon 账号没有回落目标")
	}
	codex := &auth.Account{AccessToken: "tk", Aeon: auth.AeonCredential{GRPCURL: "http://x"}}
	fallback := codex.WithoutAeon()
	if fallback == nil || fallback.IsAeon() {
		t.Fatal("Codex 账号应能回落成不带 Aeon 的副本")
	}
	if codex.Aeon.GRPCURL != "http://x" {
		t.Fatal("不能改写原账号")
	}
}
