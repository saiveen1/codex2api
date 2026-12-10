package proxy

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAeonResponsesHandlerLongTextHistory(t *testing.T) {
	// Cross the old cumulative text limit at item 468, content part 1, then
	// continue beyond 1024 items+parts and the 3.75 MiB / 8 MiB byte limits.
	const last = 520
	var body bytes.Buffer
	body.Grow(9 << 20)
	want := sha256.New()
	var shortDigest []byte
	var shortEnd int
	body.WriteString(`{"model":"gpt-6.2-sol","stream":false,"store":false,"input":[`)
	head, tail := "synthetic-history-head", "synthetic-history-tail"
	small, large := strings.Repeat("x", 2048), strings.Repeat("y", 148<<10)
	for i := 0; i <= last; i++ {
		role, kind := "user", "input_text"
		if i%2 != 0 {
			role, kind = "assistant", "output_text"
		}
		if i > 0 {
			body.WriteByte(',')
			io.WriteString(want, "\n\n")
		}
		if role == "assistant" {
			io.WriteString(want, "[assistant]\n")
		}
		text := fmt.Sprintf("turn-%d:%s", i, small)
		if i == 0 {
			text = head + text
		}
		fmt.Fprintf(&body, `{"type":"message","role":%q,"content":[{"type":%q,"text":%q}`, role, kind, text)
		io.WriteString(want, text)
		if i >= 468 {
			part := large
			if i == 468 || i == last {
				part += tail
			}
			fmt.Fprintf(&body, `,{"type":%q,"text":%q}`, kind, part)
			io.WriteString(want, "\n")
			io.WriteString(want, part)
		}
		body.WriteString(`]}`)
		if i == 468 {
			shortDigest, shortEnd = want.Sum(nil), body.Len()
		}
	}
	body.WriteString(`]}`)
	if body.Len() <= 8<<20 {
		t.Fatal("fixture no longer crosses the old body cap")
	}
	var adds atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch gjson.GetBytes(raw, "method").String() {
		case aeonMethodPrewarm:
			fmt.Fprint(w, `{"thread":{"id":"long-history-thread"}}`)
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			// Attach can replay the user input as one NDJSON frame. Its size is
			// independent of the model's assistant output budget.
			fmt.Fprintf(w, `{"result":{"notification":{"itemCompleted":{"params":{"turnId":"long-turn","item":{"userMessage":{"text":%q}}}}}}}`+"\n", strings.Repeat("x", (1<<20)+1))
			fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"long-turn","itemId":"text","delta":"history received"}}}}}`)
			fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"long-turn"}}}}}}`)
		case aeonMethodAddMessage:
			digest := want.Sum(nil)
			if adds.Add(1) == 1 {
				digest = shortDigest
			}
			text := gjson.GetBytes(raw, "request.input.values.0.text.text").String()
			sum := sha256.Sum256([]byte(text))
			if !strings.HasPrefix(text, head) || !strings.HasSuffix(text, tail) || !bytes.Equal(sum[:], digest) {
				t.Errorf("upstream did not receive the complete ordered transcript (%d text bytes)", len(text))
			}
			fmt.Fprint(w, `{"turn":{"id":"long-turn"}}`)
		default:
			t.Error("unexpected mock ASB method")
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	router, db, store, group, owner := newAeonMessagesTestRouter(t, 0)
	addAeonMessagesTestAccount(t, db, store, server.URL, group, true, owner)
	short := io.MultiReader(bytes.NewReader(body.Bytes()[:shortEnd]), strings.NewReader(`]}`))
	for i, data := range []io.Reader{short, bytes.NewReader(body.Bytes())} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", data)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+aeonMessagesTestKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || adds.Load() != int32(i+1) || !strings.Contains(rec.Body.String(), "history received") {
			t.Fatalf("long transcript %d: status %d, AddUserMessage calls %d, response %.500s", i, rec.Code, adds.Load(), rec.Body.Bytes())
		}
	}
}
