package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestAeonChatCapacityPreservesLiveIDs(t *testing.T) {
	const owner int64 = 710101
	newEntry := func(owner int64) *aeonParked {
		return &aeonParked{owner: owner, account: 8, credential: "cred", thread: "H", turn: "T"}
	}
	body := func(id string) []byte {
		return []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"follow-up"}`, id))
	}
	isFull := func(err error) bool {
		var rpc *AeonRPCError
		return errors.As(err, &rpc) && rpc.HTTPStatus == http.StatusTooManyRequests
	}
	var ids []string
	t.Cleanup(func() {
		aeonChatStore.Lock()
		defer aeonChatStore.Unlock()
		for _, id := range ids {
			delete(aeonChatStore.entries, id)
		}
	})
	for i := 0; i <= aeonParkCapacity; i++ {
		id := aeonChatPrefix + randomAeonID()
		o := owner
		if i >= 50 {
			o++
		}
		if err := aeonSaveChat(id, newEntry(o)); err != nil {
			if !isFull(err) {
				t.Fatal(err)
			}
			break
		}
		ids = append(ids, id)
	}
	aeonChatStore.Lock()
	total := len(aeonChatStore.entries) + len(aeonChatStore.slots)
	aeonChatStore.Unlock()
	if len(ids) < 50 || total != aeonParkCapacity {
		t.Fatalf("saved=%d, total=%d, want at least 50 IDs for one owner and %d globally", len(ids), total, aeonParkCapacity)
	}
	for i, id := range ids {
		o := owner
		if i >= 50 {
			o++
		}
		if account, err := aeonContinuationAccount(o, body(id)); err != nil || account != 8 {
			t.Fatalf("conversation %d was lost: account=%d err=%v", i, account, err)
		}
	}

	// Unreachable upstream: a known-full store must reject before calling it.
	resp, err := executeAeonResponsesRequest(withAeonOwner(t.Context(), owner), newAeonTestAccount("http://127.0.0.1:1"), []byte(`{"input":"hello"}`), "", nil)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("full store sent inference: response=%v err=%v", resp, err)
	}
	resp.Body.Close()
	old := ids[0]
	r, err := aeonLookupContinuation(owner, body(old), 8, "cred")
	if err != nil {
		t.Fatal(err)
	}
	defer r.slot.release()
	next := aeonChatPrefix + randomAeonID()
	ids = append(ids, next)
	if err := aeonSaveChat(next, newEntry(owner)); !isFull(err) {
		t.Fatalf("checkout must not open capacity to other requests: %v", err)
	}
	r.slot.release()
	if _, err := aeonContinuationAccount(owner, body(old)); err != nil {
		t.Fatalf("full store did not restore the original ID: %v", err)
	}
	r, err = aeonLookupContinuation(owner, body(old), 8, "cred")
	if err != nil {
		t.Fatal(err)
	}
	defer r.slot.release()
	r.slot.beginReply()
	if err := r.slot.saveChat(next, newEntry(owner)); err != nil {
		t.Fatalf("continuation could not reuse its reservation at capacity: %v", err)
	}
	if _, err := aeonContinuationAccount(owner, body(old)); err == nil {
		t.Fatal("old chat ID survived a completed follow-up")
	}
	if _, err := aeonContinuationAccount(owner, body(next)); err != nil {
		t.Fatalf("new chat ID was not saved: %v", err)
	}

	// Expired entries, unlike live ones, make room for a new chat.
	aeonChatStore.Lock()
	aeonChatStore.entries[next].expires = time.Now().Add(-time.Second)
	aeonChatStore.Unlock()
	if err := aeonSaveChat(old, newEntry(owner)); err != nil {
		t.Fatalf("expired state was not pruned: %v", err)
	}
}

func TestAeonChatPreSendRetryButNoReplayAfterAdd(t *testing.T) {
	const owner int64 = 710102
	var resumes, attaches, adds atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		if gjson.GetBytes(b, "request.threadId").String() != "H" {
			t.Error("follow-up used the wrong thread")
		}
		switch gjson.GetBytes(b, "method").String() {
		case aeonMethodResume:
			if resumes.Add(1) == 1 {
				http.Error(w, "resume failed", http.StatusBadGateway)
				return
			}
			io.WriteString(w, `{"thread":{"id":"H"}}`)
		case aeonMethodAttach:
			if attaches.Add(1) == 1 {
				http.Error(w, "attach failed", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
		case aeonMethodAddMessage:
			adds.Add(1)
			http.Error(w, "unconfirmed AddUserMessage", http.StatusBadGateway)
		default:
			t.Error("unexpected upstream RPC")
		}
	}))
	defer srv.Close()
	acc := newAeonTestAccount(srv.URL)
	id := aeonChatPrefix + randomAeonID()
	p := &aeonParked{owner: owner, account: acc.DBID, credential: aeonStandbyKey(acc.AeonConfig(), "", nil), thread: "H", turn: "T", model: "m"}
	if err := aeonSaveChat(id, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		aeonChatStore.Lock()
		defer aeonChatStore.Unlock()
		delete(aeonChatStore.entries, id)
	})
	expiry := p.expires
	body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"next"}`, id))
	for i, want := range []int{http.StatusBadGateway, http.StatusBadGateway, http.StatusBadGateway, http.StatusBadRequest} {
		resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), owner), acc, body, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("attempt %d: got %d, want %d: %s", i+1, resp.StatusCode, want, raw)
		}
		if i < 2 {
			if account, err := aeonContinuationAccount(owner, body); adds.Load() != 0 || err != nil || account != acc.DBID || !p.expires.Equal(expiry) {
				t.Fatalf("pre-send failure lost the original continuation: account=%d adds=%d err=%v", account, adds.Load(), err)
			}
		}
	}
	if resumes.Load() != 3 || attaches.Load() != 2 || adds.Load() != 1 {
		t.Fatalf("unexpected RPC counts: Resume=%d Attach=%d Add=%d", resumes.Load(), attaches.Load(), adds.Load())
	}
}

func TestAeonToolOutputRoutingAndLargeText(t *testing.T) {
	const owner int64 = 710103
	key := aeonChatPrefix + randomAeonID()
	p := &aeonParked{owner: owner, account: 8, credential: "cred", calls: []aeonPendingCall{{id: "ordinary"}, {id: "custom", custom: true}}}
	if err := (*aeonParkSlot)(nil).park(key, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		aeonParkStore.Lock()
		defer aeonParkStore.Unlock()
		delete(aeonParkStore.entries, key)
	})
	makeBody := func(id, status, text1, text2 string) []byte {
		first, _ := json.Marshal(text1)
		second, _ := json.Marshal(text2)
		return []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"custom_tool_call_output","call_id":"custom","status":%s,"output":[{"type":"input_text","text":%s}]},{"type":"function_call_output","call_id":"ordinary","status":"completed","output":%s}]}`, id, status, second, first))
	}
	for _, invalid := range []struct {
		owner, account int64
		credential     string
		body           []byte
	}{
		{owner + 1, 8, "cred", makeBody(key, `"incomplete"`, "a", "b")},
		{owner, 9, "cred", makeBody(key, `"incomplete"`, "a", "b")},
		{owner, 8, "other", makeBody(key, `"incomplete"`, "a", "b")},
		{owner, 8, "cred", makeBody(aeonChatPrefix+randomAeonID(), `"incomplete"`, "a", "b")},
		{owner, 8, "cred", makeBody(key, `"in_progress"`, "a", "b")},
		{owner, 8, "cred", makeBody(key, `"failed"`, "a", "b")},
		{owner, 8, "cred", makeBody(key, `null`, "a", "b")},
		{owner, 8, "cred", []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"ordinary message"}`, key))},
	} {
		if r, err := aeonLookupContinuation(invalid.owner, invalid.body, invalid.account, invalid.credential); r != nil || err == nil {
			t.Fatalf("invalid continuation was accepted or classified as a new transcript: %s", invalid.body)
		}
	}
	changeEffort := strings.Replace(string(makeBody(key, `"incomplete"`, "a", "b")), `"input":`, `"reasoning":{"effort":"high"},"input":`, 1)
	if _, err := aeonLookupContinuation(owner, []byte(changeEffort), 8, "cred"); err == nil {
		t.Fatal("accepted effort change on admitted turn")
	}
	const oldMiB = 1 << 20
	text1 := strings.Repeat("quoted \"\\\n<", oldMiB/4)
	text2 := strings.Repeat("z", oldMiB+1)
	r, err := aeonLookupContinuation(owner, makeBody(key, `"incomplete"`, text1, text2), 8, "cred")
	if err != nil {
		t.Fatal(err)
	}
	defer r.slot.release()
	if r.chat || len(r.answers) != 2 || r.answers[0].failed || !r.answers[1].failed || !r.answers[1].custom {
		t.Fatal("wrong routing, answer order, or tool status")
	}
	for i, want := range []string{text1, text2} {
		if got := r.answers[i].values[0].(map[string]any)["inputText"].(map[string]any)["text"].(string); got != want {
			t.Fatalf("tool text %d not preserved: got %d bytes, want %d", i, len(got), len(want))
		}
	}
}

func TestAeonToolOutputUsesSharedImageBudget(t *testing.T) {
	const owner int64 = 710104
	key := aeonChatPrefix + randomAeonID()
	p := &aeonParked{owner: owner, account: 8, credential: "cred", calls: []aeonPendingCall{{id: "one"}, {id: "two"}}}
	if err := (*aeonParkSlot)(nil).park(key, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		aeonParkStore.Lock()
		defer aeonParkStore.Unlock()
		delete(aeonParkStore.entries, key)
	})
	img := image.NewGray(image.Rect(0, 0, 1100, 1100))
	_, _ = rand.New(rand.NewSource(17)).Read(img.Pix)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	if len(url) <= 1<<20 || 2*len(url)+1024 >= aeonInputMaxWire || 3*len(url) <= aeonInputMaxWire {
		t.Fatalf("fixture no longer crosses intended wire limits: %d bytes per image", len(url))
	}
	part := func(url string) string { return fmt.Sprintf(`{"type":"input_image","image_url":%q}`, url) }
	body := func(one, two string) []byte {
		return []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"one","output":[%s]},{"type":"function_call_output","call_id":"two","output":[%s]}]}`, key, one, two))
	}
	imagePart := part(url)
	if _, err := aeonLookupContinuation(owner, body(part("https://example.invalid/image.png"), `"text"`), 8, "cred"); err == nil || !strings.Contains(err.Error(), "inline base64") {
		t.Fatalf("remote image was not rejected: %v", err)
	}
	twoRPCs, err := aeonLookupContinuation(owner, body(imagePart, imagePart+","+imagePart), 8, "cred")
	if err != nil {
		t.Fatalf("independent RPCs were charged against a single wire budget: %v", err)
	}
	for _, answer := range twoRPCs.answers {
		for _, value := range answer.values {
			if value.(map[string]any)["inputImage"].(map[string]any)["imageUrl"] != url {
				t.Fatal("resized an image in an answer that already fits")
			}
		}
	}
	twoRPCs.slot.release()
	// Charge text and images together inside the actual tool-answer RPC.
	mixed := body(imagePart, `"`+strings.Repeat("x", aeonInputMaxWire)+`",`+imagePart)
	if _, err := aeonLookupContinuation(owner, mixed, 8, "cred"); !errors.Is(err, errAeonImageBudget) {
		t.Fatalf("accepted an oversized mixed answer: %v", err)
	}
	r, err := aeonLookupContinuation(owner, body(imagePart, `"before",`+imagePart+`,"after"`), 8, "cred")
	if err != nil {
		t.Fatal(err)
	}
	defer r.slot.release()
	if len(r.answers) != 2 || len(r.answers[0].values) != 1 || len(r.answers[1].values) != 3 {
		t.Fatal("tool output parts were lost")
	}
	for i := range r.answers {
		part := r.answers[i].values[i].(map[string]any)
		if image, _ := part["inputImage"].(map[string]any); image["imageUrl"] != url {
			t.Fatalf("answer %d: inline image was altered or dropped", i)
		}
	}
}
