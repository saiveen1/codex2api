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

func TestAeonInstructionAfterCompletedToolTurn(t *testing.T) {
	const call = `{"type":"function_call","name":"lookup","call_id":"a","arguments":"{}"}`
	const result = `{"type":"function_call_output","call_id":"a","output":"reference"}`
	const reply = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Finished."}]}`
	for _, instruction := range []string{
		`{"role":"developer","content":"Review the reference."}`,
		`{"type":"message","role":"system","content":[{"type":"input_text","text":"Review the reference."}]}`,
	} {
		body := []byte(`{"input":[` + call + "," + result + "," + reply + "," + instruction + `]}`)
		if resume, err := aeonLookupContinuation(1, body, 0, ""); err != nil || resume != nil {
			t.Fatalf("stateless instruction claimed a tool turn: %v", err)
		}
		out, err := aeonCompletedHistory(body)
		if err != nil || gjson.GetBytes(out, "input.1.content.1.text").Str != "reference" ||
			gjson.GetBytes(out, "input.2").Raw != reply || gjson.GetBytes(out, "input.3").Raw != instruction {
			t.Fatalf("lost tool result, final reply or instruction: %s, %v", out, err)
		}
		incomplete := []byte(`{"input":[` + call + "," + instruction + `]}`)
		if _, err := aeonCompletedHistory(incomplete); err == nil {
			t.Fatal("accepted an unanswered historical tool call")
		}
		explicit := []byte(`{"previous_response_id":"unknown","input":[` + call + "," + result + "," + reply + "," + instruction + `]}`)
		if _, err := aeonLookupContinuation(1, explicit, 0, ""); err == nil {
			t.Fatal("ignored an explicit continuation ID")
		}
	}
	receipt := []byte(`{"input":[` + call + "," + result + `]}`)
	if _, err := aeonLookupContinuation(1, receipt, 0, ""); err == nil {
		t.Fatal("accepted an unclaimed tool result as a new turn")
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
