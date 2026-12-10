package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Replay shape from PI's convertResponsesMessages: assistant text without a
// preserved item signature gets a local msg_pi_* ID; function args are re-encoded.
func TestAeonAgentReencodedSevenToolReplay(t *testing.T) {
	const owner = 790012
	key := "resp_aeon_" + randomAeonID()
	p := &aeonParked{owner: owner, account: 7, credential: "cred", thread: "H", turn: "T", model: "m"}
	add := func(raw string, output bool) {
		h := aeonDigestJSON(raw, true)
		p.history.add(h)
		if output {
			p.lastOutput.add(h)
		}
	}
	user := `{"role":"user","content":[{"type":"input_text","text":"request"}]}`
	add(user, false)
	add(`{"type":"message","id":"msg_resp_aeon_server","role":"assistant","status":"completed","content":[{"type":"output_text","text":"checking","annotations":[]}]}`, true)
	items := []string{user, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking","annotations":[]}],"status":"completed","id":"msg_pi_1"}`}
	var outputs []string
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("call_aeon_%d", i)
		p.calls = append(p.calls, aeonPendingCall{id: id, request: fmt.Sprint(i)})
		call := map[string]string{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": "read", "status": "completed", "arguments": fmt.Sprintf(`{ "n": %d }`, i)}
		raw, _ := json.Marshal(call)
		add(string(raw), true)
		delete(call, "status")
		call["arguments"] = fmt.Sprintf(`{"n":%d}`, i)
		raw, _ = json.Marshal(call)
		items = append(items, string(raw))
		outputs = append(outputs, fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"result%d"}`, id, i))
	}
	if e := (*aeonParkSlot)(nil).park(key, p); e != nil {
		t.Fatal(e)
	}
	defer func() { aeonParkStore.Lock(); defer aeonParkStore.Unlock(); delete(aeonParkStore.entries, key) }()
	body := `{"model":"m","input":[` + strings.Join(append(items, outputs...), ",") + `]}`
	for _, bad := range []string{strings.Replace(body, "checking", "changed", 1), strings.Replace(body, `"name":"read"`, `"name":"write"`, 1), strings.Replace(body, `\"n\":0`, `\"n\":8`, 1)} {
		if _, e := aeonLookupContinuation(owner, []byte(bad), 7, "cred"); e == nil {
			t.Fatal("altered history accepted")
		}
	}
	r, e := aeonLookupContinuation(owner, []byte(body), 7, "cred")
	if e != nil {
		t.Fatal(e)
	}
	defer r.slot.release()
	if len(r.answers) != 7 {
		t.Fatalf("answers=%d", len(r.answers))
	}
	r.slot.beginReply()
	r.slot.release()
	if _, e := aeonLookupContinuation(owner, []byte(body), 7, "cred"); e == nil {
		t.Fatal("tool results replayed twice")
	}
}
