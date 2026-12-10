package proxy

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func aeonIsNewTranscript(body []byte) bool {
	if prev := gjson.GetBytes(body, "previous_response_id"); prev.Type != gjson.Null {
		return false
	}
	items := gjson.GetBytes(body, "input").Array()
	if len(items) == 0 {
		return false
	}
	last := items[len(items)-1]
	return last.Type == gjson.String || (last.Get("role").String() == "user" && (last.Get("type").String() == "message" || last.Get("type").String() == ""))
}

// A new user turn with a complete client-supplied transcript is not a claim on
// an old parked turn. Preserve the historical tool data without executing it.
func aeonCompletedHistory(body []byte) ([]byte, error) {
	root := gjson.ParseBytes(body)
	input := root.Get("input")
	if !input.IsArray() || !aeonIsNewTranscript(body) {
		return body, nil
	}
	items := input.Array()
	var n int
	for _, it := range items {
		switch it.Get("type").String() {
		case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			n++
		}
	}
	if n == 0 {
		return body, nil
	}
	bad := errors.New("ASB needs complete, matching tool calls and outputs in replayed history")
	seen := make(map[string]string)
	pending := make(map[string]string)
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		typ, id := it.Get("type").String(), it.Get("call_id").String()
		var v any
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
			v = map[string]any{"role": "assistant", "content": "[Tool call " + name + "] " + args.String()}
		case "function_call_output", "custom_tool_call_output":
			if id == "" || pending[id] != strings.TrimSuffix(typ, "_output") {
				return nil, bad
			}
			delete(pending, id)
			r := it.Get("output")
			parts := []json.RawMessage{}
			label, _ := json.Marshal(map[string]string{"type": "input_text", "text": "[Result of " + seen[id] + "]"})
			parts = append(parts, label)
			switch {
			case r.Type == gjson.String:
				p, _ := json.Marshal(map[string]string{"type": "input_text", "text": r.String()})
				parts = append(parts, p)
			case r.IsArray():
				for _, p := range r.Array() {
					parts = append(parts, json.RawMessage(p.Raw))
				}
			default:
				return nil, bad
			}
			v = map[string]any{"role": "tool", "content": parts}
		default:
			out = append(out, json.RawMessage(it.Raw))
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, bad
		}
		out = append(out, b)
	}
	if len(pending) > 0 {
		return nil, bad
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, bad
	}
	return sjson.SetRawBytes(body, "input", encoded)
}
