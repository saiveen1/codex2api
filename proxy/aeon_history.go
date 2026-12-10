package proxy

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/tidwall/gjson"
)

// Only called for a fresh turn. Pair every historical tool call with its
// result and preserve both as context for AddUserMessage.
func aeonCompletedHistory(body []byte) ([]byte, error) {
	input := jsonbody.GetView(body, "input")
	if !input.IsArray() || jsonbody.GetView(body, "previous_response_id").Type != gjson.Null {
		return body, nil
	}
	hasTools := false
	err := aeonEachInput(input, "input item", func(it gjson.Result) error {
		switch it.Get("type").String() {
		case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			hasTools = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasTools {
		return body, nil
	}
	bad := errors.New("ASB needs complete, matching tool calls and outputs in replayed history")
	seen := make(map[string]string)
	pending := make(map[string]string)
	// Re-encode only replaced tool records. Normal messages (including long
	// text and inline images) retain their original JSON bytes.
	out := make([]byte, 0, len(body))
	out = append(out, body[:input.Index]...)
	out = append(out, '[')
	for i, it := range input.Array() {
		if i != 0 {
			out = append(out, ',')
		}
		typ, id := it.Get("type").String(), it.Get("call_id").String()
		switch typ {
		case "function_call", "custom_tool_call":
			name := it.Get("name").String()
			if id == "" || seen[id] != "" || name == "" {
				return nil, bad
			}
			seen[id] = name
			pending[id] = typ
			args := it.Get("arguments")
			if typ == "custom_tool_call" {
				args = it.Get("input")
			}
			if args.Type != gjson.String {
				return nil, bad
			}
			if ns := it.Get("namespace").String(); ns != "" {
				name = ns + "." + name
			}
			prefix, _ := json.Marshal("[Tool call " + name + "] ")
			out = append(out, `{"role":"assistant","content":`...)
			// Join two JSON strings without decoding and re-escaping a long
			// arguments payload. Both fragments retain their original escaping.
			out = append(out, prefix[:len(prefix)-1]...)
			out = append(out, args.Raw[1:]...)
			out = append(out, '}')
		case "function_call_output", "custom_tool_call_output":
			if id == "" || pending[id] != strings.TrimSuffix(typ, "_output") {
				return nil, bad
			}
			delete(pending, id)
			r := it.Get("output")
			label, _ := json.Marshal("[Result of " + seen[id] + "]")
			out = append(out, `{"role":"tool","content":[{"type":"input_text","text":`...)
			out = append(out, label...)
			out = append(out, '}')
			switch {
			case r.Type == gjson.String:
				out = append(out, `,{"type":"input_text","text":`...)
				out = append(out, r.Raw...)
				out = append(out, '}')
			case r.IsArray():
				if err := aeonEachInput(r, "content part", func(p gjson.Result) error {
					out = append(out, ',')
					out = append(out, p.Raw...)
					return nil
				}); err != nil {
					return nil, err
				}
			default:
				return nil, bad
			}
			out = append(out, ']', '}')
		default:
			out = append(out, it.Raw...)
		}
	}
	if len(pending) > 0 {
		return nil, bad
	}
	out = append(out, ']')
	return append(out, body[input.Index+len(input.Raw):]...), nil
}
