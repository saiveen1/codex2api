package proxy

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAeonDeliveryRecovery(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				calls.Add(1)
				switch gjson.GetBytes(raw, "method").String() {
				case aeonMethodAttach:
					w.Header().Set("Content-Type", "application/x-ndjson")
					fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T","itemId":"a","delta":"complete answer"}}}}}`)
					fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T"}}}}}}`)
				case aeonMethodRespond:
					fmt.Fprint(w, "{}")
				default:
					t.Error("unexpected upstream request")
				}
			}))
			defer srv.Close()
			acc := newAeonTestAccount(srv.URL)
			id := randomAeonID()
			p := &aeonParked{owner: 7781, account: acc.DBID, credential: aeonStandbyKey(acc.AeonConfig(), "", nil),
				thread: "H", turn: "T", model: "gpt-6.1-terra", calls: []aeonPendingCall{{id: "c", request: "r"}}}
			if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
				t.Fatal(err)
			}
			body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"stream":%t,"store":false,"input":[{"type":"function_call_output","call_id":"c","output":"ok"}]}`, id, stream))
			post := func() *http.Response {
				t.Helper()
				resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), p.owner), acc, body, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { resp.Body.Close() })
				return resp
			}
			resp := post()
			var original bytes.Buffer
			if resp.StatusCode != 200 {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("continuation HTTP %d: %s", resp.StatusCode, raw)
			}
			reader, closed := io.Pipe()
			reader.Close()
			defer closed.Close()
			if stream {
				if _, err := io.Copy(&original, resp.Body); err != nil {
					t.Fatal(err)
				}
				if aeonDeliveryAccount(p.owner, body) != 0 {
					t.Fatal("reading to EOF incorrectly enabled a replay")
				}
				aeonDeliveryFailed(resp) // downstream flush after EOF
			} else if _, err := io.Copy(io.MultiWriter(&original, closed), resp.Body); err == nil {
				t.Fatal("missing error copying original JSON to closed destination")
			}
			if !bytes.Contains(original.Bytes(), []byte("complete answer")) {
				t.Fatal("missing answer", original.String())
			}
			if aeonDeliveryAccount(p.owner, body) != acc.DBID || aeonDeliveryAccount(p.owner+1, body) != 0 {
				t.Fatal("retry routed to wrong identity")
			}
			key := aeonDeliveryKey{p.owner, acc.DBID, p.credential, "", sha256.Sum256(body)}
			for _, alter := range []func(*aeonDeliveryKey){
				func(k *aeonDeliveryKey) { k.owner++ }, func(k *aeonDeliveryKey) { k.account++ },
				func(k *aeonDeliveryKey) { k.credential += "changed" }, func(k *aeonDeliveryKey) { k.tier += "changed" },
				func(k *aeonDeliveryKey) { k.request[0] ^= 1 },
			} {
				wrong := key
				alter(&wrong)
				if wrong.take() != nil {
					t.Fatal("retry accepted a modified identity or request")
				}
			}
			replay := post()
			if !aeonDeliveryReplayed(replay) {
				t.Fatal("missing billing replay marker")
			}
			if _, err := io.Copy(closed, replay.Body); err == nil {
				t.Fatal("missing downstream error")
			}
			last := post()
			raw, err := io.ReadAll(last.Body)
			if err != nil || !aeonDeliveryReplayed(last) || !bytes.Equal(raw, original.Bytes()) {
				t.Fatalf("incomplete replay: %v, %s", err, raw)
			}
			if aeonDeliveryAccount(p.owner, body) != 0 || calls.Load() != 2 {
				t.Fatal("delivery remained claimable or repeated an upstream RPC", calls.Load())
			}
		})
	}
}
