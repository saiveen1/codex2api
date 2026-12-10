package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type aeonDisconnectedWriter struct{ *httptest.ResponseRecorder }

func (aeonDisconnectedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestAeonReceiptRecoveryThroughDelivery(t *testing.T) {
	oldPark, oldChat := aeonParkStore, aeonChatStore
	defer func() { aeonParkStore, aeonChatStore = oldPark, oldChat }()
	reset := func() { aeonParkStore, aeonChatStore = newAeonContinuationStore(), newAeonContinuationStore() }
	reset()
	path := filepath.Join(t.TempDir(), "handoff")
	if err := LoadAeonHandoff(path); err != nil {
		t.Fatal(err)
	}
	var attaches atomic.Int32
	var mu sync.Mutex
	var received []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch gjson.GetBytes(raw, "method").Str {
		case aeonMethodRespond:
			id := gjson.GetBytes(raw, "request.requestId").String()
			value := gjson.GetBytes(raw, "request.result.dynamicToolCallResponse.contentItems.values.0.inputText.text").Str
			mu.Lock()
			received = append(received, id+"="+value)
			mu.Unlock()
			if id == "r2" {
				w.Header().Set("Content-Length", "64")
				return
			}
			io.WriteString(w, "{}")
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			if attaches.Add(1) > 1 {
				fmt.Fprintln(w, aeonTurnFixtureDelta("T", "m", "complete original answer"))
				fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T"}}}}}}`)
			}
		default:
			t.Error("unexpected upstream method")
		}
	}))
	defer srv.Close()

	acc := newAeonTestAccount(srv.URL)
	id := randomAeonID()
	p := &aeonParked{owner: 27, account: acc.DBID, credential: aeonStandbyKey(acc.AeonConfig(), "", nil), model: "m", thread: "H", turn: "T"}
	var outputs []string
	for i := 1; i <= 3; i++ {
		call := fmt.Sprintf("c%d", i)
		p.calls = append(p.calls, aeonPendingCall{id: call, request: fmt.Sprintf("r%d", i)})
		outputs = append(outputs, fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"v%d"}`, call, i))
	}
	if err := (*aeonParkSlot)(nil).park(id, p); err != nil {
		t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"previous_response_id":%q,"store":false,"input":[%s]}`, id, strings.Join(outputs, ",")))
	post := func(status int) *http.Response {
		t.Helper()
		resp, err := ExecuteAeonResponsesRequest(withAeonOwner(t.Context(), 27), acc, body, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != status {
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("status %d want %d: %s", resp.StatusCode, status, raw)
		}
		return resp
	}
	post(502).Body.Close()
	if err := SaveAeonHandoff(path); err != nil {
		t.Fatal(err)
	}
	reset()
	if err := LoadAeonHandoff(path); err != nil {
		t.Fatal(err)
	}
	resp := post(200)
	original, err := io.ReadAll(resp.Body)
	if err != nil || gjson.GetBytes(original, "output.0.content.0.text").Str != "complete original answer" {
		t.Fatalf("answer %s err %v", original, err)
	}
	disconnected, _ := gin.CreateTestContext(aeonDisconnectedWriter{httptest.NewRecorder()})
	disconnected.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if err := writeAeonResponseData(disconnected, resp, "application/json", original); err != io.ErrClosedPipe {
		t.Fatalf("missing downstream error: %v", err)
	}
	resp.Body.Close()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if account, rejected := aeonHTTPContinuationAccount(c, 27, body); rejected || account != acc.DBID {
		t.Fatal("router rejected original delivery retry")
	}
	retry := post(200)
	copy, err := io.ReadAll(retry.Body)
	retry.Body.Close()
	if err != nil || string(original) != string(copy) || !aeonDeliveryReplayed(retry) {
		t.Fatal("failed to recover exact original response")
	}
	post(400).Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(received, []string{"r1=v1", "r2=v2", "r3=v3"}) || attaches.Load() != 2 {
		t.Fatalf("received %v, attaches %d", received, attaches.Load())
	}
	t.Logf("upstream results %v, attaches %d, original answer recovered byte-for-byte", received, attaches.Load())
}
