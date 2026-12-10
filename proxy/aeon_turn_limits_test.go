package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/tidwall/gjson"
)

const aeonTurnFixtureDone = `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"current"}}}}}}`

func aeonTurnFixtureDelta(turn, item, delta string) string {
	return fmt.Sprintf(`{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":%q,"itemId":%q,"delta":%q}}}}}`, turn, item, delta)
}

func aeonTurnFixtureSnapshot(item, text string) string {
	return fmt.Sprintf(`{"result":{"notification":{"itemCompleted":{"params":{"turnId":"current","item":{"agentMessage":{"id":%q,"text":%q}}}}}}}`, item, text)
}

func newAeonTurnFixture(t *testing.T, attach http.HandlerFunc, checkRPC func(string, gjson.Result)) (*http.Client, auth.AeonAccountConfig) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		method := gjson.GetBytes(raw, "method").String()
		if checkRPC != nil {
			checkRPC(method, gjson.GetBytes(raw, "request"))
		}
		switch method {
		case aeonMethodPrewarm, aeonMethodResume:
			_, _ = io.WriteString(w, `{"thread":{"id":"thread","turns":[{"id":"old"}]}}`)
		case aeonMethodAddMessage:
			_, _ = io.WriteString(w, `{"turn":{"id":"current","serviceTier":{"string":"priority"}}}`)
		case aeonMethodRespond:
			_, _ = io.WriteString(w, `{}`)
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			attach(w, r)
		default:
			t.Errorf("unexpected RPC: %s", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.Client(), auth.AeonAccountConfig{AccessToken: "aeon-turn-fixture", GRPCURL: srv.URL}
}

func TestAeonTurnProgressTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstDelta bool
		want       error
	}{
		{"no first output", false, errAeonFirstOutput},
		{"no new output", true, errAeonProgressIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := aeonTurnFixtureSnapshot("item", "A")
			stale := aeonTurnFixtureDelta("old", "old-item", "wrong turn")
			client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.firstDelta {
					_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", "A"))
					w.(http.Flusher).Flush()
				}
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-r.Context().Done():
						return
					case <-tick.C:
						_, _ = fmt.Fprintln(w, `{"result":{}}`)
						_, _ = fmt.Fprintln(w, stale)
						if tc.firstDelta {
							_, _ = fmt.Fprintln(w, snapshot)
						}
						w.(http.Flusher).Flush()
					}
				}
			}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var got strings.Builder
			ctx = withAeonDelta(ctx, func(delta string) error { _, _ = got.WriteString(delta); return nil })
			res, err := executeAeonTurnWithTimeouts(ctx, client, cfg, "model", "", []any{"ping"}, nil, nil, nil, nil, 500*time.Millisecond, 150*time.Millisecond)
			var rpcErr *AeonRPCError
			if res != nil || !errors.As(err, &rpcErr) || rpcErr.HTTPStatus != http.StatusGatewayTimeout || !strings.Contains(rpcErr.Message, tc.want.Error()) {
				t.Fatalf("want %s; got result=%v err=%v", tc.want, res, err)
			}
			if (tc.firstDelta && got.String() != "A") || (!tc.firstDelta && got.Len() != 0) {
				t.Fatalf("stale or duplicate output notified: %q", got.String())
			}
		})
	}
}

func TestAeonTurnNewOutputKeepsTurnAlive(t *testing.T) {
	client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, r *http.Request) {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for i := 0; i < 7; i++ {
			_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", "x"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDone)
	}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := executeAeonTurnWithTimeouts(ctx, client, cfg, "model", "", []any{"ping"}, nil, nil, nil, nil, 500*time.Millisecond, 400*time.Millisecond)
	if err != nil || res == nil || res.Text != "xxxxxxx" {
		t.Fatalf("progress did not keep the turn alive: result=%v err=%v", res, err)
	}
}

func TestAeonTurnChatDeltasAndEffort(t *testing.T) {
	prior := &aeonParked{thread: "thread", turn: "old"}
	slot := &aeonParkSlot{restore: prior}
	client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("old", "a", "stale"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("", "a", "unattributed turn"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "a", "A"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "b", "C"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureSnapshot("a", "AB"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureSnapshot("a", "AB"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureSnapshot("b", "C"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDone)
	}, func(method string, req gjson.Result) {
		if method == aeonMethodAddMessage && req.Get("effort").String() != "xhigh" {
			t.Errorf("AddUserMessage effort did not come from the context: %s", req.Raw)
		}
	})
	var deltas []string
	ctx := withAeonResultDelta(withAeonEffort(t.Context(), "xhigh"), func(res *AeonResponsesResult, delta string) error {
		if res.ThreadID != "thread" || res.TurnID != "current" || res.ActualServiceTier != "fast" {
			t.Errorf("unexpected metadata at first delta: %+v", res)
		}
		deltas = append(deltas, delta)
		return nil
	})
	res, err := executeAeonTurn(ctx, client, cfg, "model", "", []any{"ping"}, nil, nil, &aeonResume{park: prior, chat: true, slot: slot}, nil)
	if err != nil || res == nil || !slices.Equal(deltas, []string{"A", "B", "C"}) || res.Text != "ABC" || slot.restore != nil {
		t.Fatalf("unexpected continuation: deltas=%q result=%v restore=%v err=%v", deltas, res, slot.restore, err)
	}
}

func TestAeonTurnToolResumeOnlyEmitsVerifiedSuffix(t *testing.T) {
	prior := &aeonParked{
		thread: "thread", turn: "current",
		calls: []aeonPendingCall{{request: "request"}},
		seenText: map[aeonDigest]aeonTextPrefix{
			sha256.Sum256([]byte("answer")): {bytes: 4, sum: sha256.Sum256([]byte("past"))},
		},
	}
	client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "answer", "past"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureSnapshot("answer", "past+new"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureSnapshot("answer", "past+new"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDone)
	}, func(method string, req gjson.Result) {
		if method == aeonMethodRespond && req.Get("result.dynamicToolCallResponse.success").Type != gjson.False {
			t.Errorf("failed response must be marked unsuccessful: %s", req.Raw)
		}
	})
	resume := &aeonResume{park: prior, answers: []aeonAnswer{{failed: true}}, slot: &aeonParkSlot{restore: prior}}
	var deltas []string
	ctx := withAeonDelta(t.Context(), func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	res, err := executeAeonTurn(ctx, client, cfg, "model", "", nil, nil, nil, resume, nil)
	if err != nil || res == nil || res.Text != "+new" || !slices.Equal(deltas, []string{"+new"}) {
		t.Fatalf("tool replay escaped: deltas=%q result=%v err=%v", deltas, res, err)
	}
}

func TestAeonTurnDeltaCallbackError(t *testing.T) {
	client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "answer", "A"))
		_, _ = fmt.Fprintln(w, aeonTurnFixtureDone)
	}, nil)
	want := errors.New("write failed")
	ctx := withAeonDelta(t.Context(), func(string) error { return want })
	if res, err := executeAeonSingleTurn(ctx, client, cfg, "model", "ping", nil, nil); res != nil || !errors.Is(err, want) {
		t.Fatalf("callback error lost: result=%v err=%v", res, err)
	}
}

func TestAeonTurnOutputBudgets(t *testing.T) {
	t.Run("text and tool beyond old 1 MiB", func(t *testing.T) {
		large := strings.Repeat("x", (1<<20)+1)
		args := `{"value":"` + large + `"}`
		client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", large))
			_, _ = fmt.Fprintf(w, `{"result":{"serverRequest":{"itemToolCall":{"id":"request","params":{"turnId":"current","tool":"lookup","arguments":%s}}}}}`+"\n", args)
		}, nil)
		kinds := map[string]aeonToolKind{aeonToolKey("", "lookup"): {name: "lookup"}}
		res, err := executeAeonTurn(t.Context(), client, cfg, "model", "", []any{"ping"}, nil, kinds, nil, nil)
		if err != nil || res == nil || res.Text != large || len(res.ToolCalls) != 1 || res.ToolCalls[0].Arguments != args {
			t.Fatalf("large text/tool output failed or was truncated: err=%v", err)
		}
	})
	t.Run("text overflow reported before callback", func(t *testing.T) {
		chunk := strings.Repeat("x", aeonMaxTextBytes/2)
		client, cfg := newAeonTurnFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", chunk))
			_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", chunk))
			_, _ = fmt.Fprintln(w, aeonTurnFixtureDelta("current", "item", "x"))
		}, nil)
		sent := 0
		ctx := withAeonDelta(t.Context(), func(delta string) error { sent += len(delta); return nil })
		res, err := executeAeonSingleTurn(ctx, client, cfg, "model", "ping", nil, nil)
		var rpcErr *AeonRPCError
		if res != nil || !errors.As(err, &rpcErr) || rpcErr.HTTPStatus != http.StatusBadGateway || !strings.Contains(rpcErr.Message, "text output exceeded") || sent != aeonMaxTextBytes {
			t.Fatalf("want explicit text overflow, got sent=%d err=%v", sent, err)
		}
	})
}

func TestAeonUnaryDoesNotTruncateAtEightMiB(t *testing.T) {
	const oldLimit = 8 << 20
	prefix := `{"thread":{"id":"thread"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(raw, "request.invalid").Bool() {
			_, _ = io.WriteString(w, prefix+strings.Repeat(" ", oldLimit-len(prefix))+"!")
			return
		}
		_, _ = io.WriteString(w, `{"data":"`+strings.Repeat("x", oldLimit+1)+`"}`)
	}))
	defer srv.Close()
	cfg := auth.AeonAccountConfig{GRPCURL: srv.URL}
	res, err := aeonCallUnary(t.Context(), srv.Client(), cfg, aeonMethodReadThread, nil)
	if data, _ := res["data"].(string); err != nil || len(data) != oldLimit+1 {
		t.Fatalf("large unary parse failed: len=%d err=%v", len(data), err)
	}
	var rpcErr *AeonRPCError
	res, err = aeonCallUnary(t.Context(), srv.Client(), cfg, aeonMethodReadThread, map[string]any{"invalid": true})
	if res != nil || !errors.As(err, &rpcErr) || rpcErr.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("accepted unary with trailing invalid data: result=%v err=%v", res, err)
	}
}
