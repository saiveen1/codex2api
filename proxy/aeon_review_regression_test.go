package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestAeonPreOutputTransportErrorRedacted(t *testing.T) {
	resp, _ := aeonErrorResponse(&url.Error{Op: "POST", URL: "https://private.invalid/rpc?sensitive=sentinel", Err: errors.New("private detail")})
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 502 || strings.Contains(string(b), "private") || strings.Contains(string(b), "sentinel") {
		t.Fatal("transport error exposed private details")
	}
}

func TestAeonFailedTerminalCannotBeResumed(t *testing.T) {
	const owner = 720406
	chunk := aeonTurnFixtureDelta("turn_1", "item", strings.Repeat("\x01", 512<<10))
	chunk = strings.ReplaceAll(chunk, `\x01`, `\u0001`)
	srv, _ := fakeASBServer(t, strings.Repeat(chunk+"\n", 3)+`{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1"}}}}}}`)
	resp, err := executeAeonResponsesRequest(withAeonOwner(t.Context(), owner), newAeonTestAccount(srv.URL), []byte(`{"input":"hi","stream":true}`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	id := ""
	failed := false
	err = ReadSSEStreamWithEvent(resp.Body, func(event string, b []byte) bool {
		switch event {
		case "response.created":
			id = gjson.GetBytes(b, "response.id").String()
		case "response.completed":
			t.Error("oversize terminal reported success")
		case "response.failed":
			failed = true
		}
		return true
	})
	if err != nil || id == "" || !failed {
		t.Fatalf("id=%q failed=%v err=%v", id, failed, err)
	}
	if _, e := aeonContinuationAccount(owner, []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"next"}`, id))); e == nil {
		t.Fatal("oversized terminal published a usable ID")
	}
}

func TestAeonFullChatStoreDeliversConsumedToolAnswer(t *testing.T) {
	const owner = 720407
	// Isolated instance-local chat store, scoped to this non-parallel test.
	old := aeonChatStore
	aeonChatStore = newAeonContinuationStore()
	defer func() { aeonChatStore = old }()
	for range aeonParkCapacity {
		aeonChatStore.entries[randomAeonID()] = &aeonParked{expires: time.Now().Add(time.Minute)}
	}
	var submitted atomic.Int32
	_, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", "finished"))
		fmt.Fprintln(w, aeonTurnFixtureDone)
	}, func(m string, _ gjson.Result) {
		if m == aeonMethodRespond {
			submitted.Add(1)
		}
	})
	acc := newAeonTestAccount(cfg.GRPCURL)
	id := aeonChatPrefix + randomAeonID()
	p := &aeonParked{owner: owner, account: acc.DBID, model: "m", thread: "thread", turn: "current", credential: aeonStandbyKey(acc.AeonConfig(), "", nil), calls: []aeonPendingCall{{id: "c", request: "r"}}}
	if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
		t.Fatal(err)
	}
	defer func() { aeonParkStore.Lock(); defer aeonParkStore.Unlock(); delete(aeonParkStore.entries, id) }()
	body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"model":"m","input":[{"type":"function_call_output","call_id":"c","output":"ok"}],"stream":true}`, id))
	resp, e := executeAeonResponsesRequest(withAeonOwner(t.Context(), owner), acc, body, "", nil)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	done := false
	e = ReadSSEStreamWithEvent(resp.Body, func(ev string, data []byte) bool {
		if ev == "response.completed" {
			r := gjson.GetBytes(data, "response")
			done = r.Get("store").Type == gjson.False && r.Get("metadata.asb_continuation").Str == "not_saved_capacity" && r.Get("output.0.content.0.text").Str == "finished"
		}
		return true
	})
	if e != nil || !done || submitted.Load() != 1 {
		t.Fatalf("done=%v submissions=%d err=%v", done, submitted.Load(), e)
	}
	if _, e := aeonContinuationAccount(owner, body); e == nil {
		t.Fatal("consumed tool output was replayable")
	}
}
