package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAeonToolReceiptAcrossProcesses(t *testing.T) {
	if phase := os.Getenv("ASB_TEST_PROCESS_PHASE"); phase != "" {
		dir := os.Getenv("ASB_TEST_VOLUME")
		if err := LoadAeonHandoff(filepath.Join(dir, "handoff")); err != nil {
			t.Fatal(err)
		}
		body := []byte(`{"model":"gpt-6-astra","input":"use lookup","tools":[{"type":"function","name":"lookup"}]}`)
		cache := filepath.Join(dir, "client-request")
		if phase != "issue" {
			var err error
			body, err = os.ReadFile(cache)
			if err != nil {
				t.Fatal(err)
			}
		}
		resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), 19), newAeonTestAccount(os.Getenv("ASB_TEST_UPSTREAM")), body, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		switch phase {
		case "issue":
			call := gjson.GetBytes(raw, "output.0.call_id").String()
			if resp.StatusCode != 200 || call == "" {
				t.Fatalf("missing tool handle: %s", raw)
			}
			input := fmt.Sprintf(`{"model":"gpt-6-astra","input":[{"type":"function_call_output","call_id":%q,"output":"verified"}]}`, call)
			if err := os.WriteFile(cache, []byte(input), 0600); err != nil {
				t.Fatal(err)
			}
		case "pre-send":
			if resp.StatusCode != 502 {
				t.Fatalf("expected pre-send Attach failure: %s", raw)
			}
		case "resume":
			if resp.StatusCode != 200 || gjson.GetBytes(raw, "output.0.content.0.text").String() != "finished" {
				t.Fatalf("resume failed: %s", raw)
			}
		case "duplicate":
			if resp.StatusCode != 400 {
				t.Fatalf("consumed handle accepted: %s", raw)
			}
		}
		return // process exits without SaveAeonHandoff
	}

	var adds, attaches, answers atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(raw, "method").String() {
		case aeonMethodPrewarm:
			io.WriteString(w, `{"thread":{"id":"H"}}`)
		case aeonMethodAddMessage:
			adds.Add(1)
			io.WriteString(w, `{"turn":{"id":"T"}}`)
		case aeonMethodAttach:
			n := attaches.Add(1)
			if n == 2 {
				http.Error(w, "offline", 502)
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			if n == 1 {
				fmt.Fprintln(w, `{"result":{"serverRequest":{"itemToolCall":{"id":"r","params":{"turnId":"T","tool":"lookup","arguments":{}}}}}}`)
			} else {
				fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T","itemId":"last","delta":"finished"}}}}}`)
				fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T"}}}}}}`)
			}
		case aeonMethodRespond:
			answers.Add(1)
			if gjson.GetBytes(raw, "request.requestId").String() != "r" || gjson.GetBytes(raw, "request.result.dynamicToolCallResponse.contentItems.values.0.inputText.text").String() != "verified" {
				t.Error("wrong upstream receipt")
			}
			io.WriteString(w, "{}")
		default:
			t.Errorf("unexpected RPC")
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	for _, phase := range []string{"issue", "pre-send", "resume", "duplicate"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAeonToolReceiptAcrossProcesses$")
		cmd.Env = append(os.Environ(), "ASB_TEST_VOLUME="+dir, "ASB_TEST_UPSTREAM="+srv.URL, "ASB_TEST_PROCESS_PHASE="+phase)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", phase, err, out)
		}
	}
	if adds.Load() != 1 || attaches.Load() != 3 || answers.Load() != 1 {
		t.Fatalf("adds=%d attaches=%d answers=%d", adds.Load(), attaches.Load(), answers.Load())
	}
}
