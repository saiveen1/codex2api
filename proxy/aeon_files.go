package proxy

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	aeonUploadMaxFile     = 1 << 20
	aeonUploadMaxOverhead = 16 << 10
	aeonUploadMaxBody     = aeonUploadMaxFile + aeonUploadMaxOverhead
	aeonFileIDPrefix      = "file-aeon-"
)

var (
	errAeonFileUnavailable = errors.New("aeon: file not found or expired")
	errAeonFileCapacity    = errors.New("Aeon file storage is full; delete files or wait for expiry before retrying")
	errAeonUploadMultipart = errors.New("Send multipart/form-data with one file part and one purpose field")
	errAeonUploadTooLarge  = errors.New("Aeon uploads are limited to 1 MiB per file and 16 KiB of multipart overhead")
	errAeonUploadTextSize  = errors.New("Aeon text and source files are limited to 256 KiB")
	errAeonUploadMedia     = errors.New("Upload nonempty UTF-8 text or source code, or a valid PNG, JPEG or WebP image; PDF and GIF are not supported")
	errAeonUploadImage     = errors.New("Upload a valid PNG, JPEG or WebP with matching MIME type, dimensions at most 4096×4096 and at most 8 million pixels")
	errAeonFileDuplicate   = errors.New("aeon: duplicate file reference or attachment field")
	errAeonFileMixed       = errors.New("aeon: file_id cannot be combined with another attachment source")
	errAeonFileExpansion   = errors.New("aeon: resolved attachments exceed the input size or count limit")

	aeonFiles = newAeonFileStore(aeonFileLimits{
		ttl: 30 * time.Minute, ownerBytes: 8 << 20, totalBytes: 64 << 20, ownerCount: 16, totalCount: 128,
	})
	aeonUploadSlots = make(chan struct{}, 4) // Bound concurrent multipart buffers and image decodes.
)

type aeonFileUpload struct {
	name, purpose, media string
	data                 []byte // Owned by the store after insertion and never mutated.
}

type aeonStoredFile struct {
	aeonFileUpload
	id                   string
	owner                int64
	createdAt, expiresAt time.Time
	timer                *time.Timer
}

type aeonFileLimits struct {
	ttl                    time.Duration
	ownerBytes, totalBytes int
	ownerCount, totalCount int
}

type aeonFileUsage struct{ bytes, count int }

type aeonFileStore struct {
	mu     sync.Mutex
	limits aeonFileLimits
	now    func() time.Time
	files  map[string]*aeonStoredFile
	owners map[int64]aeonFileUsage
	bytes  int
}

func newAeonFileStore(limits aeonFileLimits) *aeonFileStore {
	return &aeonFileStore{
		limits: limits, now: time.Now, files: make(map[string]*aeonStoredFile), owners: make(map[int64]aeonFileUsage),
	}
}

func (s *aeonFileStore) removeLocked(f *aeonStoredFile) {
	f.timer.Stop()
	delete(s.files, f.id)
	s.bytes -= len(f.data)
	use := s.owners[f.owner]
	use.bytes -= len(f.data)
	use.count--
	if use.count == 0 {
		delete(s.owners, f.owner)
	} else {
		s.owners[f.owner] = use
	}
}

func (s *aeonFileStore) put(owner int64, upload aeonFileUpload) (*aeonStoredFile, error) {
	if owner <= 0 {
		return nil, errAeonFileUnavailable
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	id := aeonFileIDPrefix + hex.EncodeToString(random[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, f := range s.files {
		if !now.Before(f.expiresAt) {
			s.removeLocked(f)
		}
	}
	use := s.owners[owner]
	size := len(upload.data)
	if use.count >= s.limits.ownerCount || len(s.files) >= s.limits.totalCount ||
		size > s.limits.ownerBytes-use.bytes || size > s.limits.totalBytes-s.bytes {
		return nil, errAeonFileCapacity
	}
	if _, exists := s.files[id]; exists {
		return nil, errors.New("aeon: file ID collision")
	}
	// Don't retain the upload buffer's spare capacity or a multipart header
	// that the filename may be a small substring of.
	upload.data = bytes.Clone(upload.data)
	upload.name = strings.Clone(upload.name)
	f := &aeonStoredFile{aeonFileUpload: upload, id: id, owner: owner, createdAt: now, expiresAt: now.Add(s.limits.ttl)}
	f.timer = time.AfterFunc(s.limits.ttl, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.files[id] == f {
			s.removeLocked(f)
		}
	})
	s.files[id] = f
	s.owners[owner] = aeonFileUsage{bytes: use.bytes + size, count: use.count + 1}
	s.bytes += size
	return f, nil
}

func (s *aeonFileStore) findLocked(owner int64, id string, now time.Time) *aeonStoredFile {
	if owner <= 0 || len(id) != len(aeonFileIDPrefix)+32 || !strings.HasPrefix(id, aeonFileIDPrefix) {
		return nil
	}
	f := s.files[id]
	if f == nil || f.owner != owner {
		return nil
	}
	if !now.Before(f.expiresAt) {
		s.removeLocked(f)
		return nil
	}
	return f
}

func (s *aeonFileStore) delete(owner int64, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.findLocked(owner, id, s.now())
	if f == nil {
		return false
	}
	s.removeLocked(f)
	return true
}

func aeonFilesOwner(c *gin.Context) int64 {
	owner := requestAPIKeyID(c)
	if owner <= 0 {
		writeOpenAICodedError(c, http.StatusUnauthorized, "invalid_api_key", "An authenticated Aeon API key is required")
		return 0
	}
	row := apiKeyRowFromContext(c)
	if row == nil || row.ID != owner || !isAeonRequest(c) {
		writeOpenAICodedError(c, http.StatusForbidden, "unsupported_channel", "Files are available only to authenticated Aeon API keys")
		return 0
	}
	return owner
}

// aeonUploadFile handles POST /v1/files after API key authentication.
func (h *Handler) aeonUploadFile(c *gin.Context) {
	owner := aeonFilesOwner(c)
	if owner == 0 {
		return
	}
	select {
	case aeonUploadSlots <- struct{}{}:
		defer func() { <-aeonUploadSlots }()
	default:
		writeOpenAICodedError(c, http.StatusTooManyRequests, "file_upload_busy", "Too many concurrent Aeon file uploads; retry shortly")
		return
	}
	upload, err := readAeonFileUpload(c.Writer, c.Request)
	if err != nil {
		switch err {
		case errAeonUploadTooLarge, errAeonUploadTextSize:
			writeOpenAICodedError(c, http.StatusRequestEntityTooLarge, "file_too_large", err.Error())
		case errAeonUploadMedia, errAeonUploadImage:
			writeOpenAICodedError(c, http.StatusUnsupportedMediaType, "unsupported_file_type", err.Error())
		default:
			writeOpenAICodedError(c, http.StatusBadRequest, "invalid_multipart", errAeonUploadMultipart.Error())
		}
		return
	}
	f, err := aeonFiles.put(owner, upload)
	if err != nil {
		if err == errAeonFileCapacity {
			writeOpenAICodedError(c, http.StatusTooManyRequests, "file_capacity_exceeded", err.Error())
		} else {
			writeOpenAICodedError(c, http.StatusInternalServerError, "file_upload_failed", "Could not store the Aeon file")
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id": f.id, "object": "file", "bytes": len(f.data), "created_at": f.createdAt.Unix(),
		"expires_at": f.expiresAt.Unix(), "filename": f.name, "purpose": f.purpose,
	})
}

// aeonDeleteFile handles DELETE /v1/files/:id after API key authentication.
func (h *Handler) aeonDeleteFile(c *gin.Context) {
	owner := aeonFilesOwner(c)
	if owner == 0 {
		return
	}
	id := c.Param("id")
	if !aeonFiles.delete(owner, id) {
		writeOpenAICodedError(c, http.StatusNotFound, "file_not_found", errAeonFileUnavailable.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "object": "file", "deleted": true})
}

func readAeonFileUpload(w http.ResponseWriter, r *http.Request) (aeonFileUpload, error) {
	var upload aeonFileUpload
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	boundary := params["boundary"]
	encoding := r.Header.Get("Content-Encoding")
	if err != nil || media != "multipart/form-data" || len(boundary) == 0 || len(boundary) > 70 || r.Body == nil ||
		len(r.Header.Values("Content-Type")) != 1 || len(r.Header.Values("Content-Encoding")) > 1 ||
		(encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return upload, errAeonUploadMultipart
	}
	if r.ContentLength > aeonUploadMaxBody {
		return upload, errAeonUploadTooLarge
	}
	body := http.MaxBytesReader(w, r.Body, aeonUploadMaxBody)
	defer body.Close()
	// Read the capped envelope first, so even bytes after the final boundary count.
	// A multipart.Reader then reads parts strictly in memory, with no temp files.
	raw, err := io.ReadAll(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return upload, errAeonUploadTooLarge
		}
		return upload, errAeonUploadMultipart
	}
	parts := multipart.NewReader(bytes.NewReader(raw), boundary)
	var declared string
	for {
		part, err := parts.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil || len(part.Header.Values("Content-Disposition")) != 1 ||
			len(part.Header.Values("Content-Type")) > 1 || len(part.Header.Values("Content-Transfer-Encoding")) != 0 {
			return upload, errAeonUploadMultipart
		}
		disp, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil || disp != "form-data" {
			return upload, errAeonUploadMultipart
		}
		filename, hasFilename := params["filename"]
		switch params["name"] {
		case "file":
			if upload.name != "" || !hasFilename {
				return upload, errAeonUploadMultipart
			}
			upload.name = path.Base(strings.ReplaceAll(filename, "\\", "/"))
			if len(upload.name) > 255 || !utf8.ValidString(upload.name) || strings.IndexFunc(upload.name, unicode.IsControl) >= 0 ||
				strings.TrimSpace(upload.name) == "" || upload.name == "." || upload.name == ".." || upload.name == "/" {
				return upload, errAeonUploadMultipart
			}
			upload.data, err = io.ReadAll(io.LimitReader(part, aeonUploadMaxFile+1))
			if err != nil {
				return upload, errAeonUploadMultipart
			}
			if len(upload.data) > aeonUploadMaxFile {
				return upload, errAeonUploadTooLarge
			}
			declared = part.Header.Get("Content-Type")
		case "purpose":
			if upload.purpose != "" || hasFilename {
				return upload, errAeonUploadMultipart
			}
			p, err := io.ReadAll(io.LimitReader(part, 65))
			if err != nil || len(p) == 0 || len(p) > 64 || strings.IndexFunc(string(p), func(r rune) bool {
				return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
			}) >= 0 {
				return upload, errAeonUploadMultipart
			}
			upload.purpose = string(p)
		default:
			return upload, errAeonUploadMultipart
		}
	}
	if upload.name == "" || upload.purpose == "" {
		return upload, errAeonUploadMultipart
	}
	if len(raw)-len(upload.data) > aeonUploadMaxOverhead {
		return upload, errAeonUploadTooLarge
	}
	upload.media, err = aeonUploadMedia(upload.name, declared, upload.data)
	return upload, err
}

func aeonUploadMedia(name, declared string, data []byte) (string, error) {
	media := "application/octet-stream"
	var params map[string]string
	if declared != "" {
		var err error
		media, params, err = mime.ParseMediaType(declared)
		if err != nil {
			return "", errAeonUploadMedia
		}
	}
	if len(data) == 0 || strings.EqualFold(path.Ext(name), ".pdf") {
		return "", errAeonUploadMedia
	}
	detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	switch detected {
	case "image/png", "image/jpeg", "image/webp":
		if media != "application/octet-stream" && media != detected {
			return "", errAeonUploadImage
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || "image/"+format != detected || cfg.Width <= 0 || cfg.Height <= 0 ||
			cfg.Width > 4096 || cfg.Height > 4096 || int64(cfg.Width)*int64(cfg.Height) > aeonInputMaxPixels/2 {
			return "", errAeonUploadImage
		}
		if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
			return "", errAeonUploadImage
		}
		return detected, nil
	}
	if strings.HasPrefix(media, "image/") || !aeonInputTextMedia(media) || !aeonInputTextMedia(detected) {
		return "", errAeonUploadMedia
	}
	if len(data) > aeonInputMaxFile {
		return "", errAeonUploadTextSize
	}
	textMedia := "text/plain"
	switch strings.ToLower(params["charset"]) {
	case "", "utf-8":
	case "us-ascii":
		textMedia += ";charset=us-ascii"
	default:
		return "", errAeonUploadMedia
	}
	if _, err := aeonInputFileText("data:" + textMedia + ";base64," + base64.StdEncoding.EncodeToString(data)); err != nil {
		return "", errAeonUploadMedia
	}
	return textMedia, nil
}

type aeonFileReference struct {
	part               gjson.Result
	id                 string
	image, hasFilename bool
}

// resolveAeonFileIDs inlines stored attachments before Responses input validation.
// Inspect only typed input/content parts and explicit image results, never tool arguments.
func resolveAeonFileIDs(owner int64, body []byte) ([]byte, error) {
	return aeonFiles.resolve(owner, body)
}

func (s *aeonFileStore) resolve(owner int64, body []byte) ([]byte, error) {
	if len(body) > security.MaxRequestBodySize {
		return nil, errAeonFileExpansion
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		return nil, errors.New("aeon: invalid input JSON")
	}
	trimmed := bytes.TrimLeft(body, " \r\n\t")
	root := jsonbody.View(trimmed)
	root.Index = len(body) - len(trimmed)
	if !root.IsObject() {
		return nil, errors.New("aeon: request must be an object")
	}
	input, err := aeonUniqueFileField(root, "input")
	if err != nil {
		return nil, err
	}
	if !input.IsArray() {
		return body, nil
	}
	var refs []aeonFileReference
	var seen map[string]bool
	var files, images int
	collect := func(part, typ gjson.Result) error {
		if typ.Str != "input_file" && typ.Str != "input_image" {
			return nil
		}
		id, err := aeonUniqueFileField(part, "file_id")
		if err != nil || !id.Exists() {
			return err
		}
		if id.Type != gjson.String || len(id.Str) != len(aeonFileIDPrefix)+32 || !strings.HasPrefix(id.Str, aeonFileIDPrefix) {
			return errAeonFileUnavailable
		}
		if seen[id.Str] {
			return errAeonFileDuplicate
		}
		ref := aeonFileReference{part: part, id: id.Str, image: typ.Str == "input_image"}
		part.ForEach(func(key, _ gjson.Result) bool {
			switch key.Str {
			case "file_data", "file_url", "file_path", "file", "image_url", "image_data", "image_path", "source", "url", "path":
				err = errAeonFileMixed
			case "filename":
				if ref.hasFilename {
					err = errAeonFileDuplicate
				}
				ref.hasFilename = true
			}
			return err == nil
		})
		if err != nil {
			return err
		}
		if ref.image {
			images++
		} else {
			files++
		}
		if files > aeonInputMaxFiles || images > aeonInputMaxImages {
			return errAeonFileExpansion
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		seen[id.Str] = true
		refs = append(refs, ref)
		return nil
	}
	err = aeonEachFilePart(input, "input item", func(item gjson.Result) error {
		if !item.IsObject() {
			return nil
		}
		typ, err := aeonUniqueFileField(item, "type")
		if err != nil {
			return err
		}
		toolOutput := aeonOutputKind(typ.Str)
		if typ.Str == "message" || typ.Type == gjson.Null || toolOutput {
			field := "content"
			if toolOutput {
				field = "output"
			}
			content, err := aeonUniqueFileField(item, field)
			if err != nil || !content.IsArray() {
				return err
			}
			return aeonEachFilePart(content, "content part", func(part gjson.Result) error {
				if !part.IsObject() {
					return nil
				}
				typ, err := aeonUniqueFileField(part, "type")
				if err != nil {
					return err
				}
				if toolOutput && typ.Str != "input_image" {
					return nil
				}
				return collect(part, typ)
			})
		}
		return collect(item, typ)
	})
	if errors.Is(err, errAeonFileUnavailable) {
		return nil, errAeonFileUnavailable
	}
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return body, nil
	}
	stored, err := s.snapshot(owner, refs)
	if err != nil {
		return nil, err
	}

	// Images stay encoded on the ASB wire; text files do not. All rewritten
	// attachments still have to fit the shared request-body budget.
	var imageBytes int
	for i, f := range stored {
		if refs[i].image != strings.HasPrefix(f.media, "image/") {
			return nil, errors.New("aeon: use input_image for uploaded images and input_file for uploaded text or source code")
		}
		if refs[i].image {
			imageBytes += len(f.media) + len("data:;base64,") + base64.StdEncoding.EncodedLen(len(f.data))
			if imageBytes > aeonInputMaxWire {
				return nil, errAeonFileExpansion
			}
		}
	}
	parts := make([][]byte, len(refs))
	end, outputSize := 0, len(body)
	for i, ref := range refs {
		start := ref.part.Index
		partEnd := start + len(ref.part.Raw)
		if start < end || partEnd > len(body) || string(body[start:partEnd]) != ref.part.Raw {
			return nil, errors.New("aeon: could not locate attachment in input JSON")
		}
		parts[i] = ref.inline(stored[i])
		outputSize += len(parts[i]) - len(ref.part.Raw)
		end = partEnd
	}
	if outputSize > security.MaxRequestBodySize {
		return nil, errAeonFileExpansion
	}
	out := make([]byte, 0, outputSize)
	end = 0
	for i, ref := range refs {
		out = append(out, body[end:ref.part.Index]...)
		out = append(out, parts[i]...)
		end = ref.part.Index + len(ref.part.Raw)
	}
	return append(out, body[end:]...), nil
}

// Walk zero-based fragments and add their base offsets for splicing the
// original JSON without round-tripping unrelated values or number literals.
func aeonEachFilePart(array gjson.Result, label string, consume func(gjson.Result) error) error {
	base := array.Index
	array.Index = 0
	return aeonEachInput(array, label, func(part gjson.Result) error {
		part.Index += base
		return consume(part)
	})
}

func aeonUniqueFileField(object gjson.Result, field string) (gjson.Result, error) {
	base := object.Index
	object.Index = 0
	var result gjson.Result
	var err error
	object.ForEach(func(key, value gjson.Result) bool {
		if key.Str != field {
			return true
		}
		if result.Exists() {
			err = errAeonFileDuplicate
			return false
		}
		value.Index += base
		result = value
		return true
	})
	return result, err
}

func (s *aeonFileStore) snapshot(owner int64, refs []aeonFileReference) ([]*aeonStoredFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	files := make([]*aeonStoredFile, 0, len(refs))
	for _, ref := range refs {
		f := s.findLocked(owner, ref.id, now)
		if f == nil {
			return nil, errAeonFileUnavailable
		}
		files = append(files, f)
	}
	return files, nil
}

func (ref aeonFileReference) inline(f *aeonStoredFile) []byte {
	out := append(make([]byte, 0, len(ref.part.Raw)+base64.StdEncoding.EncodedLen(len(f.data))), '{')
	ref.part.ForEach(func(key, value gjson.Result) bool {
		if len(out) > 1 {
			out = append(out, ',')
		}
		if key.Str != "file_id" {
			out = append(out, key.Raw...)
			out = append(out, ':')
			out = append(out, value.Raw...)
			return true
		}
		if ref.image {
			out = append(out, `"image_url":"data:`...)
		} else {
			out = append(out, `"file_data":"data:`...)
		}
		out = append(out, f.media...)
		out = append(out, ";base64,"...)
		out = base64.StdEncoding.AppendEncode(out, f.data)
		out = append(out, '"')
		if !ref.image && !ref.hasFilename {
			filename, _ := json.Marshal(f.name)
			out = append(out, `,"filename":`...)
			out = append(out, filename...)
		}
		return true
	})
	return append(out, '}')
}
