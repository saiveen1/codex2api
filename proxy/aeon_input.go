package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/codex2api/security"
	"github.com/tidwall/gjson"
	_ "golang.org/x/image/webp"
)

const (
	// Only messages containing images are subject to the ASB forwarding limit.
	aeonInputMaxWire   = (4 << 20) - (256 << 10)
	aeonInputMaxImages = 500 // Includes images in replayed messages and tool outputs; byte and pixel budgets apply across the request.
	aeonInputMaxImage  = 2 << 20
	aeonInputMaxPixels = 16_000_000 // across all images; each is limited to half this
	aeonInputMaxFiles  = 8
	aeonInputMaxFile   = 256 << 10
)

// aeonInputValues translates Responses input to ASB AddUserMessage input.values.
// ASB has no per-item role here, so keep the existing role labels in text and
// preserve the order of text and images. Tool continuation happens before this
// conversion. On failure, return no partial input and do not expose payloads.
func aeonInputValues(body []byte) ([]any, error) {
	if len(body) > security.MaxRequestBodySize {
		return nil, errors.New("aeon: request body exceeds input limit")
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		return nil, errors.New("aeon: invalid input JSON")
	}
	root := jsonbody.View(body)
	if !root.IsObject() {
		return nil, errors.New("aeon: request must be an object")
	}
	var b aeonInputBuilder
	if instructions := root.Get("instructions"); instructions.Type != gjson.Null {
		if instructions.Type != gjson.String {
			return nil, errors.New("aeon: instructions must be text")
		}
		b.text(instructions.String(), "")
	}
	input := root.Get("input")
	switch {
	case input.Type == gjson.String:
		b.text(input.String(), "\n\n")
	case input.IsArray():
		if err := aeonEachInput(input, "input item", b.item); err != nil {
			return nil, err
		}
	case input.Type == gjson.Null: // instructions alone are allowed, as in the text path
	default:
		return nil, errors.New("aeon: input must be text or an array")
	}
	b.flush()
	if len(b.values) == 0 || (!b.hasText && b.images == 0) {
		return nil, errors.New("aeon: request contains no usable input")
	}
	if b.images > 0 {
		// Reject rather than silently dropping any image. Escaping may increase
		// the size, but can never shrink it below the unescaped content size.
		if b.imageBytes+b.textBytes > aeonInputMaxWire {
			return nil, errors.New("aeon: image input exceeds ASB message size limit")
		}
		wire, err := json.Marshal(b.values)
		if err != nil || len(wire) > aeonInputMaxWire {
			return nil, errors.New("aeon: image input exceeds ASB message size limit")
		}
	}
	return b.values, nil
}

func aeonEachInput(array gjson.Result, label string, consume func(gjson.Result) error) error {
	var err error
	i := 0
	array.ForEach(func(_, value gjson.Result) bool {
		// Bound each array independently, without counting a message and its
		// content against one transcript-wide part limit.
		if i >= maxResponsesInputItems {
			err = fmt.Errorf("aeon: too many %s entries", label)
			return false
		}
		if cause := consume(value); cause != nil {
			err = fmt.Errorf("%s %d: %w", label, i, cause)
			return false
		}
		i++
		return true
	})
	return err
}

type aeonInputBuilder struct {
	values                []any
	pending               strings.Builder
	textBytes, imageBytes int
	images, files         int
	pixels                int64
	hasText               bool
}

func (b *aeonInputBuilder) text(text, sep string) {
	if text == "" {
		return
	}
	if b.pending.Len() == 0 {
		sep = ""
	}
	b.textBytes += len(sep) + len(text)
	b.pending.WriteString(sep)
	b.pending.WriteString(text)
}

func (b *aeonInputBuilder) flush() {
	if b.pending.Len() != 0 {
		text := b.pending.String()
		b.hasText = b.hasText || strings.TrimSpace(text) != ""
		b.values = append(b.values, map[string]any{"text": map[string]any{"text": text}})
		b.pending.Reset()
	}
}

func (b *aeonInputBuilder) item(item gjson.Result) error {
	if item.IsObject() {
		typ, role := item.Get("type"), item.Get("role")
		switch {
		case typ.String() == "message" || (typ.String() == "" && (role.Exists() || item.Get("content").Exists())):
			if role.Type != gjson.Null && role.Type != gjson.String {
				return errors.New("aeon: invalid message role")
			}
			label := ""
			switch role.String() {
			case "", "user":
			case "assistant", "system", "developer", "tool":
				label = "[" + role.String() + "]"
			default:
				return errors.New("aeon: unsupported message role")
			}
			return b.content(item.Get("content"), label)
		case typ.String() == "function_call_output" || typ.String() == "custom_tool_call_output":
			// Historical results only; this does not resume a parked turn.
			return b.content(item.Get("output"), "[tool result]")
		case typ.String() == "web_search_call":
			// Preserve a completed hosted search as history in AddUserMessage.
			action := item.Get("action")
			if item.Get("status").Str != "completed" || !action.IsObject() {
				return errors.New("aeon: expected a completed web search with an action")
			}
			b.text("[historical web search]\n"+action.Raw, "\n\n")
			return nil
		case typ.String() == "reasoning" || typ.String() == "function_call" || typ.String() == "custom_tool_call":
			// These items carry protocol state, not user-visible input parts.
			return nil
		}
	}
	turn := aeonInputTurn{b: b, first: true}
	return turn.part(item)
}

func (b *aeonInputBuilder) content(content gjson.Result, label string) error {
	turn := aeonInputTurn{b: b, label: label, first: true}
	switch {
	case content.Type == gjson.String:
		return turn.text(content.String())
	case content.IsArray():
		return aeonEachInput(content, "content part", turn.part)
	case content.Type == gjson.Null:
		return nil // empty historical messages carry no content
	default:
		return errors.New("aeon: content must be text or an array")
	}
}

type aeonInputTurn struct {
	b     *aeonInputBuilder
	label string
	first bool
}

func (t *aeonInputTurn) text(text string) error {
	if text == "" {
		return nil
	}
	if t.first {
		t.first = false
		if t.label != "" {
			t.b.text(t.label, "\n\n")
			t.b.text(text, "\n")
		} else {
			t.b.text(text, "\n\n")
		}
	} else {
		t.b.text(text, "\n")
	}
	return nil
}

func (t *aeonInputTurn) part(part gjson.Result) error {
	if part.Type == gjson.String {
		return t.text(part.String())
	}
	if !part.IsObject() {
		return errors.New("aeon: invalid input part")
	}
	typ := part.Get("type")
	switch {
	case typ.String() == "", typ.String() == "text", typ.String() == "input_text", typ.String() == "output_text", typ.String() == "refusal":
		text := part.Get("text")
		if typ.String() == "refusal" {
			text = part.Get("refusal")
		}
		if text.Type != gjson.String {
			return errors.New("aeon: input text must be a string")
		}
		return t.text(text.String())
	case typ.String() == "input_image", typ.String() == "image_url", typ.String() == "image", typ.String() == "computer_screenshot":
		return t.image(part)
	case typ.String() == "input_file", typ.String() == "file":
		return t.file(part)
	default:
		return errors.New("aeon: unsupported input part type")
	}
}

func (t *aeonInputTurn) image(part gjson.Result) error {
	b := t.b
	if b.images >= aeonInputMaxImages {
		return errors.New("aeon: too many input images")
	}
	if part.Get("file_id").Type != gjson.Null {
		return errors.New("aeon: image file IDs are unsupported; use inline image data")
	}
	var media, payload string
	imageURL, source := part.Get("image_url"), part.Get("source")
	if source.Get("type").String() == "base64" && !imageURL.Exists() {
		media, payload = source.Get("media_type").String(), source.Get("data").String()
		if media == "" {
			media = "image/png" // matches the reference client's base64 image alias
		}
	} else {
		if source.Get("type").String() == "url" && !imageURL.Exists() {
			imageURL = source.Get("url")
		} else if imageURL.IsObject() {
			imageURL = imageURL.Get("url")
		}
		var ok, encoded bool
		media, _, payload, encoded, ok = aeonInputDataURL(imageURL.String())
		if !ok || !encoded {
			return errors.New("aeon: images require an inline base64 data URL; remote URLs and paths are unsupported")
		}
	}
	media = strings.ToLower(media)
	switch media {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return errors.New("aeon: only PNG, JPEG and WebP images are supported")
	}
	data, err := aeonInputBase64(payload, aeonInputMaxImage)
	if err != nil {
		return err
	}
	b.imageBytes += len("data:;base64,") + len(media) + base64.StdEncoding.EncodedLen(len(data))
	if b.imageBytes+b.textBytes > aeonInputMaxWire {
		return errors.New("aeon: image input exceeds ASB message size limit")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || "image/"+format != media || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 4096 || cfg.Height > 4096 {
		return errors.New("aeon: invalid image, mismatched MIME type, or dimensions exceed limit")
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > aeonInputMaxPixels/2 || b.pixels+pixels > aeonInputMaxPixels {
		return errors.New("aeon: input exceeds image pixel limit")
	}
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return errors.New("aeon: corrupt image data")
	}
	if t.first && t.label != "" {
		b.text(t.label, "\n\n")
	}
	t.first = false
	b.flush()
	b.images++
	b.pixels += pixels
	b.values = append(b.values, map[string]any{"image": map[string]any{"image": map[string]any{
		"url": "data:" + media + ";base64," + base64.StdEncoding.EncodeToString(data),
	}}})
	return nil
}

func (t *aeonInputTurn) file(part gjson.Result) error {
	if t.b.files >= aeonInputMaxFiles {
		return errors.New("aeon: too many input files")
	}
	if nested := part.Get("file"); nested.Type != gjson.Null {
		if !nested.IsObject() {
			return errors.New("aeon: file IDs are unsupported; use inline file_data")
		}
		for _, field := range []string{"file_id", "file_url", "file_path", "path", "file_data", "filename"} {
			if part.Get(field).Type != gjson.Null {
				return errors.New("aeon: mixed inline file fields are unsupported")
			}
		}
		part = nested
	}
	for _, field := range []string{"file_id", "file_url", "file_path", "path"} {
		if part.Get(field).Type != gjson.Null {
			return errors.New("aeon: file IDs, URLs, and paths are unsupported; use inline file_data")
		}
	}
	filename, value := part.Get("filename"), part.Get("file_data")
	if (filename.Type != gjson.Null && filename.Type != gjson.String) || len(filename.String()) > 255 || value.Type != gjson.String {
		return errors.New("aeon: expected inline file_data and an optional filename")
	}
	name := path.Base(strings.ReplaceAll(filename.String(), "\\", "/"))
	if strings.EqualFold(path.Ext(name), ".pdf") {
		return errors.New("aeon: PDF extraction is unsupported; send extracted UTF-8 text")
	}
	data, err := aeonInputFileText(value.String())
	if err != nil {
		return err
	}
	t.b.files++
	if name == "." || name == "/" || name == ".." {
		name = "attachment"
	}
	return t.text(fmt.Sprintf("[file %q]\n%s\n[/file]", name, data))
}

func aeonInputFileText(value string) ([]byte, error) {
	payload, encoded, charset := value, true, ""
	if strings.HasPrefix(value, "data:") {
		media, params, data, b64, ok := aeonInputDataURL(value)
		if !ok {
			return nil, errors.New("aeon: invalid file data URL")
		}
		if media == "application/pdf" {
			return nil, errors.New("aeon: PDF extraction is unsupported; send extracted UTF-8 text")
		}
		if !aeonInputTextMedia(media) {
			return nil, errors.New("aeon: unsupported file media type; use inline UTF-8 text")
		}
		charset = strings.ToLower(params["charset"])
		if charset != "" && charset != "utf-8" && charset != "us-ascii" {
			return nil, errors.New("aeon: file charset must be UTF-8 or ASCII")
		}
		payload, encoded = data, b64
	}
	var data []byte
	if encoded {
		var err error
		data, err = aeonInputBase64(payload, aeonInputMaxFile)
		if err != nil {
			return nil, err
		}
	} else {
		if len(payload) > 3*aeonInputMaxFile {
			return nil, errors.New("aeon: inline file exceeds size limit")
		}
		text, err := url.PathUnescape(payload) // data URL '+' is literal; this performs no I/O.
		if err != nil {
			return nil, errors.New("aeon: invalid file data URL encoding")
		}
		data = []byte(text)
		if len(data) > aeonInputMaxFile {
			return nil, errors.New("aeon: inline file exceeds size limit")
		}
	}
	text := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if bytes.HasPrefix(text, []byte("%PDF-")) {
		return nil, errors.New("aeon: PDF extraction is unsupported; send extracted UTF-8 text")
	}
	if len(text) == 0 || !utf8.Valid(data) {
		return nil, errors.New("aeon: file must contain nonempty UTF-8 text")
	}
	for _, r := range string(data) {
		if (charset == "us-ascii" && r > unicode.MaxASCII) || (unicode.IsControl(r) && r != '\t' && r != '\r' && r != '\n') {
			return nil, errors.New("aeon: file contains non-text data or violates its charset")
		}
	}
	return data, nil
}

func aeonInputTextMedia(media string) bool {
	if strings.HasPrefix(media, "text/") || strings.HasSuffix(media, "+json") || strings.HasSuffix(media, "+xml") {
		return true // forward as source text, never interpret markup or execute code
	}
	switch media {
	case "application/octet-stream", "application/json", "application/ndjson", "application/x-ndjson", "application/xml",
		"application/yaml", "application/x-yaml", "application/toml", "application/javascript", "application/typescript",
		"application/sql", "application/x-sh", "application/x-httpd-php", "application/x-python-code", "application/x-tex":
		return true
	}
	return false
}

func aeonInputDataURL(value string) (media string, params map[string]string, payload string, base64Encoded, ok bool) {
	if !strings.HasPrefix(value, "data:") {
		return "", nil, "", false, false
	}
	header, payload, found := strings.Cut(value[len("data:"):], ",")
	if !found || len(header) > 255 {
		return "", nil, "", false, false
	}
	base64Encoded = strings.HasSuffix(strings.ToLower(header), ";base64")
	if base64Encoded {
		header = header[:len(header)-len(";base64")]
	}
	if header == "" || strings.HasPrefix(header, ";") {
		header = "text/plain" + header
	}
	media, params, err := mime.ParseMediaType(header)
	return media, params, payload, base64Encoded, err == nil
}

func aeonInputBase64(value string, maxBytes int) ([]byte, error) {
	if len(value) > base64.StdEncoding.EncodedLen(maxBytes) {
		return nil, errors.New("aeon: inline attachment exceeds size limit")
	}
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return nil, errors.New("aeon: invalid inline base64 attachment")
	}
	encoding := base64.RawStdEncoding
	if strings.HasSuffix(value, "=") {
		encoding = base64.StdEncoding
	}
	data, err := encoding.Strict().DecodeString(value)
	if err != nil {
		return nil, errors.New("aeon: invalid inline base64 attachment")
	}
	if len(data) > maxBytes {
		return nil, errors.New("aeon: inline attachment exceeds size limit")
	}
	return data, nil
}
