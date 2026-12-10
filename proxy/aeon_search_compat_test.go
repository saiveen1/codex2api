package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestAeonHostedSearchCompatibilityHTTP(t *testing.T) {
	const (
		model = "gpt-6.2-astra"
		key   = "sk-aeon-hosted-search-fixture"
		token = "opted-in-aeon-hosted-search-fixture"
	)
	var adds, attaches, registrations atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("ChatGPT-Account-Id") != "" {
			t.Error("unexpected ASB account selection")
			http.Error(w, "unexpected account", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := gjson.ParseBytes(raw)
		req := body.Get("request")
		for _, marker := range []string{"private-domain.example", "private-city-fixture", "web_search_call.action.sources", "external_web_access", "web_search_preview"} {
			if strings.Contains(string(raw), marker) {
				t.Errorf("hosted search settings leaked into ASB RPC: %s", marker)
			}
		}
		switch body.Get("method").String() {
		case aeonMethodPrewarm:
			if req.Get("model").Str != model {
				t.Error("ASB did not keep the requested model")
			}
			if req.Get("dynamicTools").Exists() {
				tools := req.Get("dynamicTools.values")
				if tools.Get("#").Int() != 2 || tools.Get("0.function.name").Str != "web_search" || tools.Get("1.function.name").Str != "lookup" || tools.Get("0.function.inputSchema.type").Str != "object" {
					t.Errorf("only the two client functions should register: %s", tools.Raw)
				}
				registrations.Add(1)
			}
			_, _ = io.WriteString(w, `{"thread":{"id":"search-fixture-thread"}}`)
		case aeonMethodAttach:
			attaches.Add(1)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = io.WriteString(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"search-fixture-turn","itemId":"greeting","delta":"Hello there!"}}}}}`+"\n")
			_, _ = io.WriteString(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"search-fixture-turn","status":"TURN_STATUS_COMPLETED"}}}}}}`+"\n")
		case aeonMethodAddMessage:
			adds.Add(1)
			if req.Get("model").Str != model || req.Get("input.values.#").Int() != 1 || req.Get("input.values.0.text.text").Str != "hi" {
				t.Errorf("expected only the original greeting in ASB input: %s", req.Raw)
			}
			_, _ = io.WriteString(w, `{"turn":{"id":"search-fixture-turn"}}`)
		default:
			t.Errorf("unexpected ASB RPC: %s", body.Get("method").Str)
			http.Error(w, "unexpected RPC", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	db := newTestModelRegistryDB(t)
	_, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{Key: key, Name: key, Limits: database.APIKeyLimits{
		UpstreamChannel: database.UpstreamChannelAeon, ChatCompletionsPolicy: database.ChatCompletionsPolicyAllow,
	}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.InsertAccountWithCredentials(t.Context(), "ASB search compatibility fixture", map[string]any{"access_token": token, database.AeonEnabledCredentialKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	store := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2})
	t.Cleanup(store.Stop)
	store.AddAccount(&auth.Account{DBID: id, AccessToken: token, Aeon: auth.AeonCredential{GRPCURL: srv.URL, Enabled: true}, Models: []string{model}})
	router := gin.New()
	NewHandler(store, db, nil, nil).RegisterRoutes(router)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	const responsePrefix = `{"model":"gpt-6.2-astra","input":"hi","store":false,`
	const chatPrefix = `{"model":"gpt-6.2-astra","messages":[{"role":"user","content":"hi"}],`
	const hosted = `"tools":[{"type":"web_search","external_web_access":true,"indexed_web_access":true,"search_content_types":["text","image"],"search_context_size":"medium","filters":{"allowed_domains":["private-domain.example"]},"user_location":{"type":"approximate","city":"private-city-fixture","region":null,"country":"US","timezone":"America/New_York"}}]`
	const includes = `"include":["web_search_call.action.sources"]`
	for _, tc := range []struct {
		name, path, prefix, contentPath, options string
	}{
		{"Responses", "/v1/responses", responsePrefix, "output.0.content.0.text", hosted + `,"tool_choice":"auto","parallel_tool_calls":false,"include":["reasoning.encrypted_content","web_search_call.action.sources"]`},
		{"Chat", "/v1/chat/completions", chatPrefix, "choices.0.message.content", `"tools":[{"type":"web_search_preview","search_context_size":"low","user_location":null}],"parallel_tool_calls":false,` + includes},
		{"Responses SSE", "/v1/responses", responsePrefix, "", hosted + `,"stream":true,` + includes},
		{"Client functions", "/v1/chat/completions", chatPrefix, "choices.0.message.content", `"tools":[{"type":"web_search_preview"},{"type":"function","function":{"name":"web_search","parameters":{"type":"object"}}},{"type":"function","function":{"name":"lookup"}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := adds.Load()
			rec := post(tc.path, tc.prefix+tc.options+"}")
			raw := rec.Body.String()
			greeted := gjson.Get(raw, tc.contentPath).Str == "Hello there!"
			if tc.contentPath == "" {
				greeted = strings.Contains(raw, "Hello there!") && strings.Contains(raw, "response.completed")
			}
			if rec.Code != http.StatusOK || !greeted || adds.Load() != before+1 {
				t.Fatalf("expected one successful ASB greeting: %d %s", rec.Code, raw)
			}
			if !strings.Contains(rec.Header().Get("Warning"), "hosted web search is unavailable") {
				t.Fatalf("missing capability warning: %v", rec.Header())
			}
			for _, key := range []string{`"type":"web_search_call"`, `"url_citation"`, `"sources"`, "private-domain.example", "private-city-fixture", "hosted web search is unavailable"} {
				if strings.Contains(raw, key) {
					t.Errorf("unexpected response body content %q: %s", key, raw)
				}
			}
			if tc.name != "Client functions" && registrations.Load() != 0 {
				t.Fatal("hosted search was registered as a dynamic tool")
			}
		})
	}
	if registrations.Load() == 0 || adds.Load() != 4 || attaches.Load() != 4 {
		t.Fatalf("unexpected ASB calls: adds=%d attaches=%d registrations=%d", adds.Load(), attaches.Load(), registrations.Load())
	}

	for _, route := range []struct{ path, prefix string }{{"/v1/responses", responsePrefix}, {"/v1/chat/completions", chatPrefix}} {
		for _, tc := range []struct{ name, options, message string }{
			{"unknown tool", `"tools":[{"type":"file_search"}]`, "unsupported ASB tool type"},
			{"required", hosted + `,"tool_choice":"required"`, "does not provide hosted web search"},
			{"forced web search", hosted + `,"tool_choice":{"type":"web_search"}`, "does not provide hosted web search"},
			{"required allowlist", hosted + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}`, "does not provide hosted web search"},
			{"named hosted declaration", `"tools":[{"type":"web_search","name":"search"}]`, "hosted web search declaration"},
			{"malformed web access flag", `"tools":[{"type":"web_search","external_web_access":"true"}]`, "hosted web search declaration"},
			{"non-top-level hosted declaration", `"tools":[{"type":"namespace","name":"ns","tools":[{"type":"web_search"}]}]`, "unsupported ASB tool type"},
			{"parallel disabled with client tool", `"tools":[{"type":"web_search"},{"type":"function","name":"lookup"}],"parallel_tool_calls":false`, "cannot disable parallel tool calls"},
			{"unknown include", hosted + `,"include":["file_search_call.results"]`, "include"},
			{"sources without hosted search", includes, "include"},
		} {
			t.Run(route.path+"/"+tc.name, func(t *testing.T) {
				rec := post(route.path, route.prefix+tc.options+"}")
				failure := gjson.Get(rec.Body.String(), "error")
				if rec.Code != http.StatusBadRequest || failure.Get("code").Str != "unsupported_parameter" || !strings.Contains(failure.Get("message").Str, tc.message) {
					t.Fatalf("expected unsupported_parameter mentioning %q: %d %s", tc.message, rec.Code, rec.Body)
				}
				if adds.Load() != 4 || attaches.Load() != 4 || rec.Header().Get("Warning") != "" || strings.Contains(rec.Body.String(), "private-city-fixture") {
					t.Fatal("rejected request was forwarded or exposed hosted search options")
				}
			})
		}
	}
}
