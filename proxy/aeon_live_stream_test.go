package proxy

import (
	"context"
	"fmt"
	"github.com/tidwall/gjson"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAeonStreamDeliversBeforeTerminal(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "completed"
		if fail {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			release := make(chan struct{})
			tail := `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn_1","status":"TURN_STATUS_COMPLETED"}}}}}}`
			if fail {
				tail = `{"result":{"notification":{"error":{"params":{"turnId":"turn_1","willRetry":false,"error":{"message":"private upstream text"}}}}}}`
			}
			srv, count := fakeASBServer(t, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"turn_1","itemId":"i1","delta":"你好"}}}}}`+"\n"+tail, func(rctx context.Context) {
				select {
				case <-release:
				case <-rctx.Done():
				}
			})
			resp, err := ExecuteAeonResponsesRequest(ctx, newAeonTestAccount(srv.URL), []byte(`{"model":"gpt-6.2-sol","stream":true,"input":"test"}`), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status=%d", resp.StatusCode)
			}
			var text, terminal string
			var seq int64
			err = ReadSSEStreamWithEvent(resp.Body, func(event string, data []byte) bool {
				r := gjson.ParseBytes(data)
				if got := r.Get("sequence_number").Int(); got != seq {
					t.Errorf("sequence = %d, want %d", got, seq)
				}
				seq++
				switch event {
				case "response.output_text.delta":
					if text == "" {
						close(release)
					}
					text += r.Get("delta").String()
				case "response.failed", "response.completed":
					terminal = event
					if strings.Contains(string(data), "private upstream text") {
						t.Error("upstream detail leaked")
					}
					return false
				}
				return true
			})
			if err != nil || text != "你好" || terminal != "response."+name || *count != 1 {
				t.Fatalf("text=%q terminal=%s adds=%d err=%v", text, terminal, *count, err)
			}
		})
	}
}

func TestAeonProgressAcrossOldTurnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: aeonFastRoundTripper(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			h := make(http.Header)
			var body io.ReadCloser
			switch gjson.GetBytes(b, "method").String() {
			case aeonMethodResume:
				body = io.NopCloser(strings.NewReader(`{"thread":{"id":"H"}}`))
			case aeonMethodAddMessage:
				body = io.NopCloser(strings.NewReader(`{"turn":{"id":"T"}}`))
			case aeonMethodAttach:
				h.Set("Content-Type", "application/x-ndjson")
				rd, wr := io.Pipe()
				body = rd
				go func() {
					defer wr.Close()
					for i := 0; i < 4; i++ {
						select {
						case <-r.Context().Done():
							_ = wr.CloseWithError(r.Context().Err())
							return
						case <-time.After(30 * time.Second):
						}
						if _, err := fmt.Fprintln(wr, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"T","itemId":"i","delta":"x"}}}}}`); err != nil {
							return
						}
					}
					_, _ = fmt.Fprintln(wr, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"T"}}}}}}`)
				}()
			default:
				t.Fatal("unexpected method")
			}
			return &http.Response{StatusCode: 200, Header: h, Body: body}, nil
		})}
		start := time.Now()
		r, err := executeAeonTurnWithTimeouts(t.Context(), client, newAeonTestAccount("http://asb.invalid").AeonConfig(), "m", "", []any{"hi"}, nil, nil, &aeonResume{chat: true, park: &aeonParked{thread: "H"}}, nil, 45*time.Second, 75*time.Second)
		if err != nil || r.Text != "xxxx" || time.Since(start) < 120*time.Second {
			t.Fatalf("elapsed=%v result=%v err=%v", time.Since(start), r, err)
		}
	})
}

func TestAeonStreamCloseCancelsTurn(t *testing.T) {
	done := make(chan struct{})
	resp, err := aeonRunStream(t.Context(), "r", "", func(ctx context.Context, s *aeonLiveStream) (*http.Response, error) {
		defer close(done)
		err := s.delta(&AeonResponsesResult{Model: "m"}, "first")
		if err == nil {
			<-ctx.Done()
			err = ctx.Err()
		}
		return nil, err
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("upstream not released")
	}
}
