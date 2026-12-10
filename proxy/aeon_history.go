package proxy

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/tidwall/gjson"
)

func aeonIsNewTranscript(body []byte) bool {
	if prev := jsonbody.GetView(body, "previous_response_id"); prev.Type != gjson.Null {
		return false
	}
	input := jsonbody.GetView(body, "input")
	if !input.IsArray() {
		return input.Type == gjson.String
	}
	var last gjson.Result
	input.ForEach(func(_, it gjson.Result) bool { last = it; return true })
	return aeonNewTranscriptTail(last)
}

func aeonNewTranscriptTail(last gjson.Result) bool {
	if last.Type == gjson.String {
		return true
	}
	switch last.Get("type").String() {
	case "", "message":
		switch last.Get("role").Str {
		case "user", "developer", "system":
			return true
		}
	}
	return false
}

// A new instruction with a complete client-supplied transcript is not a claim on
// an old parked turn. Preserve the historical tool data without executing it.
func aeonCompletedHistory(body []byte) ([]byte, error) {
	input := jsonbody.GetView(body, "input")
	if !input.IsArray() || jsonbody.GetView(body, "previous_response_id").Type != gjson.Null {
		return body, nil
	}
	var last gjson.Result
	hasTools := false
	err := aeonEachInput(input, "input item", func(it gjson.Result) error {
		last = it
		switch it.Get("type").String() {
		case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			hasTools = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasTools || !aeonNewTranscriptTail(last) {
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
