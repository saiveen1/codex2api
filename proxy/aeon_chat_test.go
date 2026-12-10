package proxy

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestAeonChatHTTP(t *testing.T) {
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	imageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageBytes.Bytes())
	const task = "fixture-turn"
	started, answered := make(chan string, 1), make(chan struct{}, 1)
	var adds, attaches, answers atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("ChatGPT-Account-Id") != "" || r.Header.Get("Authorization") != "Bearer opted-in-chat-fixture" {
			t.Error("ASB must select the group's opted-in personal account without an account header")
			http.Error(w, "unexpected ASB authentication", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		req := gjson.GetBytes(body, "request")
		switch gjson.GetBytes(body, "method").String() {
		case aeonMethodPrewarm:
			tools := req.Get("dynamicTools.values")
			if tools.Exists() && (len(tools.Array()) != 1 || tools.Get("0.function.name").String() != "lookup") {
				t.Errorf("unexpected injected tools: %s", tools.Raw)
			}
			_, _ = io.WriteString(w, `{"thread":{"id":"chat-fixture-thread"}}`)
		case aeonMethodAttach:
			n := attaches.Add(1)
			if n > 5 || req.Get("threadId").String() != "chat-fixture-thread" {
				t.Error("unexpected ASB attach or redispatch")
				http.Error(w, "unexpected attach", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			var mode string
			if n == 4 {
				select {
				case <-answered:
					mode = "tool-finished"
				case <-r.Context().Done():
					return
				}
			} else {
				select {
				case mode = <-started:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":%q,"itemId":%q,"delta":%q}}}}}`+"\n", task, mode+"-item", mode+"-answer")
			if mode == "tool" || mode == "undeclared" {
				name := "lookup"
				if mode == "undeclared" {
					name = "not_declared_private_marker"
				}
				fmt.Fprintf(w, `{"result":{"serverRequest":{"itemToolCall":{"id":{"string":"lookup-rpc"},"params":{"turnId":%q,"tool":%q,"arguments":{"x":1}}}}}}`+"\n", task, name)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			if mode == "plain" {
				for i := 0; i < 2; i++ {
					fmt.Fprintf(w, `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":%q,"tokenUsage":{"last":{"inputTokens":3,"outputTokens":2},"total":{"totalTokens":5}}}}}}}`+"\n", task)
				}
			}
			fmt.Fprintf(w, `{"result":{"notification":{"threadTokenUsageUpdated":{"params":{"turnId":%q,"tokenUsage":{"last":{"inputTokens":11,"outputTokens":7,"totalTokens":18}}}}}}}`+"\n", task)
			fmt.Fprintf(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":%q,"status":"TURN_STATUS_COMPLETED"}}}}}}`+"\n", task)
		case aeonMethodAddMessage:
			n := adds.Add(1)
			values := req.Get("input.values")
			mode := values.Get("0.text.text").String()
			switch n {
			case 1:
				if mode != "[system]\nkeep roles\n\nplain" {
					t.Errorf("Chat text should preserve roles and order: %q", mode)
				}
				mode = "plain"
			case 2:
				if mode != "stream" {
					t.Errorf("unexpected SSE input: %s", values.Raw)
				}
			case 3:
				if mode != "tool" || values.Get("1.image.image.url").String() != imageURL || !strings.Contains(values.Get("2.text.text").String(), "upload-marker") {
					t.Errorf("ASB lost Chat text, image or uploaded file: %s", values.Raw)
				}
			case 4:
				if mode != "undeclared" {
					t.Errorf("unexpected fourth input: %s", values.Raw)
				}
			default:
				t.Error("ASB tool continuation/failure may not resubmit AddUserMessage")
				http.Error(w, "replayed input", http.StatusBadGateway)
				return
			}
			fmt.Fprintf(w, `{"turn":{"id":%q}}`, task)
			select {
			case started <- mode:
			case <-r.Context().Done():
			}
		case aeonMethodRespond:
			content := req.Get("result.dynamicToolCallResponse.contentItems.values")
			if answers.Add(1) != 1 || req.Get("requestId").String() != "lookup-rpc" || req.Get("threadId").String() != "chat-fixture-thread" || content.Get("0.inputText.text").String() != "tool-result" || content.Get("1.inputImage.imageUrl").String() != imageURL {
				t.Errorf("unexpected ASB tool answer: %s", req.Raw)
			}
			_, _ = io.WriteString(w, `{}`)
			select {
			case answered <- struct{}{}:
			case <-r.Context().Done():
			}
		default:
			t.Errorf("unexpected RPC: %s", body)
			http.Error(w, "unexpected ASB method", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	db := newTestModelRegistryDB(t)
	group, err := db.CreateAccountGroup(t.Context(), "ASB allowed", "", "", 0, 0, sql.NullInt64{})
	if err != nil {
		t.Fatal(err)
	}
	otherGroup, err := db.CreateAccountGroup(t.Context(), "ASB wrong group", "", "", 0, 0, sql.NullInt64{})
	if err != nil {
		t.Fatal(err)
	}
	const owner, other = "sk-aeon-chat-owner", "sk-aeon-chat-other"
	for _, key := range []string{owner, other} {
		_, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{
			Key: key, Name: key, AllowedGroupIDs: []int64{group},
			Limits: database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon, ChatCompletionsPolicy: database.ChatCompletionsPolicyAllow,
				ModelRequestLimits: []database.APIKeyModelRequestLimit{{Model: "gpt-6.2-sol", MaxRequests: 5}}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	store := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2})
	t.Cleanup(store.Stop)
	var selected *auth.Account
	for _, candidate := range []struct {
		token   string
		group   int64
		enabled bool
	}{
		{"not-opted-in", group, false},
		{"wrong-asb-group", otherGroup, true},
		{"opted-in-chat-fixture", group, true},
	} {
		id, err := db.InsertAccountWithCredentials(t.Context(), candidate.token, map[string]any{"access_token": candidate.token, database.AeonEnabledCredentialKey: candidate.enabled}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetAccountGroups(t.Context(), id, []int64{candidate.group}); err != nil {
			t.Fatal(err)
		}
		acc := &auth.Account{DBID: id, AccessToken: candidate.token, GroupIDs: []int64{candidate.group}, Models: []string{"gpt-6.2-sol"}, Aeon: auth.AeonCredential{GRPCURL: server.URL, Enabled: candidate.enabled}}
		store.AddAccount(acc)
		if candidate.token == "opted-in-chat-fixture" {
			selected = acc
		}
	}
	router := gin.New()
	NewHandler(store, db, nil, nil).RegisterRoutes(router)
	request := func(key, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, body)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	chat := func(key, body string) *httptest.ResponseRecorder {
		return request(key, "/v1/chat/completions", "application/json", strings.NewReader(body))
	}
	const plain = `{"model":"gpt-6.2-sol","messages":[{"role":"system","content":"keep roles"},{"role":"user","content":"plain"}],"stream":false}`
	if rec := chat(owner, plain); rec.Code != http.StatusOK || gjson.Get(rec.Body.String(), "choices.0.message.content").String() != "plain-answer" || gjson.Get(rec.Body.String(), "usage.total_tokens").Int() != 23 {
		t.Fatalf("non-streaming Chat: %d %s", rec.Code, rec.Body)
	}
	stream := chat(owner, `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"stream"}],"stream":true,"stream_options":{"include_usage":true}}`)
	if raw := stream.Body.String(); stream.Code != http.StatusOK || !strings.HasPrefix(stream.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(raw, `"content":"stream-answer"`) || !strings.Contains(raw, `"finish_reason":"stop"`) || !strings.Contains(raw, `"choices":[],"usage":`) || strings.Count(raw, "data: [DONE]") != 1 || strings.Contains(raw, "response.output_text.delta") {
		t.Fatalf("streaming Chat: %d %s", stream.Code, stream.Body)
	}

	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	_ = form.WriteField("purpose", "user_data")
	file, err := form.CreateFormFile("file", "chat-fixture.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(file, "upload-marker")
	_ = form.Close()
	up := request(owner, "/v1/files", form.FormDataContentType(), &upload)
	fid := gjson.Get(up.Body.String(), "id").String()
	if up.Code/100 != 2 || fid == "" {
		t.Fatalf("attachment upload: %d %s", up.Code, up.Body)
	}
	const tool = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
	user := fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":"tool"},{"type":"image_url","image_url":{"url":%q}},{"type":"file","file":{"file_id":%q}}]}`, imageURL, fid)
	first := fmt.Sprintf(`{"model":"gpt-6.2-sol","messages":[%s],"tools":[%s]}`, user, tool)
	if rec := chat(other, first); rec.Code != http.StatusBadRequest || gjson.Get(rec.Body.String(), "error.code").String() != "invalid_file_reference" || adds.Load() != 2 {
		t.Fatalf("cross-key file must be rejected locally: %d %s", rec.Code, rec.Body)
	}
	parked := chat(owner, first)
	message := gjson.Get(parked.Body.String(), "choices.0.message")
	call := message.Get("tool_calls.0")
	if parked.Code != http.StatusOK || gjson.Get(parked.Body.String(), "choices.0.finish_reason").String() != "tool_calls" || message.Get("content").String() != "tool-answer" || call.Get("id").String() == "" || call.Get("function.name").String() != "lookup" || call.Get("function.arguments").String() != `{"x":1}` {
		t.Fatalf("non-streaming Chat tool call: %d %s", parked.Code, parked.Body)
	}
	continuation := fmt.Sprintf(`{"model":"gpt-6.2-sol","messages":[%s,%s,{"role":"tool","tool_call_id":%q,"content":[{"type":"text","text":"tool-result"},{"type":"image_url","image_url":{"url":%q}}]}],"tools":[%s]}`, user, message.Raw, call.Get("id").String(), imageURL, tool)
	// Moving the original assistant text into an earlier message preserves
	// the flattened item sequence, but changes the tool-bearing message.
	split := strings.Replace(continuation, message.Raw,
		`{"role":"assistant","content":[{"type":"output_text","text":"tool-answer","annotations":[]}]},`+
			strings.Replace(message.Raw, `"tool-answer"`, "null", 1), 1)
	for _, changed := range []string{
		split,
		strings.Replace(continuation, user, `{"role":"system","content":"changed"},`+user, 1),
		strings.Replace(continuation, "tool-answer", "edited answer", 1),
	} {
		rec := chat(owner, changed)
		if rec.Code != http.StatusBadRequest || answers.Load() != 0 || adds.Load() != 3 {
			t.Fatalf("modified Chat history accepted: %d %s", rec.Code, rec.Body)
		}
	}
	for _, key := range []string{other, owner} {
		body := strings.Replace(continuation, user, `{"role":"user","content":"Earlier messages were condensed."}`, 1)
		rec := chat(key, body)
		if key == other {
			if rec.Code != http.StatusBadRequest || gjson.Get(rec.Body.String(), "error.code").String() != "invalid_tool_continuation" || answers.Load() != 0 {
				t.Fatalf("cross-key tool call: %d %s", rec.Code, rec.Body)
			}
		} else if rec.Code != http.StatusOK || gjson.Get(rec.Body.String(), "choices.0.message.content").String() != "tool-finished-answer" || answers.Load() != 1 || adds.Load() != 3 {
			t.Fatalf("tool continuation did not use one Respond on the parked account: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := chat(owner, continuation); rec.Code != http.StatusBadRequest || answers.Load() != 1 {
		t.Fatalf("consumed tool continuation was replayed: %d %s", rec.Code, rec.Body)
	}
	if rec := chat(owner, strings.Replace(plain, `"stream":false`, `"temperature":0.4`, 1)); rec.Code != http.StatusBadRequest || gjson.Get(rec.Body.String(), "error.code").String() != "unsupported_parameter" {
		t.Fatalf("unsupported control should not be simulated: %d %s", rec.Code, rec.Body)
	}
	if rec := chat(owner, `{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"undeclared"}]}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"undeclared-answer"`) || strings.Count(rec.Body.String(), `"error":`) != 1 || strings.Contains(rec.Body.String(), "not_declared_private_marker") || strings.Contains(rec.Body.String(), "unsupported or malformed server request") || strings.Contains(rec.Body.String(), "[DONE]") || adds.Load() != 4 || attaches.Load() != 5 || !selected.IsAvailable() {
		t.Fatalf("committed stream must end in one redacted error without replay or cooldown: %d %s", rec.Code, rec.Body)
	}
	if rec := chat(owner, plain); rec.Code != http.StatusTooManyRequests || adds.Load() != 4 || attaches.Load() != 5 {
		t.Fatalf("weekly quota must stop ASB dispatch: %d %s", rec.Code, rec.Body)
	}
	db.FlushUsageLogs()
	now := time.Now()
	logs, err := db.ListUsageLogsByFilter(t.Context(), database.UsageLogFilter{Start: now.Add(-time.Minute), End: now.Add(time.Minute), Channel: database.UpstreamChannelAeon, StatusCode: http.StatusOK})
	if err != nil || len(logs) != 4 {
		t.Fatalf("expected four successful ASB usage rows; rows=%d err=%v", len(logs), err)
	}
	var counted int
	for _, entry := range logs {
		if entry.TotalTokens == 23 && entry.InputTokens == 14 && entry.OutputTokens == 9 {
			counted++
		}
		if entry.AccountID != selected.ID() || entry.Endpoint != "/v1/chat/completions" || entry.InboundEndpoint != "/v1/chat/completions" || entry.ViaWebsocket {
			t.Fatalf("unexpected ASB usage attribution: account=%d endpoint=%s inbound=%s ws=%v", entry.AccountID, entry.Endpoint, entry.InboundEndpoint, entry.ViaWebsocket)
		}
	}
	if counted != 1 {
		t.Fatal("expected one Chat usage row with both distinct receipts")
	}
}
