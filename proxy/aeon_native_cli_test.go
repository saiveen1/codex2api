package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/tidwall/gjson"
	"net/http"
	"testing"
)

func TestAeonNativeCodexToolContract(t *testing.T) {
	f := map[string]string{"type": "grammar", "syntax": "lark", "definition": "\n" + aeonExecSourceGrammar + "\n"}
	decl := map[string]any{"type": "additional_tools", "role": "developer", "id": "at_fixture", "tools": []any{map[string]any{"type": "namespace", "name": "functions", "tools": []any{map[string]any{"type": "custom", "name": "exec", "format": f}}}}}
	body := func() []byte {
		b, e := json.Marshal(map[string]any{"input": []any{decl, map[string]string{"type": "message", "role": "user", "content": "read the file"}}, "parallel_tool_calls": false})
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	p, e := aeonPlanTools(body())
	if e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{"", "text('fixture')"} {
		args, _ := json.Marshal(map[string]string{"input": raw})
		call, ok := aeonParseToolCall(gjson.Parse(fmt.Sprintf(`{"id":"R","params":{"tool":"exec","namespace":"client_functions","arguments":%s}}`, args)), p.kinds)
		if ok != (raw != "") || ok && (call.Arguments != raw || !call.Custom || call.Namespace != "functions") {
			t.Fatalf("incorrect grammar or identity: %v", call)
		}
	}
	f["definition"] = "start: OTHER"
	if _, e := aeonPlanTools(body()); e == nil {
		t.Fatal("unknown grammar accepted")
	}
	f["definition"] = aeonExecSourceGrammar
	decl["role"] = "user"
	if _, e := aeonPlanTools(body()); e == nil {
		t.Fatal("invalid role accepted")
	}
	decl["role"] = "developer"
	decl["content"] = "must not disappear"
	if _, e := aeonPlanTools(body()); e == nil {
		t.Fatal("mixed data accepted")
	}
}
func TestAeonSerialCallsOnlyCommitDeliveredRequest(t *testing.T) {
	client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, id := range []string{"one", "two"} {
			fmt.Fprintf(w, `{"result":{"serverRequest":{"itemToolCall":{"id":%q,"params":{"turnId":"current","tool":"read","arguments":{}}}}}}`+"\n", id)
		}
	}, nil)
	k := map[string]aeonToolKind{"read": {name: "read"}}
	ctx := context.WithValue(t.Context(), aeonSerialCallsKey{}, true)
	r, e := executeAeonTurn(ctx, client, cfg, "m", "", []any{"hi"}, nil, k, nil, nil)
	if e != nil || len(r.ToolCalls) != 1 || r.ToolCalls[0].RequestID != "one" || r.seenRequests["two"] {
		t.Fatalf("first result=%v err=%v", r, e)
	}
	p := &aeonParked{thread: r.ThreadID, turn: r.TurnID, calls: []aeonPendingCall{{request: "one"}}, seenRequests: r.seenRequests, kinds: k}
	r, e = executeAeonTurn(ctx, client, cfg, "m", "", nil, nil, k, &aeonResume{park: p, slot: &aeonParkSlot{restore: p}, answers: []aeonAnswer{{values: []any{}}}}, nil)
	if e != nil || len(r.ToolCalls) != 1 || r.ToolCalls[0].RequestID != "two" {
		t.Fatalf("second result=%v err=%v", r, e)
	}
}
