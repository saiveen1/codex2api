package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestAeonHTTPAttachmentToolWorkflow(t *testing.T) {
	var history strings.Builder
	var imageURLs []string
	for i := 0; i < 22; i++ {
		url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, uint8(i)))
		imageURLs = append(imageURLs, url)
		fmt.Fprintf(&history, `{"type":"function_call","name":"lookup","call_id":"past%d","arguments":"{}"},{"type":"function_call_output","call_id":"past%d","output":[{"type":"input_image","image_url":%q}]},`, i, i, url)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	latestImage := "data:image/png;base64," + base64.StdEncoding.EncodeToString(img.Bytes())
	imageURLs = append(imageURLs, latestImage)
	var adds, answers, attaches atomic.Int32
	ready, answered := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		parsed := gjson.ParseBytes(raw)
		switch parsed.Get("method").String() {
		case aeonMethodPrewarm:
			fmt.Fprint(w, `{"thread":{"id":"test-thread"}}`)
		case aeonMethodAttach:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.(http.Flusher).Flush()
			if attaches.Add(1) == 1 {
				select {
				case <-ready:
				case <-r.Context().Done():
					return
				}
				fmt.Fprintln(w, `{"result":{"serverRequest":{"itemToolCall":{"id":{"string":"request-x"},"params":{"turnId":"turn-x","tool":"lookup","arguments":{"x":1}}}}}}`)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			} else {
				select {
				case <-answered:
				case <-r.Context().Done():
					return
				}
				fmt.Fprintln(w, `{"result":{"notification":{"itemAgentMessageDelta":{"params":{"turnId":"turn-x","delta":"finished"}}}}}`)
				fmt.Fprintln(w, `{"result":{"notification":{"turnCompleted":{"params":{"turn":{"id":"turn-x"}}}}}}`)
			}
		case aeonMethodAddMessage:
			if adds.Add(1) != 1 {
				t.Error("tool continuation resubmitted user input")
				return
			}
			v := parsed.Get("request.input.values")
			if !strings.Contains(v.Raw, "unique-file-marker") {
				t.Error("upstream did not receive file contents")
			}
			var images []string
			for _, value := range v.Array() {
				if url := value.Get("image.image.url"); url.Exists() {
					images = append(images, url.String())
				}
			}
			if !slices.Equal(images, imageURLs) {
				t.Errorf("upstream image sequence differs from the transcript, got %d images, want %d", len(images), len(imageURLs))
			}
			fmt.Fprint(w, `{"turn":{"id":"turn-x"}}`)
			close(ready)
		case aeonMethodRespond:
			if answers.Add(1) != 1 || parsed.Get("request.requestId").String() != "request-x" || parsed.Get("request.result.dynamicToolCallResponse.contentItems.values.0.inputText.text").String() != "client-result" {
				t.Error("bad tool response")
				return
			}
			fmt.Fprint(w, `{}`)
			close(answered)
		default:
			t.Error("unexpected RPC")
		}
	}))
	defer srv.Close()
	db := newTestModelRegistryDB(t)
	store := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2})
	t.Cleanup(store.Stop)
	for _, key := range []string{"sk-workflow-owner", "sk-workflow-other"} {
		_, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{Name: key, Key: key, Limits: database.APIKeyLimits{UpstreamChannel: database.UpstreamChannelAeon}})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, on := range []bool{false, true} {
		id, err := db.InsertAccountWithCredentials(t.Context(), "fixture", map[string]any{"access_token": "synthetic", database.AeonEnabledCredentialKey: on}, "")
		if err != nil {
			t.Fatal(err)
		}
		endpoint := "http://127.0.0.1:1"
		if on {
			endpoint = srv.URL
		}
		store.AddAccount(&auth.Account{DBID: id, AccessToken: "synthetic", AccountID: "a", Aeon: auth.AeonCredential{GRPCURL: endpoint, Enabled: on}, Models: []string{"gpt-6.2-sol"}})
	}
	router := gin.New()
	NewHandler(store, db, nil, nil).RegisterRoutes(router)
	request := func(key, method, path, ct string, data []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", ct)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	var upload bytes.Buffer
	mp := multipart.NewWriter(&upload)
	_ = mp.WriteField("purpose", "user_data")
	part, err := mp.CreateFormFile("file", "fixture.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(part, "unique-file-marker")
	_ = mp.Close()
	owner, other := "sk-workflow-owner", "sk-workflow-other"
	up := request(owner, "POST", "/v1/files", mp.FormDataContentType(), upload.Bytes())
	fid := gjson.Get(up.Body.String(), "id").String()
	if up.Code/100 != 2 || fid == "" {
		t.Fatalf("upload: %d %s", up.Code, up.Body)
	}
	first := fmt.Sprintf(`{"model":"gpt-6.2-sol","input":[%s{"role":"user","content":[{"type":"input_image","image_url":%q},{"type":"input_file","file_id":%q}]}],"tools":[{"type":"function","name":"lookup"}],"stream":true}`, history.String(), latestImage, fid)
	post := func(key, body string) *httptest.ResponseRecorder {
		return request(key, "POST", "/v1/responses", "application/json", []byte(body))
	}
	terminal := func(r *httptest.ResponseRecorder) gjson.Result {
		t.Helper()
		for _, line := range strings.Split(r.Body.String(), "\n") {
			if strings.HasPrefix(line, "data: ") {
				e := gjson.Parse(line[6:])
				if e.Get("type").String() == "response.completed" {
					return e.Get("response")
				}
			}
		}
		t.Fatalf("no completion: %d %s", r.Code, r.Body)
		return gjson.Result{}
	}
	if r := post(other, first); r.Code != 400 || adds.Load() != 0 {
		t.Fatalf("cross-key file: %d", r.Code)
	}
	result := terminal(post(owner, first))
	id, call := result.Get("id").String(), result.Get("output.0.call_id").String()
	if id == "" || call == "" || result.Get("output.0.name").String() != "lookup" {
		t.Fatalf("missing tool: %s", result.Raw)
	}
	follow := fmt.Sprintf(`{"model":"gpt-6.2-sol","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":"client-result"}],"stream":true}`, id, call)
	if r := post(other, follow); r.Code != 400 || answers.Load() != 0 {
		t.Fatalf("cross-key tool: %d", r.Code)
	}
	if result = terminal(post(owner, follow)); result.Get("output.0.content.0.text").String() != "finished" || adds.Load() != 1 || answers.Load() != 1 {
		t.Fatalf("bad continuation: %s", result.Raw)
	}
	del := request(owner, "DELETE", "/v1/files/"+fid, "", nil)
	if del.Code != 200 || !json.Valid(del.Body.Bytes()) {
		t.Fatalf("delete: %d %s", del.Code, del.Body)
	}
}
