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
				`{"result":{"serverRequest":{"itemToolCall":{"id":{"integer":9},"params":{"turnId":"turn_1","callId":"call_1","tool":"client_apply_patch","arguments":"{\"input\":\"*** Begin Patch\"}"}}}}}`,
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

	acc := &auth.Account{DBID: 9, UpstreamType: auth.UpstreamAeon, AccessToken: "tk",
		Aeon: auth.AeonCredential{GRPCURL: srv.URL, AccountID: "a1"}}

	body := []byte(`{"model":"gpt-6.2-sol","stream":true,"input":"改代码",
		"tools":[{"type":"function","function":{"name":"apply_patch","parameters":{"type":"object"}}}]}`)
	resp, err := ExecuteAeonResponsesRequest(withAeonOwner(context.Background(), 8), acc, body, "", nil)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	sse := string(raw)
	for _, want := range []string{
		`"type":"function_call"`,
		`"call_id":"call_aeon_`,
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

func TestAeonToolControlsRespectRegisteredTools(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"tool_choice":"none","parallel_tool_calls":false}`, true},
		{`{"tools":[],"tool_choice":"none","parallel_tool_calls":false}`, true},
		{`{"tools":[{"type":"web_search"}],"tool_choice":"none"}`, true},
		{`{"tools":[{"type":"function","name":"x"}],"tool_choice":"none"}`, false},
		{`{"input":[{"type":"additional_tools","tool":{"name":"x"}}],"parallel_tool_calls":false}`, false},
		{`{"tool_choice":"auto","parallel_tool_calls":"false"}`, false},
		{`{"tools":[{"type":"function","name":"x","strict":false,"strict":true}]}`, false},
		{`{"tools":[{"type":"custom","name":"x","strict":true}]}`, false},
	} {
		if err := validateAeonToolRequest([]byte(tc.body)); (err == nil) != tc.ok {
			t.Errorf("validate %s: err=%v, want success=%v", tc.body, err, tc.ok)
		}
	}
}

func TestAeonAdditionalToolDeclarations(t *testing.T) {
	const fn = `{"name":"read","input_schema":{"type":"object"}}`
	for _, decl := range []string{
		`"tool":` + fn, `"tools":[` + fn + `]`, `"value":` + fn,
		`"value":[` + fn + `]`, `"value":{"tools":[` + fn + `]}`,
	} {
		body := []byte(`{"input":["a",{"type":"additional_tools",` + decl + `},{"type":"input_image","image_url":"inline"}],"instructions":"keep"}`)
		plan, err := aeonPlanTools(body)
		if err != nil {
			t.Fatal(err)
		}
		if plan.kinds["read"].name != "read" || len(plan.values) != 1 {
			t.Fatal("missing client function")
		}
		input, err := plan.inputBody(body)
		if err != nil || gjson.GetBytes(input, "input.#").Int() != 2 || gjson.GetBytes(input, "input.0").String() != "a" || gjson.GetBytes(input, "input.1.image_url").String() != "inline" || gjson.GetBytes(input, "instructions").String() != "keep" {
			t.Fatalf("changed unrelated input: %s %v", input, err)
		}
	}
	body := []byte(`{"tools":[{"type":"local_shell"},{"type":"function","name":"read"},{"type":"namespace","name":"team","tools":[{"type":"custom","name":"read"}]}],"input":[{"type":"additional_tools","namespace":{"name":"collaboration","tools":[` + fn + `]}}]}`)
	plan, err := aeonPlanTools(body)
	if err != nil {
		t.Fatal(err)
	}
	if plan.kinds["client_local_shell"].name != "local_shell" || !plan.kinds[aeonToolKey("team", "read")].custom || plan.kinds[aeonToolKey("client_collaboration", "read")].namespace != "collaboration" {
		t.Fatal("lost scoped tool identity")
	}
	if _, ok := aeonParseToolCall(gjson.Parse(`{"id":"R","params":{"namespace":"unknown","tool":"read"}}`), plan.kinds); ok {
		t.Fatal("scoped call fell back to top-level name")
	}
	for _, decl := range []string{`"tool":` + fn + `,"content":"do not drop"`, `"tools":[` + fn + `],"value":[]`, `"namespace":{"name":"bad","tools":[{"type":"custom","name":"x","format":{"type":"grammar"}}]}`} {
		if validateAeonToolRequest([]byte(`{"input":[{"type":"additional_tools",`+decl+`}]}`)) == nil {
			t.Fatal("accepted unsupported or mixed declaration: " + decl)
		}
	}
}
