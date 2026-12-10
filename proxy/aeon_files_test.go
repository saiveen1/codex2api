package proxy

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type aeonTestPart struct {
	field, filename, media string
	data                   []byte
}

func aeonMultipartRequest(t *testing.T, parts ...aeonTestPart) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, p := range parts {
		params := map[string]string{"name": p.field}
		if p.filename != "" {
			params["filename"] = p.filename
		}
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", mime.FormatMediaType("form-data", params))
		if p.media != "" {
			header.Set("Content-Type", p.media)
		}
		part, err := w.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(p.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/files", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func aeonTestFileRoutes(owner int64, channel string) *gin.Engine {
	h := new(Handler)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if owner != 0 {
			c.Set(contextAPIKeyID, owner)
			c.Set(contextAPIKeyRow, &database.APIKeyRow{ID: owner, Limits: database.APIKeyLimits{UpstreamChannel: channel}})
		}
	})
	r.POST("/v1/files", h.aeonUploadFile)
	r.DELETE("/v1/files/:id", h.aeonDeleteFile)
	return r
}

func TestAeonFilesEndpoints(t *testing.T) {
	const owner int64 = 711710
	payload := []byte("package main\n// 你好\n")
	purpose := aeonTestPart{field: "purpose", data: []byte("user_data")}
	file := aeonTestPart{field: "file", filename: `C:\synthetic\sample.go`, media: "application/octet-stream", data: payload}
	for _, tc := range []struct {
		name, channel string
		owner         int64
		status        int
	}{
		{"anonymous", database.UpstreamChannelAeon, 0, http.StatusUnauthorized},
		{"non-aeon", "", owner, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := aeonTestFileRoutes(tc.owner, tc.channel)
			for _, req := range []*http.Request{
				aeonMultipartRequest(t, purpose, file),
				httptest.NewRequest(http.MethodDelete, "/v1/files/invalid", nil),
			} {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != tc.status {
					t.Fatalf("%s: got %d, want %d", req.Method, w.Code, tc.status)
				}
			}
		})
	}

	r := aeonTestFileRoutes(owner, database.UpstreamChannelAeon)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, aeonMultipartRequest(t, purpose, file))
	meta := gjson.Parse(w.Body.String())
	id := meta.Get("id").String()
	if id != "" {
		t.Cleanup(func() { aeonFiles.delete(owner, id) })
	}
	if w.Code != http.StatusOK || !strings.HasPrefix(id, aeonFileIDPrefix) || meta.Get("object").String() != "file" ||
		meta.Get("filename").String() != "sample.go" || meta.Get("purpose").String() != "user_data" ||
		meta.Get("bytes").Int() != int64(len(payload)) || meta.Get("expires_at").Int()-meta.Get("created_at").Int() != 1800 {
		t.Fatalf("upload: got %d %s", w.Code, w.Body.String())
	}
	body := fmt.Appendf(nil, `{"input":[{"type":"input_file","file_id":%q}]}`, id)
	resolved, err := resolveAeonFileIDs(owner, body)
	if err != nil {
		t.Fatal(err)
	}
	values, err := aeonInputValues(resolved)
	if err != nil || len(values) != 1 || !strings.Contains(fmt.Sprint(values), string(payload)) {
		t.Fatalf("could not convert resolved upload: %v, %v", values, err)
	}

	deleteFile := func(r *gin.Engine, id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1/files/"+id, nil))
		return w
	}
	foreign := deleteFile(aeonTestFileRoutes(owner+1, database.UpstreamChannelAeon), id)
	missing := deleteFile(r, "invalid")
	if foreign.Code != http.StatusNotFound || missing.Code != http.StatusNotFound || missing.Body.String() != foreign.Body.String() {
		t.Fatal("foreign and invalid IDs must have identical results")
	}
	w = deleteFile(r, id)
	if w.Code != http.StatusOK || !gjson.Get(w.Body.String(), "deleted").Bool() || gjson.Get(w.Body.String(), "id").String() != id {
		t.Fatalf("delete: got %d %s", w.Code, w.Body.String())
	}
	if _, err := resolveAeonFileIDs(owner, body); err != errAeonFileUnavailable {
		t.Fatalf("resolve deleted upload: %v", err)
	}
	if again := deleteFile(r, id); again.Code != http.StatusNotFound || again.Body.String() != missing.Body.String() {
		t.Fatal("deleted file became visible to the owner")
	}
}

func TestAeonFileUploadRejectsInvalidMultipartAndMedia(t *testing.T) {
	text := aeonTestPart{field: "file", filename: "source.ts", media: "application/typescript", data: []byte("const x = 1;\n")}
	purpose := aeonTestPart{field: "purpose", data: []byte("user_data")}
	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	r := aeonTestFileRoutes(711712, database.UpstreamChannelAeon)
	for _, tc := range []struct {
		name   string
		parts  []aeonTestPart
		status int
		code   string
	}{
		{"missing-purpose", []aeonTestPart{text}, 400, "invalid_multipart"},
		{"duplicate-purpose", []aeonTestPart{purpose, text, purpose}, 400, "invalid_multipart"},
		{"duplicate-file", []aeonTestPart{text, purpose, text}, 400, "invalid_multipart"},
		{"unknown-part", []aeonTestPart{purpose, text, {field: "file_url", data: []byte("https://example.invalid/file")}}, 400, "invalid_multipart"},
		{"long-purpose", []aeonTestPart{text, {field: "purpose", data: bytes.Repeat([]byte{'x'}, 65)}}, 400, "invalid_multipart"},
		{"file-limit", []aeonTestPart{purpose, {field: "file", filename: "a.txt", data: bytes.Repeat([]byte{'x'}, aeonUploadMaxFile+1)}}, 413, "file_too_large"},
		{"text-limit", []aeonTestPart{purpose, {field: "file", filename: "a.txt", data: bytes.Repeat([]byte{'x'}, aeonInputMaxFile+1)}}, 413, "file_too_large"},
		{"fake-text", []aeonTestPart{purpose, {field: "file", filename: "a.txt", media: "text/plain", data: []byte{0, 1, 2, 3}}}, 415, "unsupported_file_type"},
		{"mislabeled-pdf", []aeonTestPart{purpose, {field: "file", filename: "a.txt", media: "text/plain", data: []byte("%PDF-1.7\n")}}, 415, "unsupported_file_type"},
		{"gif", []aeonTestPart{purpose, {field: "file", filename: "a.gif", data: []byte("GIF89a")}}, 415, "unsupported_file_type"},
		{"mismatched-image", []aeonTestPart{purpose, {field: "file", filename: "a.jpg", media: "image/jpeg", data: pic.Bytes()}}, 415, "unsupported_file_type"},
		{"truncated-image", []aeonTestPart{purpose, {field: "file", filename: "a.png", media: "image/png", data: pic.Bytes()[:33]}}, 415, "unsupported_file_type"},
		{"unsupported-charset", []aeonTestPart{purpose, {field: "file", filename: "a.txt", media: "text/plain; charset=latin1", data: []byte("hello")}}, 415, "unsupported_file_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, aeonMultipartRequest(t, tc.parts...))
			if w.Code != tc.status || gjson.Get(w.Body.String(), "error.code").String() != tc.code {
				t.Fatalf("got %d %s, want %d/%s", w.Code, w.Body.String(), tc.status, tc.code)
			}
		})
	}

	// Neither the whole-body ceiling nor the separate multipart overhead
	// ceiling may be bypassed with a valid form followed by an epilogue.
	for _, size := range []int{aeonUploadMaxOverhead, aeonUploadMaxBody} {
		form := aeonMultipartRequest(t, text, purpose)
		defer form.Body.Close()
		chunked := io.MultiReader(form.Body, strings.NewReader(strings.Repeat("x", size)))
		req := httptest.NewRequest(http.MethodPost, "/v1/files", chunked)
		req.Header.Set("Content-Type", form.Header.Get("Content-Type"))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if req.ContentLength != -1 || w.Code != http.StatusRequestEntityTooLarge || gjson.Get(w.Body.String(), "error.code").String() != "file_too_large" {
			t.Fatalf("unknown-length upload with epilogue %d: %d %s", size, w.Code, w.Body.String())
		}
	}
}

func newTestAeonFileStore(t *testing.T, limits aeonFileLimits) *aeonFileStore {
	t.Helper()
	limits.ttl = time.Hour
	s := newAeonFileStore(limits)
	t.Cleanup(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, f := range s.files {
			s.removeLocked(f)
		}
	})
	return s
}

func putTestAeonFile(t *testing.T, s *aeonFileStore, owner int64, name, media string, data []byte) string {
	t.Helper()
	f, err := s.put(owner, aeonFileUpload{name: name, purpose: "user_data", media: media, data: data})
	if err != nil {
		t.Fatal(err)
	}
	return f.id
}

func TestAeonFileResolvePreservesScopeAndOrder(t *testing.T) {
	s := newTestAeonFileStore(t, aeonFileLimits{ownerBytes: 4096, totalBytes: 4096, ownerCount: 4, totalCount: 4})
	var pic, jpg bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	if err := png.Encode(&pic, img); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpg, img, nil); err != nil {
		t.Fatal(err)
	}
	upload, err := readAeonFileUpload(httptest.NewRecorder(), aeonMultipartRequest(t,
		aeonTestPart{field: "file", filename: "test.png", media: "application/octet-stream", data: pic.Bytes()},
		aeonTestPart{field: "purpose", data: []byte("vision")},
	))
	if err != nil || upload.media != "image/png" || upload.purpose != "vision" || !bytes.Equal(upload.data, pic.Bytes()) {
		t.Fatalf("prepare PNG: %q %v", upload.media, err)
	}
	if media, err := aeonUploadMedia("test.jpg", "image/jpeg", jpg.Bytes()); err != nil || media != "image/jpeg" {
		t.Fatalf("prepare JPEG: %q %v", media, err)
	}
	imgID := putTestAeonFile(t, s, 1, upload.name, upload.media, upload.data)
	for _, kind := range []string{"function_call_output", "custom_tool_call_output"} {
		body := fmt.Appendf(nil, `{"input":[{"type":%q,"output":[{"type":"input_image","file_id":%q}]}]}`, kind, imgID)
		resolved, err := s.resolve(1, body)
		if err != nil || !strings.HasPrefix(gjson.GetBytes(resolved, "input.0.output.0.image_url").String(), "data:image/png;base64,") {
			t.Fatalf("tool result image was not resolved: %v", err)
		}
		if _, err := s.resolve(2, body); err != errAeonFileUnavailable {
			t.Fatalf("cross-key tool image: %v", err)
		}
	}
	first := putTestAeonFile(t, s, 1, "stored.txt", "text/plain", []byte("first"))
	last := putTestAeonFile(t, s, 1, "ignored.txt", "text/plain", []byte("last"))
	tools := `"tools" : [{"metadata":{"type":"input_file","file_id":"unknown","file_data":"ignored"}}]`
	body := fmt.Appendf(nil, " \n"+`{"input" : [
		{"type":"input_file", "x":9007199254740993, "file\u005fid":%q},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"before image"},{"type":"input_image","detail":"high","file_id":%q}]},
		{"role":"user","content":[{"type":"input_file","file_id":%q,"filename":"explicit.txt","ext":{"n":1e4}}]},
		{"type":"function_call","arguments":{"type":"input_file","file_id":"unknown"}}
	], %s, "other":42}`+"\n ", first, imgID, last, tools)
	out, err := s.resolve(1, body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(tools)) || !bytes.HasPrefix(out, []byte(" \n")) || !bytes.HasSuffix(out, []byte("\n ")) ||
		!bytes.Contains(out, []byte(`{"type":"function_call","arguments":{"type":"input_file","file_id":"unknown"}}`)) {
		t.Fatalf("resolver rewrote unrelated data: %s", out)
	}
	p := gjson.ParseBytes(out)
	if p.Get("input.0.file_id").Exists() || p.Get("input.0.filename").String() != "stored.txt" ||
		p.Get("input.0.x").Raw != "9007199254740993" || p.Get("input.1.content.1.detail").String() != "high" ||
		p.Get("input.1.content.1.image_url").String() != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pic.Bytes()) ||
		p.Get("input.2.content.0.filename").String() != "explicit.txt" || p.Get("input.2.content.0.ext.n").Raw != "1e4" {
		t.Fatalf("resolved input differs: %s", out)
	}
	values, err := aeonInputValues(out)
	if err != nil || len(values) != 3 || !strings.Contains(fmt.Sprint(values[0]), "first") ||
		!strings.Contains(fmt.Sprint(values[0]), "before image") || !strings.Contains(fmt.Sprint(values[1]), "data:image/png") ||
		!strings.Contains(fmt.Sprint(values[2]), "last") {
		t.Fatalf("aeonInputValues: %v, %v", values, err)
	}

	untouched := []byte(` {"input":[{"type":"function_call_output","output":[{"type":"input_file","file_id":"not-a-file"}]},{"type":"input_file","file_data":"YQ=="}],` + tools + `} `)
	if out, err := s.resolve(1, untouched); err != nil || !bytes.Equal(out, untouched) {
		t.Fatalf("untouched JSON changed: %s, %v", out, err)
	}
}

func TestAeonFileResolveRejectsAmbiguityAndUnavailableIDs(t *testing.T) {
	s := newTestAeonFileStore(t, aeonFileLimits{ownerBytes: 16, totalBytes: 16, ownerCount: 4, totalCount: 4})
	now := time.Now()
	s.now = func() time.Time { return now }
	id := putTestAeonFile(t, s, 1, "test.py", "text/plain", []byte("pass"))
	part := fmt.Sprintf(`{"type":"input_file","file_id":%q}`, id)
	assert := func(owner int64, body string, want error) {
		t.Helper()
		out, err := s.resolve(owner, []byte(body))
		if !errors.Is(err, want) || out != nil {
			t.Fatalf("resolve %s: %q, %v; want %v", body, out, err, want)
		}
		if want == errAeonFileUnavailable && err != want {
			t.Fatalf("unavailable error was not uniform: %v", err)
		}
	}
	assert(2, `{"input":[`+part+`]}`, errAeonFileUnavailable)
	assert(0, `{"input":[`+part+`]}`, errAeonFileUnavailable)
	assert(1, `{"input":[{"type":"input_image","file_id":"unknown"}]}`, errAeonFileUnavailable)
	assert(1, `{"input":[{"type":"input_file","file_id":null}]}`, errAeonFileUnavailable)
	assert(1, `{"input":[{"type":"input_file","file_id":"`+aeonFileIDPrefix+strings.Repeat("0", 32)+`"}]}`, errAeonFileUnavailable)
	assert(1, `{"input":[`+part+`,{"type":"message","content":[`+part+`]}]}`, errAeonFileDuplicate)
	assert(1, fmt.Sprintf(`{"input":[{"type":"input_file","file_id":null,"file\u005fid":%q}]}`, id), errAeonFileDuplicate)
	assert(1, `{"input":null,"in\u0070ut":[`+part+`]}`, errAeonFileDuplicate)
	assert(1, `{"input":[{"type":"message","content":null,"content":[`+part+`]}]}`, errAeonFileDuplicate)
	assert(1, fmt.Sprintf(`{"input":[{"type":"input_file","type":"input_image","file_id":%q}]}`, id), errAeonFileDuplicate)
	for _, field := range []string{"file_data", "file_url", "file_path", "file", "image_url", "source"} {
		assert(1, `{"input":[`+strings.TrimSuffix(part, "}")+fmt.Sprintf(`,%q:null}]}`, field), errAeonFileMixed)
	}
	if out, err := s.resolve(1, []byte(strings.Replace(`{"input":[`+part+`]}`, "input_file", "input_image", 1))); err == nil || out != nil {
		t.Fatal("text was accepted as an input_image")
	}
	now = now.Add(s.limits.ttl)
	assert(1, `{"input":[`+part+`]}`, errAeonFileUnavailable)
}

func TestAeonFileStoreQuotasAndExpiry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits aeonFileLimits
		owner  int64
	}{
		{"owner-count", aeonFileLimits{ownerCount: 1, totalCount: 4, ownerBytes: 4, totalBytes: 8}, 1},
		{"global-count", aeonFileLimits{ownerCount: 4, totalCount: 1, ownerBytes: 4, totalBytes: 8}, 2},
		{"owner-bytes", aeonFileLimits{ownerCount: 4, totalCount: 4, ownerBytes: 2, totalBytes: 8}, 1},
		{"global-bytes", aeonFileLimits{ownerCount: 4, totalCount: 4, ownerBytes: 4, totalBytes: 2}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestAeonFileStore(t, tc.limits)
			now := time.Now()
			s.now = func() time.Time { return now }
			file := aeonFileUpload{name: "a.txt", purpose: "user_data", media: "text/plain", data: []byte("ab")}
			id := putTestAeonFile(t, s, 1, file.name, file.media, file.data)
			if _, err := s.put(tc.owner, file); err != errAeonFileCapacity {
				t.Fatalf("saturated store admitted another upload: %v", err)
			}
			if _, err := s.snapshot(1, []aeonFileReference{{id: id}}); err != nil {
				t.Fatalf("saturated store evicted a live file: %v", err)
			}
			if s.delete(2, id) {
				t.Fatal("foreign delete succeeded")
			}
			now = now.Add(s.limits.ttl)
			f, err := s.put(tc.owner, file)
			if err != nil || !s.delete(tc.owner, f.id) || s.delete(1, id) || len(s.owners) != 0 || s.bytes != 0 {
				t.Fatalf("expiry/delete did not reclaim space and usage metadata: %v", err)
			}
		})
	}
}

func TestAeonFileStoreConcurrentCapacity(t *testing.T) {
	const capacity = 8
	s := newTestAeonFileStore(t, aeonFileLimits{ownerBytes: 64, totalBytes: 64, ownerCount: capacity, totalCount: capacity})
	var wg sync.WaitGroup
	file := aeonFileUpload{name: "a.txt", media: "text/plain", data: []byte("abc")}
	for range 32 {
		wg.Go(func() {
			f, err := s.put(1, file)
			if err == errAeonFileCapacity {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := s.snapshot(1, []aeonFileReference{{id: f.id}}); err != nil {
				t.Errorf("could not read live concurrent upload: %v", err)
			}
		})
	}
	wg.Wait()
	if len(s.files) != capacity || s.bytes != capacity*len(file.data) {
		t.Fatalf("accepted %d files and %d bytes", len(s.files), s.bytes)
	}
}

func TestAeonFileResolvedExpansionLimits(t *testing.T) {
	s := newTestAeonFileStore(t, aeonFileLimits{ownerBytes: 8 << 20, totalBytes: 8 << 20, ownerCount: 16, totalCount: 16})
	payload := bytes.Repeat([]byte{'x'}, aeonUploadMaxFile)
	var parts []string
	for range 3 {
		// Inject bytes directly; this test exercises accounting, not media decoding.
		id := putTestAeonFile(t, s, 1, "test.png", "image/png", payload)
		parts = append(parts, fmt.Sprintf(`{"type":"input_image","file_id":%q}`, id))
	}
	if out, err := s.resolve(1, []byte(`{"input":[`+strings.Join(parts, ",")+`]}`)); err != nil || len(out) <= aeonInputMaxWire {
		t.Fatalf("image references must reach shared image sizing: %v", err)
	}
	prefix := `{"input":[` + parts[0] + `],"metadata":"`
	suffix := `"}`
	// The expanded body is checked against the configured gateway budget.
	previousLimit := security.MaxRequestBodySize
	security.MaxRequestBodySize = 2 << 20
	t.Cleanup(func() { security.MaxRequestBodySize = previousLimit })
	body := prefix + strings.Repeat("x", security.MaxRequestBodySize-len(prefix)-len(suffix)) + suffix
	if out, err := s.resolve(1, []byte(body)); err != errAeonFileExpansion || out != nil {
		t.Fatalf("oversized expanded body: got %v", err)
	}
	parts = parts[:0]
	for range aeonInputMaxFiles + 1 {
		id := putTestAeonFile(t, s, 1, "test.txt", "text/plain", []byte("x"))
		parts = append(parts, fmt.Sprintf(`{"type":"input_file","file_id":%q}`, id))
	}
	if out, err := s.resolve(1, []byte(`{"input":[`+strings.Join(parts, ",")+`]}`)); !errors.Is(err, errAeonFileExpansion) || out != nil {
		t.Fatalf("excess references: got %v", err)
	}
}
