package proxy

import (
	"github.com/tidwall/gjson"
	"path/filepath"
	"testing"
)

func TestAeonHandoffSingleUse(t *testing.T) {
	oldPark, oldChat := aeonParkStore, aeonChatStore
	defer func() { aeonParkStore, aeonChatStore = oldPark, oldChat }()
	aeonParkStore, aeonChatStore = newAeonContinuationStore(), newAeonContinuationStore()
	p := &aeonParked{owner: 1, account: 2, model: "m", credential: "cred", calls: []aeonPendingCall{{id: "c", request: "r"}}}
	p.policyHistory.add(aeonPolicyDigest(gjson.Parse(`{"role":"developer","content":"original policy"}`)))
	if err := (*aeonParkSlot)(nil).park("key", p); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "handoff")
	if err := SaveAeonHandoff(path); err != nil {
		t.Fatal(err)
	}
	aeonParkStore = newAeonContinuationStore()
	if err := LoadAeonHandoff(path); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"input":[{"type":"function_call_output","call_id":"c","output":"ok"}]}`)
	if _, err := aeonLookupContinuation(2, body, 2, "cred"); err == nil {
		t.Fatal("cross-key claim")
	}
	r, err := aeonLookupContinuation(1, body, 2, "cred")
	if err != nil {
		t.Fatal(err)
	}
	if r.park.policyHistory != p.policyHistory {
		t.Fatal("policy commitment lost on handoff")
	}
	if !r.park.expires.Equal(p.expires) {
		t.Fatal("expiry changed")
	}
	r.slot.beginReply()
	r.slot.release()
	if err := LoadAeonHandoff(path); err != nil {
		t.Fatal(err)
	}
	if _, err := aeonLookupContinuation(1, body, 2, "cred"); err == nil {
		t.Fatal("consumed receipt restored")
	}
}

func TestAeonUsagePresence(t *testing.T) {
	for _, raw := range []string{`{}`, `{"outputTokens":0}`, `{"inputTokens":-1,"outputTokens":0}`} {
		if aeonReportedUsage(gjson.Parse(raw)) != nil {
			t.Fatal(raw)
		}
	}
	u := aeonReportedUsage(gjson.Parse(`{"inputTokens":"0","outputTokens":0}`))
	if u == nil || u["input_tokens_details"] != nil || u["total_tokens"] != int64(0) {
		t.Fatal(u)
	}
}
