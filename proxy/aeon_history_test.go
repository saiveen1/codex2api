package proxy

import (
	"github.com/tidwall/gjson"
	"strings"
	"testing"
)

func TestAeonFileInspection(t *testing.T) {
	raw := []byte(`{"input":[{"role":"user","content":[{"type":"input_file","file_data":"Zml4dHVyZQ=="}]}]}`)
	out, err := aeonFileInspectionBody(raw)
	if err != nil || !strings.Contains(gjson.GetBytes(out, "input.0.content.0.text").String(), "fixture") || gjson.GetBytes(raw, "input.0.content.0.type").String() != "input_file" {
		t.Fatalf("inspection body %s, err=%v", out, err)
	}
}

func TestAeonCompletedClientHistory(t *testing.T) {
	b := []byte(`{"input":[{"type":"function_call","namespace":"host","name":"lookup","call_id":"x","arguments":"{}"},{"type":"function_call_output","call_id":"x","output":"readable"},{"role":"user","content":"what next?"}]}`)
	out, err := aeonCompletedHistory(b)
	if err != nil || !strings.Contains(gjson.GetBytes(out, "input.1.content").Raw, "readable") || !strings.Contains(gjson.GetBytes(out, "input.0.content").String(), "host.lookup") || gjson.GetBytes(out, "input.2.content").String() != "what next?" {
		t.Fatalf("bad replay: %s %v", out, err)
	}
	for _, bad := range []string{strings.Replace(string(b), `"call_id":"x","output"`, `"call_id":"wrong","output"`, 1), strings.Replace(string(b), "function_call_output", "custom_tool_call_output", 1)} {
		if _, err := aeonCompletedHistory([]byte(bad)); err == nil {
			t.Fatal("accepted unmatched tool history")
		}
	}
}
