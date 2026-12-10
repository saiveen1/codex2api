package proxy

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAeonBatchRecoverySkipsUncertainReplies(t *testing.T) {
	dir := t.TempDir()
	original := aeonParkStore
	t.Cleanup(func() { aeonParkStore = original })
	reload := func() {
		t.Helper()
		store := newAeonContinuationStore()
		if err := store.loadPending(dir); err != nil {
			t.Fatal(err)
		}
		aeonParkStore = store
	}
	reload()
	const owner = 710204
	key := aeonChatPrefix + randomAeonID()
	p := &aeonParked{
		owner: owner, account: 8, credential: "cred", thread: "H", turn: "T",
		calls: []aeonPendingCall{{id: "a", request: "r1"}, {id: "b", request: "r2"}, {id: "c", request: "r3"}},
	}
	if err := (*aeonParkSlot)(nil).park(key, p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		aeonParkStore.Lock()
		defer aeonParkStore.Unlock()
		delete(aeonParkStore.entries, key)
	})
	body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[
		{"type":"function_call_output","call_id":"c","output":"three"},
		{"type":"function_call_output","call_id":"a","output":"one"},
		{"type":"function_call_output","call_id":"b","output":"two"}]}`, key))

	var sent []string
	cfg := newAeonTestAccount("http://asb.test").AeonConfig()
	client := &http.Client{Transport: aeonFastRoundTripper(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		header := make(http.Header)
		switch gjson.GetBytes(raw, "method").String() {
		case aeonMethodAttach:
			header.Set("Content-Type", "application/x-ndjson")
			var stream strings.Builder
			writeAeonFastCompleted(&stream, "T")
			return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(stream.String()))}, nil
		case aeonMethodRespond:
			id := gjson.GetBytes(raw, "request.requestId").String()
			value := gjson.GetBytes(raw, "request.result.dynamicToolCallResponse.contentItems.values.0.inputText.text").String()
			sent = append(sent, id+"="+value)
			if id != "r1" {
				return nil, io.ErrUnexpectedEOF
			}
		default:
			return nil, fmt.Errorf("unexpected RPC")
		}
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}

	for attempt, wantRemaining := range []int{3, 1, 0} {
		if attempt > 0 {
			reload()
			changed := []byte(strings.Replace(string(body), "three", "changed", 1))
			if _, err := aeonLookupContinuation(owner, changed, 8, "cred"); err == nil {
				t.Fatal("retry accepted changed batch")
			}
			if _, err := aeonLookupContinuation(owner, body, 8, "wrong"); err == nil {
				t.Fatal("retry accepted changed credential")
			}
		}
		r, err := aeonLookupContinuation(owner, body, 8, "cred")
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer r.slot.release()
			if len(r.answers) != wantRemaining {
				t.Fatalf("attempt %d has %d remaining replies, want %d", attempt, len(r.answers), wantRemaining)
			}
			if attempt > 0 && r.interruptedUsage["output_tokens"] != int64(attempt) {
				t.Fatalf("lost unpublished usage on attempt %d: %v", attempt, r.interruptedUsage)
			}
			if wantRemaining == 0 {
				if _, err := executeAeonTurn(t.Context(), client, cfg, "m", "", nil, nil, nil, r, nil); err != nil {
					t.Fatal(err)
				}
				if err := r.allowReadRetry(); err != errAeonContinuation {
					t.Fatalf("consumed retry was restored: %v", err)
				}
				return
			}
			if _, err := executeAeonTurn(t.Context(), client, cfg, "m", "", nil, nil, nil, r, nil); err == nil {
				t.Fatal("expected uncertain transport outcome")
			}
			r.interruptedUsage = map[string]any{"output_tokens": int64(attempt + 1)}
			if err := r.allowReadRetry(); err != nil {
				t.Fatal(err)
			}
		}()
	}
	reload()
	if aeonParkStore.entries[key] != nil {
		t.Fatal("completed batch survived restart")
	}
	if want := []string{"r1=one", "r2=two", "r3=three"}; !slices.Equal(sent, want) {
		t.Fatalf("sent %v, want %v", sent, want)
	}
}
