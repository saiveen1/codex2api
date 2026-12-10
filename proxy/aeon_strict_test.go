package proxy

import (
	"github.com/tidwall/gjson"
	"testing"
)

func TestAeonStrictRegistrationControlsPublishedCalls(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","name":"lookup","strict":true,"parameters":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}}]}`)
	plan, err := aeonPlanTools(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args string
		want bool
	}{{`{"id":3}`, true}, {`{"id":"3"}`, false}, {`{}`, false}} {
		call := gjson.Parse(`{"id":"r","params":{"tool":"lookup","arguments":` + tc.args + `}}`)
		_, ok := aeonParseToolCall(call, plan.kinds)
		if ok != tc.want {
			t.Errorf("args %s: publish=%v, want %v", tc.args, ok, tc.want)
		}
	}
}

func TestAeonStrictCallValidation(t *testing.T) {
	schema := `{"type":"object","additionalProperties":false,"required":["args","mode"],"properties":{"args":{"type":"array","items":{"type":["integer","null"]}},"mode":{"enum":["list","stat"]}}}`
	s, e := aeonCompileStrict(gjson.Parse(schema))
	if e != nil {
		t.Fatal(e)
	}
	for _, args := range []string{`{"args":[9007199254740993,1.20e1,null],"mode":"stat"}`, `{"mode":"list","args":[]}`} {
		if !s.matches(args) {
			t.Fatalf("valid args rejected: %s", args)
		}
	}
	for _, args := range []string{`{}`, `{"args":[9007199254740992.01],"mode":"stat"}`, `{"args":[],"mode":"stat","extra":2}`, `{"args":[],"mode":"bad"}`, `{"args":[],"mode":"stat","mode":"list"}`} {
		if s.matches(args) {
			t.Fatalf("invalid args accepted: %s", args)
		}
	}
	for _, schema := range []string{`{"$ref":"local"}`, `{"type":"string","pattern":"x"}`, `{"type":"string","type":"number"}`, `{"properties":{"x":{},"x":{}}}`, `{"enum":[2]}`} {
		if _, e := aeonCompileStrict(gjson.Parse(schema)); e == nil {
			t.Fatalf("unsupported constraint accepted: %s", schema)
		}
	}
}
