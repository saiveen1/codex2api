package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func TestAeonInputValuesText(t *testing.T) {
	assertAeonInputWire(t, `{"instructions":" rules ","input":" ask "}`,
		`[{"text":{"text":" rules \n\n ask "}}]`)
	assertAeonInputWire(t, `{"instructions":"rules","input":[
		{"role":"system","content":"system"},
		{"role":"developer","content":[{"type":"input_text","text":"developer"}]},
		{"role":"user","content":["first",{"type":"input_text","text":"second"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reply"}]},
		{"type":"function_call_output","output":"history"},
		{"role":"user","content":"again"}]}`,
		`[{"text":{"text":"rules\n\n[system]\nsystem\n\n[developer]\ndeveloper\n\nfirst\nsecond\n\n[assistant]\nreply\n\n[tool result]\nhistory\n\nagain"}}]`)
}

func TestAeonCompletedWebSearchHistory(t *testing.T) {
	const action = `{"type":"search","query":"example","queries":["example"],"sources":[{"type":"url","url":"https://example.test"}]}`
	body := `{"input":[` + strings.Repeat(`{"role":"user","content":""},`, 105) +
		`{"type":"web_search_call","status":"completed","action":` + action + `},{"role":"user","content":"continue"}]}`
	wire, _ := json.Marshal([]any{map[string]any{"text": map[string]string{"text": "[historical web search]\n" + action + "\n\ncontinue"}}})
	assertAeonInputWire(t, body, string(wire))
	if _, err := aeonInputValues([]byte(strings.Replace(body, "completed", "in_progress", 1))); err == nil {
		t.Fatal("accepted an unfinished hosted search")
	}
}

func TestAeonInputValuesImageWire(t *testing.T) {
	red := "data:image/png;base64," + base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 255))
	blueBase64 := base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 0))
	blue := "data:image/png;base64," + blueBase64
	assertAeonInputWire(t, fmt.Sprintf(`{"input":[{"type":"input_image","image_url":%q}]}`, red),
		fmt.Sprintf(`[{"image":{"image":{"url":%q}}}]`, red))
	assertAeonInputWire(t, fmt.Sprintf(`{"instructions":"rules","input":[{"role":"user","content":[
		{"type":"input_text","text":"first"},
		{"type":"image_url","image_url":{"url":%q,"detail":"high"}},
		{"type":"input_text","text":"between"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}},
		{"type":"input_text","text":"last"}]}]}`, red, blueBase64),
		fmt.Sprintf(`[{"text":{"text":"rules\n\nfirst"}},{"image":{"image":{"url":%q}}},{"text":{"text":"between"}},{"image":{"image":{"url":%q}}},{"text":{"text":"last"}}]`, red, blue))
}

func TestAeonInputValuesFileWire(t *testing.T) {
	code := base64.RawStdEncoding.EncodeToString([]byte("// 注释\nfunc main() {}\n"))
	assertAeonInputWire(t, fmt.Sprintf(`{"input":[{"type":"input_file","filename":"subdir\\main.go","file_data":%q}]}`, code),
		`[{"text":{"text":"[file \"main.go\"]\n// 注释\nfunc main() {}\n\n[/file]"}}]`)
	assertAeonInputWire(t, `{"input":[{"role":"user","content":[
		{"type":"input_text","text":"before"},
		{"type":"file","file":{"filename":"math.md","file_data":"data:text/markdown;charset=UTF-8,x%2By+z%0A"}},
		{"type":"input_file","filename":"data.json","file_data":"data:application/json;base64,eyJ4IjoxfQ=="},
		{"type":"input_text","text":"after"}]}]}`,
		`[{"text":{"text":"before\n[file \"math.md\"]\nx+y+z\n\n[/file]\n[file \"data.json\"]\n{\"x\":1}\n[/file]\nafter"}}]`)
}

func TestAeonInputValuesRejectsWithoutPartialWireOrPayloadLeak(t *testing.T) {
	pngData := aeonInputTestPNG(t, 255)
	pngURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData)
	truncatedPNGURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData[:len(pngData)-5])
	for _, tc := range []struct{ name, part, diagnostic string }{
		{"malformed image base64", `{"type":"input_image","image_url":"data:image/png;base64,SECRET!"}`, "base64"},
		{"truncated image", fmt.Sprintf(`{"type":"input_image","image_url":%q}`, truncatedPNGURL), "corrupt image data"},
		{"wrong image MIME", fmt.Sprintf(`{"type":"input_image","image_url":%q}`, strings.Replace(pngURL, "image/png", "image/jpeg", 1)), "MIME type"},
		{"remote image", `{"type":"input_image","image_url":"http://127.0.0.1/SECRET"}`, "remote URLs"},
		{"image ID", `{"type":"input_image","file_id":"file_SECRET"}`, "file IDs"},
		{"file ID", `{"type":"input_file","file_id":"file_SECRET"}`, "file IDs"},
		{"remote file", `{"type":"input_file","file_url":"https://example.test/SECRET"}`, "URLs"},
		{"server path", `{"type":"input_file","file_path":"/tmp/SECRET"}`, "paths"},
		{"PDF MIME", `{"type":"input_file","file_data":"data:application/pdf;base64,JVBERi0xLjQ="}`, "PDF extraction"},
		{"PDF signature", `{"type":"input_file","filename":"SECRET.txt","file_data":"JVBERi0xLjQ="}`, "PDF extraction"},
		{"bad UTF-8", `{"type":"input_file","filename":"SECRET.txt","file_data":"/w=="}`, "UTF-8"},
		{"binary file", `{"type":"input_file","filename":"SECRET.txt","file_data":"YQBi"}`, "non-text"},
		{"unknown type", `{"type":"SECRET"}`, "unsupported input part type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"input":[{"role":"user","content":[
				{"type":"input_text","text":"SECRET body"},
				{"type":"input_image","image_url":%q},%s]}]}`, pngURL, tc.part)
			got, err := aeonInputValues([]byte(body))
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("wanted no partial wire and a redacted %q error; returned %d item(s), err=%v", tc.diagnostic, len(got), err)
			}
		})
	}
}

func TestAeonInputValuesLimits(t *testing.T) {
	oversizedFile := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'x'}, aeonInputMaxFile+1))
	image := `{"type":"input_image","image_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(aeonInputTestPNG(t, 0)) + `"}`
	for _, tc := range []struct{ body, diagnostic string }{
		{`{"input":[`, "invalid input JSON"},
		{`{"input":[]}`, "no usable input"},
		// HTML escaping increases the actual JSON size beyond the raw text size.
		{`{"input":[` + image + `,"` + strings.Repeat("<", aeonInputMaxWire/6) + `",` + image + `]}`, "ASB message size limit"},
		{`{"input":[` + strings.Repeat(image+`,`, aeonInputMaxImages) + image + `]}`, "too many input images"},
		{`{"input":[{"type":"input_file","file_data":"` + oversizedFile + `"}]}`, "size limit"},
		{`{"input":[` + strings.Repeat(`"a",`, maxResponsesInputItems) + `"a"]}`, "too many input"},
		{`{"input":[{"role":"user","content":[` + strings.Repeat(`"a",`, maxResponsesInputItems) + `"a"]}]}`, "too many content part"},
	} {
		got, err := aeonInputValues([]byte(tc.body))
		if got != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
			t.Fatalf("wanted no partial wire and a %q error; returned %d item(s), err=%v", tc.diagnostic, len(got), err)
		}
	}
}

func TestAeonFileInspectionAcrossFormerTextLimit(t *testing.T) {
	data := bytes.Repeat([]byte{'f'}, aeonInputMaxFile)
	part := `{"type":"input_file","file_data":"` + base64.StdEncoding.EncodeToString(data) + `"}`
	request := func(count int) []byte {
		return []byte(`{"input":[` + strings.TrimSuffix(strings.Repeat(part+",", count), ",") + `]}`)
	}
	inspected, err := aeonFileInspectionBody(request(5))
	if err != nil || bytes.Count(inspected, data) != 5 {
		t.Fatalf("inspection omitted a valid file: %v", err)
	}
	part = `{"type":"input_file","file_data":"eA=="}`
	if out, err := aeonFileInspectionBody(request(aeonInputMaxFiles + 1)); err == nil || out != nil {
		t.Fatal("inspection accepted too many files")
	}
}

func TestAeonCompletedHistoryPreservesEscapedPayload(t *testing.T) {
	body := []byte(` {"input":[{"type":"function_call","name":"look\"up","call_id":"x","arguments":"{\"html\":\"<hi>\"}"},{"type":"function_call_output","call_id":"x","output":[{"type":"input_text","text":"one\nline"}]},{"role":"user","content":"next?"}]}`)
	out, err := aeonCompletedHistory(body)
	if err != nil {
		t.Fatal(err)
	}
	assertAeonInputWire(t, string(out), `[{"text":{"text":"[assistant]\n[Tool call look\"up] {\"html\":\"\u003chi\u003e\"}\n\n[tool]\n[Result of look\"up]\none\nline\n\nnext?"}}]`)
}

func assertAeonInputWire(t *testing.T, body, want string) {
	t.Helper()
	values, err := aeonInputValues([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(values)
	if err != nil || string(got) != want {
		t.Fatalf("input.values = %s, want %s (err=%v)", got, want, err)
	}
}

func aeonInputTestPNG(t *testing.T, red uint8) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 1, 1))
	im.SetRGBA(0, 0, color.RGBA{R: red, B: 255 - red, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
