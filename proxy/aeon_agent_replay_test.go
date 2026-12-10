package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Replay shape from PI's convertResponsesMessages: assistant text without a
// preserved item signature gets a local msg_pi_* ID; function args are re-encoded.
func TestAeonFunctionArgumentNumericReplay(t *testing.T) {
	digest := func(num string) aeonDigest {
		item, _ := json.Marshal(map[string]string{"type": "function_call", "arguments": `{"nested":[{"n":` + num + `}]}`})
		return aeonDigestJSON(string(item), true)
	}
	for _, pair := range [][2]string{{"1.0", "1"}, {"0.00120", "12e-4"}, {"1e1000000", "10e999999"}, {"-0.00", "0"}, {"123000", "1.23e5"}} {
		if digest(pair[0]) != digest(pair[1]) {
			t.Fatalf("numeric replay mismatch: %v", pair)
		}
	}
	for _, pair := range [][2]string{{"9007199254740993", "9007199254740992"}, {"1.0000000000000001", "1"}, {"-1", "1"}, {"1e8", "1e9"}} {
		if digest(pair[0]) == digest(pair[1]) {
			t.Fatalf("changed number accepted: %v", pair)
		}
	}
}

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
	policy := `{"role":"developer","content":"use the parked tool"}`
	add(policy, false)
	p.policyHistory.add(aeonDigestJSON(policy, true))
	add(user, false)
	add(`{"type":"message","id":"msg_resp_aeon_server","role":"assistant","status":"completed","content":[{"type":"output_text","text":"checking","annotations":[]}]}`, true)
	items := []string{policy, user, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking","annotations":[]}],"status":"completed","id":"msg_pi_1"}`}
	var outputs []string
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("call_aeon_%d", i)
		p.calls = append(p.calls, aeonPendingCall{id: id, request: fmt.Sprint(i)})
		call := map[string]string{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": "read", "status": "completed", "arguments": fmt.Sprintf(`{ "n": %d.0 }`, i)}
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
	checkpoint := `{"role":"user","content":[{"type":"input_text","text":"工具执行完毕，等待结果。"}]}`
	compacted := strings.Replace(body, user, checkpoint, 1)
	for _, replay := range []string{body, compacted, strings.Replace(compacted, `"content":"use the parked tool"`, `"content":[{"type":"input_text","text":"use the parked tool"}]`, 1), strings.Replace(compacted, policy+",", "", 1), strings.Replace(compacted, checkpoint, `"Earlier context","More context"`, 1)} {
		if account, err := aeonContinuationAccount(owner, []byte(replay)); err != nil || account != p.account {
			t.Fatalf("replayed prefix: account=%d err=%v", account, err)
		}
	}
	for _, bad := range []string{strings.Replace(compacted, "use the parked tool", "changed policy", 1), strings.Replace(compacted, "checking", "changed", 1), strings.Replace(body, "checking", "changed", 1), strings.Replace(body, `"name":"read"`, `"name":"write"`, 1), strings.Replace(body, `\"n\":0`, `\"n\":8`, 1)} {
		if _, e := aeonLookupContinuation(owner, []byte(bad), 7, "cred"); e == nil {
			t.Fatal("altered history accepted")
		}
	}
	r, e := aeonLookupContinuation(owner, []byte(compacted), 7, "cred")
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
