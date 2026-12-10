package proxy

import (
	"fmt"
	"github.com/tidwall/gjson"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestAeonToolInventoryUsesClientIdentityNotWireOrder(t *testing.T) {
	plan := func(raw string) *aeonToolPlan {
		p, e := aeonPlanTools([]byte(raw))
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	orig := plan(`{"tools":[{"type":"function","name":"client_local_shell"},{"type":"local_shell"},{"type":"function","name":"edit","parameters":{"type":"object"}},{"type":"namespace","name":"foo","tools":[{"type":"custom","name":"run"}]}]}`)
	p := &aeonParked{kinds: orig.kinds}
	fresh := plan(`{"tools":[{"type":"local_shell"},{"type":"function","name":"client_local_shell","description":"new"},{"type":"function","name":"edit","parameters":{"type":"object","required":["x"]}},{"type":"function","name":"new"}]}`)
	v := p.withToolInventory(fresh, true)
	if v.activeTools() != 2 || v.kinds["client_local_shell"].name != "client_local_shell" || v.kinds["client_local_shell_2"].name != "local_shell" || !v.kinds["edit"].disabled || !v.kinds[aeonToolKey("foo", "run")].disabled {
		t.Fatal("changed tools, alias collision or namespace mapped incorrectly")
	}
	if _, added := v.kinds["new"]; added {
		t.Fatal("old thread acquired unregistered tool")
	}
	if p.activeTools() != 4 || v.withToolInventory(plan(`{}`), false) != v {
		t.Fatal("lookup modified original or lost inherited restrictions")
	}
	if !fresh.names["new"] {
		t.Fatal("new thread failed to register new tool")
	}
	if p.withToolInventory(plan(`{"tools":[]}`), true).activeTools() != 0 {
		t.Fatal("explicit empty inventory not respected")
	}
}

func TestAeonWithdrawnToolIsRejectedOnceAndTurnContinues(t *testing.T) {
	var replies, denials atomic.Int32
	client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		call := `{"result":{"serverRequest":{"itemToolCall":{"id":"stale-request","params":{"threadId":"thread","turnId":"current","tool":"old","arguments":{}}}}}}`
		fmt.Fprintln(w, call)
		fmt.Fprintln(w, call)
		fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", "finished"))
		fmt.Fprintln(w, aeonTurnFixtureDone)
	}, func(m string, r gjson.Result) {
		if m == aeonMethodRespond {
			switch r.Get("requestId").String() {
			case "pending":
				if !r.Get("result.dynamicToolCallResponse.success").Bool() {
					t.Error("original receipt was rejected")
				}
				replies.Add(1)
			case "stale-request":
				if r.Get("error.code").Int() != -32601 {
					t.Error("withdrawn tool not rejected")
				}
				denials.Add(1)
			default:
				t.Error("unexpected response")
			}
		}
	})
	p := &aeonParked{thread: "thread", turn: "current", kinds: map[string]aeonToolKind{"old": {name: "old", disabled: true}}, calls: []aeonPendingCall{{request: "pending"}}}
	res, e := executeAeonTurn(t.Context(), client, cfg, "m", "", nil, nil, p.kinds, &aeonResume{park: p, answers: []aeonAnswer{{values: []any{}}}, slot: &aeonParkSlot{restore: p}}, nil)
	if e != nil || res.Text != "finished" || len(res.ToolCalls) != 0 || replies.Load() != 1 || denials.Load() != 1 {
		t.Fatalf("result=%v err=%v receipts=%d denied=%d", res, e, replies.Load(), denials.Load())
	}
}
