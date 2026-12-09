package proxy

// ASB 通道的工具映射：Responses tools <-> Cloud dynamicTools。
//
// Cloud 线程自带同名工具（exec_command / apply_patch / shell…），客户端撞名会被
// 云端抢走并在无沙箱线程里报错，所以撞名一律加 client_ 前缀，回填时再还原。

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// cloudBuiltinToolNames 是 Cloud aeon_child 线程自带、会抢占同名客户端工具的工具名。
var cloudBuiltinToolNames = map[string]bool{
	"exec_command": true, "write_stdin": true, "apply_patch": true, "view_image": true,
	"list_mcp_resources": true, "list_mcp_resource_templates": true, "read_mcp_resource": true,
	"wait_for_environment": true, "exec": true, "wait": true, "shell": true,
	"shell_command": true, "local_shell": true, "update_plan": true,
	"request_user_input": true, "send_input": true, "close_agent": true, "resume_agent": true,
	"spawn_agent": true, "send_message": true, "wait_agent": true, "list_agents": true,
	"interrupt_agent": true, "followup_task": true,
}

const aeonClientToolPrefix = "client_"

// aeonToolSpec 是一条已解析的客户端工具。
type aeonToolSpec struct {
	Original string
	Wire     string
	Name     string
	Desc     string
	Schema   any
	Custom   bool
}

// aeonToolsFromRequest 一次扫描解析 tools，产出 wire 名与原始名的映射。
func aeonToolsFromRequest(body []byte) (specs []aeonToolSpec, byWire map[string]string) {
	byWire = map[string]string{}
	for _, t := range gjson.GetBytes(body, "tools").Array() {
		spec := parseAeonTool(t)
		if spec.Original == "" {
			continue
		}
		if _, dup := byWire[spec.Wire]; dup {
			continue
		}
		byWire[spec.Wire] = spec.Original
		specs = append(specs, spec)
	}
	return specs, byWire
}

func parseAeonTool(t gjson.Result) aeonToolSpec {
	spec := aeonToolSpec{Wire: "", Custom: t.Get("type").String() == "custom"}
	switch {
	case t.Get("type").String() == "function" && t.Get("function.name").Exists():
		spec.Original = strings.TrimSpace(t.Get("function.name").String())
		spec.Name = spec.Original
		spec.Desc = t.Get("function.description").String()
		spec.Schema = t.Get("function.parameters").Value()
	case spec.Custom && t.Get("name").Exists():
		spec.Original = strings.TrimSpace(t.Get("name").String())
		spec.Name = spec.Original
		spec.Desc = t.Get("description").String()
		spec.Custom = true
	case t.Get("name").Exists():
		spec.Original = strings.TrimSpace(t.Get("name").String())
		spec.Name = spec.Original
		spec.Desc = t.Get("description").String()
		spec.Schema = t.Get("parameters").Value()
	default:
		return aeonToolSpec{}
	}
	if spec.Original == "" {
		return aeonToolSpec{}
	}
	spec.Wire = spec.Original
	if cloudBuiltinToolNames[spec.Original] {
		spec.Wire = aeonClientToolPrefix + spec.Original
	}
	if spec.Custom {
		// freeform 工具在 Cloud 侧统一收成一个 input 字符串字段。
		spec.Schema = map[string]any{
			"type":       "object",
			"properties": map[string]any{"input": map[string]any{"type": "string"}},
			"required":   []any{"input"},
		}
		spec.Desc = strings.TrimSpace(spec.Desc + "\n\nPut the complete raw tool input in the \"input\" string field.")
	}
	if spec.Schema == nil {
		spec.Schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return spec
}

// aeonDynamicTools 生成 Cloud 需要的 dynamicTools 数组；无工具返回 nil。
func aeonDynamicTools(body []byte) []any {
	specs, _ := aeonToolsFromRequest(body)
	if len(specs) == 0 {
		return nil
	}
	out := make([]any, 0, len(specs))
	for _, spec := range specs {
		fn := map[string]any{"name": spec.Wire, "inputSchema": spec.Schema}
		if spec.Desc != "" {
			fn["description"] = spec.Desc
		}
		out = append(out, map[string]any{"function": fn})
	}
	return out
}

// aeonRestoreToolName 把 client_ 前缀还原成客户端原始工具名。
func aeonRestoreToolName(wire string, body []byte) string {
	_, byWire := aeonToolsFromRequest(body)
	if orig, ok := byWire[wire]; ok {
		return orig
	}
	return strings.TrimPrefix(wire, aeonClientToolPrefix)
}

// aeonToolCallItem 是 Cloud itemToolCall 归一化后的工具调用。
type aeonToolCallItem struct {
	CallID    string
	Name      string
	Arguments string
}

// aeonParseToolCall 解析 ServerRequest 里的 itemToolCall。
func aeonParseToolCall(p gjson.Result) (aeonToolCallItem, bool) {
	callID := p.Get("callId").String()
	if callID == "" {
		callID = aeonRequestID(p.Get("id"))
	}
	name := p.Get("tool").String()
	if name == "" || callID == "" {
		return aeonToolCallItem{}, false
	}
	args := "{}"
	switch raw := p.Get("arguments"); {
	case raw.Type == gjson.String && raw.String() != "":
		args = raw.String()
	case raw.IsObject():
		if b, err := json.Marshal(raw.Value()); err == nil {
			args = string(b)
		}
	}
	return aeonToolCallItem{CallID: callID, Name: name, Arguments: args}, true
}

// aeonRequestID 取 serverRequest id（字符串或 {string|integer}）。
func aeonRequestID(id gjson.Result) string {
	if id.Type == gjson.String {
		return strings.TrimSpace(id.String())
	}
	for _, key := range []string{"string", "integer"} {
		if v := id.Get(key); v.Exists() {
			return v.String()
		}
	}
	return ""
}
