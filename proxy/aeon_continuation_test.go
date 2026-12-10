package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestAeonParkedTurnRoundTrip(t *testing.T) {
	const declaration = `{"type":"additional_tools","name":"functions","tools":[{"type":"custom","name":"apply_patch"}]}`
	// Long client replays must remain verifiable without retaining one digest per item.
	const repeated = 600
	lateGate := make(chan struct{})
	const receiptFrame = `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":"T","tokenUsage":{"last":{"inputTokens":110,"outputTokens":7}}}}}}}`
	initialItems := strings.Repeat(`"prior",`, repeated) + `"hello",` + declaration + `,"world"`
	pngURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 255))
	const custom = `{"result":{"serverRequest":{"itemToolCall":{"id":{"integer":9007199254740993},"params":{"turnId":"T","callId":"same","namespace":"client_functions_2","tool":"apply_patch","arguments":{"input":"raw\ninput"}}}}}}`
	const fn = `{"result":{"serverRequest":{"itemToolCall":{"id":{"string":"r2"},"params":{"turnId":"T","callId":"same","tool":"lookup","arguments":{"n":9007199254740993}}}}}}`
	const before = `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T","itemId":"before","delta":"before"}}}}}`
	const after = `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T","itemId":"after","delta":"after"}}}}}`
	const done = `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T"}}}}}}`
	var adds, attaches, answers atomic.Int32
	const snapshot = `{"result":{"notification":{"itemCompleted":{"params":{"turnId":"T","item":{"agentMessage":{"id":"before","text":"before+suffix"}}}}}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := gjson.GetBytes(b, "request")
		switch gjson.GetBytes(b, "method").String() {
		case aeonMethodPrewarm:
			if req.Get("dynamicTools.values.2.namespace.name").String() != "client_functions_2" || req.Get("dynamicTools.values.2.namespace.tools.values.0.function.name").String() != "apply_patch" {
				t.Errorf("bad namespaced registration: %s", req.Raw)
			}
			io.WriteString(w, `{"thread":{"id":"H"}}`)
		case aeonMethodAddMessage:
			if !strings.Contains(req.Get("developerInstructions").String(), "functions -> client_functions_2") {
				t.Error("Terra did not receive the registered namespace alias")
			}
			if req.Get("input.values.0.text.text").String() != strings.Repeat("prior\n\n", repeated)+"hello\n\nworld" {
				t.Errorf("lost message or leaked declaration: %s", req.Raw)
			}
			adds.Add(1)
			io.WriteString(w, `{"turn":{"id":"T"}}`)
		case aeonMethodAttach:
			if req.Get("threadId").String() != "H" {
				t.Error("wrong thread")
			}
			n := attaches.Add(1)
			if n == 2 {
				http.Error(w, "attach failed", http.StatusBadGateway)
				return
			}
			if n == 3 {
				// Truncated HTTP body after a successful Attach. The executor
				// reads it only after both RespondServerRequest RPCs succeed.
				w.Header().Set("Content-Length", "256")
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			if n == 5 {
				fmt.Fprintln(w, strings.Replace(receiptFrame, "110", "15", 1))
				return // premature EOF after a fresh receipt
			}
			if n == 3 {
				return
			}
			if n == 1 {
				fmt.Fprintln(w, strings.Join([]string{before, custom, custom, fn}, "\n"))
				w.(http.Flusher).Flush()
				select {
				case <-lateGate:
					fmt.Fprintln(w, receiptFrame)
				case <-r.Context().Done():
				}
			} else if n == 4 {
				fmt.Fprintln(w, strings.Join([]string{receiptFrame, before, snapshot, strings.Replace(fn, `"r2"`, `"r3"`, 1)}, "\n"))
			} else {
				fmt.Fprintln(w, strings.Replace(receiptFrame, "110", "15", 1)) // replay
				fmt.Fprintln(w, strings.Replace(receiptFrame, "110", "23", 1))
				fmt.Fprintln(w, strings.Join([]string{before, strings.Replace(snapshot, "before+suffix", "before+suffix+last", 1), custom, fn, strings.Replace(after, `"turnId":"T"`, `"turnId":"old"`, 1), after, done}, "\n"))
			}
		case aeonMethodRespond:
			i := answers.Add(1)
			id := req.Get("requestId").String()
			value := req.Get("result.dynamicToolCallResponse.contentItems.values.0.inputText.text").String()
			success := req.Get("result.dynamicToolCallResponse.success")
			if req.Get("threadId").String() != "H" || !success.Exists() || success.Bool() != (i != 1) || i == 1 && (id != "9007199254740993" || value != "a") || i == 2 && (id != "r2" || value != "b") {
				t.Errorf("unexpected reply: %s", req.Raw)
			}
			if i == 2 {
				// ASB can publish model usage only after the tool returns.
				close(lateGate)
			}
			if i == 2 && req.Get("result.dynamicToolCallResponse.contentItems.values.1.inputImage.imageUrl").String() != pngURL {
				t.Error("missing validated image in tool response")
			}
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected RPC %s", gjson.GetBytes(b, "method").String())
		}
	}))
	defer srv.Close()
	acc := newAeonTestAccount(srv.URL)
	ctx := withAeonOwner(t.Context(), 73)
	post := func(body []byte, want int) []byte {
		t.Helper()
		resp, err := ExecuteAeonResponsesRequest(ctx, acc, body, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("got %d, want %d: %s", resp.StatusCode, want, raw)
		}
		return raw
	}
	park := post([]byte(`{"model":"gpt-6.1-terra","input":[`+initialItems+`],"tools":[{"type":"function","name":"client_functions"},{"type":"function","name":"lookup"}]}`), 200)
	firstPark := aeonParkStore.entries[gjson.GetBytes(park, "id").String()]
	if firstPark == nil || firstPark.late == nil {
		t.Fatal("no parked receipt reader")
	}
	items := gjson.GetBytes(park, "output").Array()
	if len(items) != 3 || items[0].Get("content.0.text").String() != "before" || items[1].Get("input").String() != "raw\ninput" || items[1].Get("type").String() != "custom_tool_call" || items[1].Get("name").String() != "apply_patch" || items[1].Get("namespace").String() != "functions" || items[2].Get("arguments").String() != `{"n":9007199254740993}` {
		t.Fatalf("bad parked response %s", park)
	}
	id1, id2 := items[1].Get("call_id").String(), items[2].Get("call_id").String()
	if id1 == id2 {
		t.Fatal("upstream reused ID escaped to client")
	}
	outputs := fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":[{"type":"input_text","text":"b"},{"type":"input_image","image_url":%q}]},{"type":"custom_tool_call_output","call_id":%q,"status":"incomplete","output":"a"}`, id2, pngURL, id1)
	// Non-message items can be interleaved with or follow a batch of replies.
	outputs = strings.Replace(outputs, `},{"type":"custom_tool_call_output"`, `},{"type":"reasoning","summary":[]},{"type":"custom_tool_call_output"`, 1)
	outputs += `,{"type":"additional_tools","tools":[]}`
	bare := []byte(`{"input":[` + outputs + `]}`)
	if id, err := aeonContinuationAccount(73, bare); err != nil || id != acc.DBID {
		t.Fatalf("affinity = %d %v", id, err)
	}
	for _, owner := range []int64{0, 74} {
		if _, err := aeonContinuationAccount(owner, bare); err == nil {
			t.Fatal("unauthorized continuation")
		}
	}
	for _, bad := range []string{strings.Replace(string(bare), pngURL, "http://127.0.0.1/not-allowed", 1), strings.Replace(string(bare), id2, id1, 1), strings.Replace(string(bare), "custom_tool_call_output", "function_call_output", 1), strings.Replace(string(bare), "input_text", "input_image", 1), `{"previous_response_id":"wrong","input":[` + outputs + `]}`, `{"input":["unexpected",` + outputs + `]}`} {
		post([]byte(bad), 400)
	}
	if answers.Load() != 0 {
		t.Fatal("rejected output reached server")
	}
	prefix := []string{strings.Repeat(`"prior",`, repeated) + `{"role":"user","content":"hello"}`, declaration, `"world"`}
	for _, it := range items {
		prefix = append(prefix, it.Raw)
	}
	// A client refreshes its inventory between execution and delivery: drop
	// one tool, keep lookup with a new description, and advertise a new tool.
	body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"tools":[{"type":"function","name":"lookup","description":"updated"},{"type":"function","name":"next_turn_only"}],"input":[%s,%s]}`, gjson.GetBytes(park, "id").String(), strings.Join(prefix, ","), outputs))
	if _, err := aeonContinuationAccount(73, []byte(strings.Replace(string(body), `"prior"`, `"edited"`, 1))); err != nil {
		t.Fatalf("ordinary conversation may be summarized: %v", err)
	}
	post([]byte(strings.Replace(string(body), `"name":"functions"`, `"name":"other"`, 1)), 400)
	post(body, http.StatusBadGateway)
	if answers.Load() != 0 || attaches.Load() != 2 {
		t.Fatal("failed Attach sent a reply or retried automatically")
	}
	secondPark := post(body, 200)
	<-firstPark.late.done
	if u := firstPark.late.usage; u == nil || u.TotalTokens != 117 {
		t.Fatal("missing late parked usage after a fast continuation", u)
	}
	if gjson.GetBytes(secondPark, "usage").IsObject() {
		t.Fatal("already collected tool receipt billed again")
	}
	if gjson.GetBytes(secondPark, "output.0.content.0.text").String() != "+suffix" {
		t.Fatalf("lost suffix at second park: %s", secondPark)
	}
	lastBody := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":"ok"}]}`, gjson.GetBytes(secondPark, "id").String(), gjson.GetBytes(secondPark, "output.1.call_id").String()))
	replay := func(parked []byte) []byte {
		var items []string
		for _, item := range gjson.GetBytes(parked, "output").Array() {
			items = append(items, item.Raw)
		}
		return []byte(strings.Replace(string(lastBody), `"input":[`, `"input":["Résumé",`+strings.Join(items, ",")+",", 1))
	}
	post(replay(park), 400)
	completed := post(replay(secondPark), 200)
	if gjson.GetBytes(completed, "usage.total_tokens").Int() != 52 {
		t.Fatalf("lost or duplicate usage on reattach: %s", completed)
	}
	if gjson.GetBytes(completed, "output.0.content.0.text").String() != "+lastafter" || gjson.GetBytes(completed, "output.#").Int() != 1 {
		t.Fatalf("stale frames escaped: %s", completed)
	}
	post(body, 400)
	if answers.Load() != 3 || adds.Load() != 1 || attaches.Load() != 6 {
		t.Fatalf("replayed RPC: replies=%d, adds=%d, attaches=%d", answers.Load(), adds.Load(), attaches.Load())
	}
}

func TestAeonToolRetryAfterUpstreamDisconnect(t *testing.T) {
	const delta = `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T","itemId":"m","delta":"answer"}}}}}`
	const done = `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T"}}}}}}`
	for _, mode := range []string{"partial_stream", "truncated_attach", "lost_reply_ack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var replies, attaches atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				switch gjson.GetBytes(raw, "method").String() {
				case aeonMethodRespond:
					if replies.Add(1) != 1 {
						t.Error("resent tool output")
					}
					if mode == "lost_reply_ack" {
						w.Header().Set("Content-Length", "64")
						return // request received, acknowledgment lost
					}
					io.WriteString(w, "{}")
				case aeonMethodAttach:
					n := attaches.Add(1)
					if n == 1 || mode == "truncated_attach" && n == 2 {
						w.Header().Set("Content-Length", "1024")
						w.Header().Set("Content-Type", "application/x-ndjson")
						w.(http.Flusher).Flush()
						if mode == "partial_stream" {
							fmt.Fprintln(w, `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":"T","tokenUsage":{"last":{"inputTokens":10,"outputTokens":7}}}}}}}`)
							fmt.Fprintln(w, delta)
						}
						return
					}
					w.Header().Set("Content-Type", "application/x-ndjson")
					fmt.Fprintln(w, delta)
					fmt.Fprintln(w, done)
				default:
					t.Error("unexpected upstream method")
				}
			}))
			defer srv.Close()
			acc := newAeonTestAccount(srv.URL)
			id := randomAeonID()
			p := &aeonParked{owner: 27, account: acc.DBID, credential: aeonStandbyKey(acc.AeonConfig(), "", nil),
				thread: "H", turn: "T", model: "gpt-6.2-astra", calls: []aeonPendingCall{{id: id, request: "R"}}}
			if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
				t.Fatal(err)
			}
			post := func(output string, status int) string {
				t.Helper()
				body := fmt.Appendf(nil, `{"store":false,"stream":true,"input":[{"type":"function_call_output","call_id":%q,"output":%q}]}`, id, output)
				res, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), 27), acc, body, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				raw, err := io.ReadAll(res.Body)
				if err != nil || res.StatusCode != status {
					t.Fatalf("status %d, want %d, err %v: %s", res.StatusCode, status, err, raw)
				}
				return string(raw)
			}
			if mode == "partial_stream" {
				if raw := post("receipt", 200); !strings.Contains(raw, "event: response.failed") {
					t.Fatal("expected a failure after streamed text")
				}
			} else {
				post("receipt", 502)
			}
			post("changed", 400)
			if raw := post("receipt", 200); !strings.Contains(raw, "event: response.completed") || !strings.Contains(raw, `"text":"answer"`) {
				t.Fatalf("missing recovered answer: %s", raw)
			} else if mode == "partial_stream" && !strings.Contains(raw, `"total_tokens":17`) {
				t.Fatalf("missing usage from the interrupted stream: %s", raw)
			}
			post("receipt", 400)
			if replies.Load() != 1 {
				t.Fatal("expected exactly one tool reply")
			}
		})
	}
}

func TestAeonParkClaimSingleUseAndExpiry(t *testing.T) {
	id := randomAeonID()
	p := &aeonParked{owner: 1, account: 2, credential: "cred", calls: []aeonPendingCall{{id: id, request: "7"}}}
	if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
		t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"input":[{"type":"function_call_output","call_id":%q,"output":""}]}`, id))
	if _, err := aeonLookupContinuation(1, body, 3, "cred"); err == nil {
		t.Fatal("accepted wrong account")
	}
	if _, err := aeonLookupContinuation(1, body, 2, "other"); err == nil {
		t.Fatal("accepted changed identity")
	}
	claimed := make(chan *aeonParkSlot, 16)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := aeonLookupContinuation(1, body, 2, "cred"); err == nil {
				wins.Add(1)
				claimed <- r.slot
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claims = %d", wins.Load())
	}
	(<-claimed).release()
	aeonParkStore.Lock()
	p.expires = time.Now().Add(-time.Second)
	aeonParkStore.Unlock()
	if _, err := aeonContinuationAccount(1, body); err == nil {
		t.Fatal("expired turn accepted")
	}
}

func TestAeonCustomSSE(t *testing.T) {
	r := &AeonResponsesResult{ToolCalls: []aeonToolCallItem{{CallID: "C", Name: "apply_patch", Namespace: "functions", Custom: true, Arguments: ""}}}
	raw := aeonResponsesSSE(r, "R", nil)
	seq := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if !json.Valid([]byte(payload)) || gjson.Get(payload, "sequence_number").Int() != int64(seq) {
			t.Fatal(line)
		}
		seq++
	}
	for _, want := range []string{"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", `"type":"custom_tool_call"`, `"input":""`, `"item_id":"ctc_C"`, `"namespace":"functions"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %q: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), "function_call") {
		t.Fatal("custom call changed kind")
	}
}

func TestAeonToolValidator(t *testing.T) {
	for _, body := range []string{`{"additional_tools":[]}`, `{"tools":[{"type":"web_search","name":"search"}]}`, `{"tools":[{"type":"namespace","tools":[]}]}`, `{"tool_choice":"required"}`, `{"tools":[{"type":"function","name":"x"},{"type":"custom","name":"x"}]}`, `{"tools":[{"type":"custom","name":"x","format":{"type":"grammar"}}]}`} {
		if validateAeonToolRequest([]byte(body)) == nil {
			t.Fatal(body)
		}
	}
}

func TestAeonResumeFailureGuards(t *testing.T) {
	for _, tc := range []struct {
		status int
		detail string
	}{{400, "thread access denied"}, {400, "thread not found"}, {400, "thread is archived"}, {400, "unknown thread"}, {401, "unauthorized"}, {403, "forbidden"}, {429, "rate limit"}, {502, "upstream unavailable"}} {
		if aeonMayAttachAfterResume(&AeonRPCError{Method: aeonMethodResume, HTTPStatus: tc.status, Message: tc.detail, Body: []byte(`{}`)}) {
			t.Fatalf("continued after %d %s", tc.status, tc.detail)
		}
	}
}

func TestAeonCompletedChatResume(t *testing.T) {
	var resumes, attaches, adds atomic.Int32
	pngURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 5))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := gjson.GetBytes(b, "request")
		switch gjson.GetBytes(b, "method").String() {
		case aeonMethodPrewarm:
			io.WriteString(w, `{"thread":{"id":"H"}}`)
		case aeonMethodResume:
			if req.Get("threadId").String() != "H" || !req.Get("wait").Bool() || req.Get("sharedAccess").Bool() {
				t.Error("unexpected Resume options")
			}
			if resumes.Add(1) == 1 {
				http.Error(w, `{"code":"INVALID_ARGUMENT","message":"ephemeral thread cannot resume from storage"}`, http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"thread":{"id":"H"}}`)
		case aeonMethodAttach:
			n := attaches.Add(1)
			if req.Get("threadId").String() != "H" || resumes.Load() != 0 {
				t.Error("ephemeral chat must attach directly to the original thread")
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			started := func(i int32) {
				fmt.Fprintf(w, `{"result":{"notification":{"turnStarted":{"params":{"threadId":"H","turn":{"id":"T%d"}}}}}}`+"\n", i)
			}
			delta := func(i int32) {
				fmt.Fprintf(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T%d","delta":"answer%d"}}}}}`+"\n", i, i)
			}
			done := func(i int32) {
				fmt.Fprintf(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T%d"}}}}}}`+"\n", i)
			}
			for i := int32(1); i < n; i++ {
				started(i)
				delta(i)
				done(i)
			} // full replay
			if n > 1 {
				fmt.Fprintln(w, `{"result":{"notification":{"turnStarted":{"params":{"threadId":"other","turn":{"id":"foreign"}}}}}}`)
				fmt.Fprintln(w, `{"result":{"notification":{"error":{"params":{"turnId":"old-unknown","willRetry":false}}}}}`)
				fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"delta":"unattributed"}}}}}`)
			}
			started(n)
			delta(n)
			done(n)
		case aeonMethodAddMessage:
			n := adds.Add(1)
			if attaches.Load() != n || req.Get("threadId").String() != "H" || req.Get("input.values.0.text.text").String() != fmt.Sprintf("ask%d", n) {
				t.Errorf("unexpected AddUserMessage: %s", req.Raw)
			}
			if n == 3 && req.Get("input.values.1.image.image.url").String() != pngURL {
				t.Error("missing follow-up image")
			}
			if n == 1 {
				io.WriteString(w, `{"turn":{"id":"T1"}}`)
			} else {
				io.WriteString(w, `{"admissionOutcome":"ADMISSION_OUTCOME_STARTED"}`)
			}
		default:
			t.Error("unexpected RPC on completed chat")
		}
	}))
	defer srv.Close()
	acc := newAeonTestAccount(srv.URL)
	post := func(owner int64, body string, want int) gjson.Result {
		t.Helper()
		resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), owner), acc, []byte(body), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("got %d, want %d: %s", resp.StatusCode, want, raw)
		}
		return gjson.ParseBytes(raw)
	}
	first := post(11, `{"input":"ask1","model":"m"}`, 200)
	id := first.Get("id").String()
	if !strings.HasPrefix(id, aeonChatPrefix) || first.Get("output.0.content.0.text").String() != "answer1" {
		t.Fatal("first turn not stored")
	}
	secondBody := fmt.Sprintf(`{"input":"ask2","previous_response_id":%q}`, id)
	if a, err := aeonContinuationAccount(11, []byte(secondBody)); err != nil || a != acc.DBID {
		t.Fatalf("wrong affinity: %d %v", a, err)
	}
	post(0, secondBody, 400)
	post(12, secondBody, 400)
	post(11, strings.Replace(secondBody, `"input"`, `"model":"other","input"`, 1), 400)
	post(11, strings.Replace(secondBody, `"input"`, `"tools":[{"type":"function","name":"new"}],"input"`, 1), 400)
	if resumes.Load() != 0 {
		t.Fatal("invalid claim reached ASB")
	}
	second := post(11, strings.Replace(secondBody, `"input"`, `"tools":[],"input"`, 1), 200)
	if second.Get("output.0.content.0.text").String() != "answer2" {
		t.Fatalf("received stale answer: %s", second.Raw)
	}
	post(11, secondBody, 400)
	third := post(11, fmt.Sprintf(`{"store":false,"previous_response_id":%q,"input":["ask3",{"type":"input_image","image_url":%q}]}`, second.Get("id").String(), pngURL), 200)
	if third.Get("output.0.content.0.text").String() != "answer3" || strings.HasPrefix(third.Get("id").String(), aeonChatPrefix) {
		t.Fatalf("store:false or stale turn: %s", third.Raw)
	}
	post(11, fmt.Sprintf(`{"input":"ask4","previous_response_id":%q}`, third.Get("id").String()), 400)
	if adds.Load() != 3 || attaches.Load() != 3 || resumes.Load() != 0 {
		t.Fatalf("RPCs replayed: add=%d attach=%d resume=%d", adds.Load(), attaches.Load(), resumes.Load())
	}
}

func TestAeonCompletedChatCheckout(t *testing.T) {
	key := aeonChatPrefix + randomAeonID()
	p := &aeonParked{owner: 7, account: 8, credential: "test", model: "m", thread: "H", turn: "T"}
	if err := aeonSaveChat(key, p); err != nil {
		t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"next"}`, key))
	for _, claim := range []struct {
		account  int64
		identity string
	}{{9, "test"}, {8, "changed"}} {
		if _, err := aeonLookupContinuation(7, body, claim.account, claim.identity); err == nil {
			t.Fatal("accepted mismatched account identity")
		}
	}
	expiry := p.expires
	claimed := make(chan *aeonParkSlot, 16)
	var wg sync.WaitGroup
	for i := 0; i < cap(claimed); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := aeonLookupContinuation(7, body, 8, "test"); err == nil {
				claimed <- r.slot
			}
		}()
	}
	wg.Wait()
	if len(claimed) != 1 {
		t.Fatalf("successful chat checkouts = %d", len(claimed))
	}
	slot := <-claimed
	if slot == nil {
		t.Fatal("chat checkout did not reserve a slot")
	}
	if _, err := aeonContinuationAccount(7, body); err == nil {
		t.Fatal("checked-out chat was visible to affinity lookup")
	}
	slot.release()
	r, err := aeonLookupContinuation(7, body, 8, "test")
	if err != nil || r.park != p || !r.park.expires.Equal(expiry) {
		t.Fatalf("release lost the conversation or refreshed its TTL: %v", err)
	}
	// Expiry while checked out must not be extended by a pre-send failure.
	aeonChatStore.Lock()
	p.expires = time.Now().Add(-time.Second)
	aeonChatStore.Unlock()
	r.slot.release()
	if _, err := aeonContinuationAccount(7, body); err == nil {
		t.Fatal("restored expired chat")
	}
}

func TestAeonParkSendFailureIsNotReplayed(t *testing.T) {
	const owner int64 = 709811
	var attaches, replies atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		switch gjson.GetBytes(b, "method").String() {
		case aeonMethodAttach:
			attaches.Add(1)
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(200)
		case aeonMethodRespond:
			replies.Add(1)
			http.Error(w, "unconfirmed reply", http.StatusBadGateway)
		default:
			t.Error("unexpected upstream RPC")
		}
	}))
	defer srv.Close()
	acc := newAeonTestAccount(srv.URL)
	id := randomAeonID()
	p := &aeonParked{owner: owner, account: acc.DBID, credential: aeonStandbyKey(acc.AeonConfig(), "", nil), thread: "H", turn: "T", model: "m", kinds: map[string]aeonToolKind{"foo": {name: "foo"}}, calls: []aeonPendingCall{{id: id, request: "r"}}}
	if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
		t.Fatal(err)
	}
	post := func(body string, want int) {
		t.Helper()
		resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), owner), acc, []byte(body), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("got %d, want %d: %s", resp.StatusCode, want, raw)
		}
	}
	answer := fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":"ok"}]}`, id, id)
	post(answer, 502)
	post(answer, 502) // The read-only retry also finds no terminal result.
	if attaches.Load() != 2 || replies.Load() != 1 {
		t.Fatal("expected two reads and one tool submission")
	}
}

func TestAeonParkPreSendFailuresKeepOriginalID(t *testing.T) {
	for _, badProxy := range []bool{true, false} {
		acc := newAeonTestAccount("http://localhost:1")
		ctx := withAeonOwner(t.Context(), 709815)
		cfg := acc.AeonConfig()
		if badProxy {
			cfg.ProxyURL = "://invalid"
		} else {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
		id := randomAeonID()
		p := &aeonParked{owner: 709815, account: acc.DBID, credential: aeonStandbyKey(cfg, "", nil), thread: "H", turn: "T", calls: []aeonPendingCall{{id: "c", request: "r"}}}
		if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
			t.Fatal(err)
		}
		expiry := p.expires
		body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"c","output":"ok"}]}`, id))
		resp, err := ExecuteAeonResponsesRequest(ctx, acc, body, cfg.ProxyURL, nil)
		if err != nil || resp.StatusCode < 400 {
			t.Fatal("expected pre-send failure", err)
		}
		resp.Body.Close()
		r, err := aeonLookupContinuation(p.owner, body, p.account, p.credential)
		if err != nil || r.park != p || p.expires != expiry {
			t.Fatalf("lost original entry or refreshed TTL: %v", err)
		}
		r.slot.beginReply()
		r.slot.release()
	}
}

func TestAeonTextPrefixRequiresProof(t *testing.T) {
	prefix := aeonTextPrefix{bytes: 2, sum: sha256.Sum256([]byte("AB"))}
	for _, tc := range []struct {
		id, text string
		snapshot bool
	}{
		{"item", "A", true}, {"item", "AXC", true}, {"item", "ABC", false}, {"", "ABC", true},
	} {
		if tail, err := prefix.suffix(tc.id, []byte(tc.text), tc.snapshot); err == nil || len(tail) != 0 {
			t.Fatal("accepted unverified suffix", tc)
		}
	}
	if tail, err := prefix.suffix("item", []byte("AB"), false); err != nil || len(tail) != 0 {
		t.Fatal("redelivered exact replay")
	}
}

func TestAeonParkGlobalReservationBound(t *testing.T) {
	const owner = 800000
	var ids []string
	defer func() {
		aeonParkStore.Lock()
		defer aeonParkStore.Unlock()
		for _, id := range ids {
			delete(aeonParkStore.entries, id)
		}
	}()
	for i := 0; i <= aeonParkCapacity; i++ {
		id := randomAeonID()
		err := (*aeonParkSlot)(nil).park(id, &aeonParked{owner: owner, account: 1})
		if err != nil {
			if e, ok := err.(*AeonRPCError); !ok || e.HTTPStatus != 429 {
				t.Fatalf("unexpected park error: %v", err)
			}
			break
		}
		ids = append(ids, id)
	}
	aeonParkStore.Lock()
	total := len(aeonParkStore.entries) + len(aeonParkStore.slots)
	aeonParkStore.Unlock()
	if len(ids) < 50 || total != aeonParkCapacity {
		t.Fatalf("global park accounting: allocated=%d total=%d", len(ids), total)
	}
	srv, _ := fakeASBServer(t, "")
	acc := newAeonTestAccount(srv.URL)
	resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), owner), acc, []byte(`{"input":"ping","tools":[{"type":"function","name":"foo"}],"store":false}`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("full park storage blocked non-parking call: %d", resp.StatusCode)
	}
}

func TestAeonFiftyConcurrentToolRequestsOneKey(t *testing.T) {
	const n = 50
	const owner = 709819
	var started atomic.Int32
	all := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(raw, "method").String() {
		case aeonMethodPrewarm:
			fmt.Fprintf(w, `{"thread":{"id":%q}}`, randomAeonID())
		case aeonMethodAddMessage:
			if started.Add(1) == n {
				close(all)
			}
			select {
			case <-all:
				fmt.Fprint(w, `{"turn":{"id":"T"}}`)
			case <-r.Context().Done():
			}
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			select {
			case <-all:
				fmt.Fprintln(w, `{"result":{"serverRequest":{"itemToolCall":{"id":{"string":"r"},"params":{"turnId":"T","tool":"foo","arguments":{}}}}}}`)
			case <-r.Context().Done():
			}
		}
	}))
	defer srv.Close()
	acc := newAeonTestAccount(srv.URL)
	creds := aeonStandbyKey(acc.AeonConfig(), "", nil)
	type result struct {
		id, call string
		err      error
	}
	results := make(chan result, n)
	for range n {
		go func() {
			resp, err := ExecuteAeonResponsesRequest(withAeonOwner(ctx, owner), acc, []byte(`{"tools":[{"type":"function","name":"foo"}],"input":"hello"}`), "", nil)
			if err != nil {
				results <- result{err: err}
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 {
				results <- result{err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, raw)}
				return
			}
			results <- result{id: gjson.GetBytes(raw, "id").String(), call: gjson.GetBytes(raw, "output.0.call_id").String()}
		}()
	}
	var saved []result
	for range n {
		r := <-results
		if r.err != nil || r.call == "" {
			t.Errorf("missing parked tool: %v", r.err)
		} else {
			saved = append(saved, r)
		}
	}
	if started.Load() != n {
		t.Errorf("only %d reached upstream", started.Load())
	}
	for _, r := range saved {
		body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":"ok"}]}`, r.id, r.call))
		resume, err := aeonLookupContinuation(owner, body, acc.DBID, creds)
		if err != nil {
			t.Fatal(err)
		}
		resume.slot.beginReply()
		resume.slot.release()
	}
}
