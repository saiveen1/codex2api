package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"strings"

	"golang.org/x/image/draw"
)

var errAeonImageBudget = errors.New("aeon: text and images exceed ASB message size limit after image sizing")

// Fit one RPC at a time. The URL payload uses only JSON-safe ASCII, so replacing
// it changes the encoded length by exactly the difference in string lengths.
func aeonFitImageValues(values []any, images []map[string]any, field string, textBytes int) error {
	if len(images) == 0 {
		return nil
	}
	if textBytes >= aeonInputMaxWire {
		return errAeonImageBudget
	}
	wire, err := json.Marshal(values)
	if err != nil {
		return err
	}
	excess := len(wire) - aeonInputMaxWire
	if excess <= 0 {
		return nil
	}
	var imageBytes int
	for _, slot := range images {
		imageBytes += len(slot[field].(string))
	}
	if excess >= imageBytes {
		return errAeonImageBudget
	}

	// Prefer full resolution. Visit earlier images first and stop as soon as
	// the message fits, leaving more recent screenshots byte-identical.
	for _, resize := range []bool{false, true} {
		for _, slot := range images {
			url := slot[field].(string)
			target := max(1, len(url)-excess)
			candidate := aeonSmallerImage(url, target, resize)
			saved := len(url) - len(candidate)
			slot[field] = candidate
			excess -= saved
			if excess <= 0 {
				return nil
			}
		}
	}
	return errAeonImageBudget
}

// The input was already decoded and validated. Inspect container headers so a
// metadata name occurring in pixels or a text comment has no effect.
func aeonPreserveImageMetadata(header string, data []byte) bool {
	switch header {
	case "data:image/webp;base64":
		// VP8X feature bits declare EXIF and animation in extended WebP.
		return len(data) >= 21 && string(data[12:16]) == "VP8X" && data[20]&(0x08|0x02) != 0
	case "data:image/png;base64":
		for pos := 8; pos <= len(data)-12; {
			switch string(data[pos+4 : pos+8]) {
			case "acTL", "eXIf":
				return true
			}
			size := int64(binary.BigEndian.Uint32(data[pos:]))
			if size > int64(len(data)-pos-12) {
				return true
			}
			pos += int(size) + 12
		}
	case "data:image/jpeg;base64":
		for pos := 2; pos < len(data) && data[pos] == 0xff; {
			for pos < len(data) && data[pos] == 0xff {
				pos++
			}
			if pos >= len(data)-2 || data[pos] == 0xda || data[pos] == 0xd9 {
				break
			}
			marker := data[pos]
			pos++
			size := int(binary.BigEndian.Uint16(data[pos:]))
			if size < 2 || size > len(data)-pos {
				return true
			}
			if marker == 0xe1 && bytes.HasPrefix(data[pos+2:pos+size], []byte("Exif\x00\x00")) {
				return true
			}
			pos += size
		}
	}
	return false
}

// Retain animation and orientation metadata when the standard Go decoders
// cannot reproduce them. Keep transparency on images that need resizing.
func aeonSmallerImage(url string, target int, resize bool) string {
	header, payload, _ := strings.Cut(url, ",")
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || aeonPreserveImageMetadata(header, raw) {
		return url
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return url
	}
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	best := url
	for {
		var img image.Image = src
		if resize {
			if max(width, height) <= 256 {
				return best
			}
			scale := min(0.75, math.Sqrt(float64(target)/float64(len(best))))
			scale = max(scale, 256/float64(max(width, height)))
			width, height = max(1, int(float64(width)*scale)), max(1, int(float64(height)*scale))
			dst := image.NewNRGBA(image.Rect(0, 0, width, height))
			draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, bounds, draw.Src, nil)
			img = dst
		}
		var buf bytes.Buffer
		media := "image/jpeg"
		if opaque, ok := img.(interface{ Opaque() bool }); ok && !opaque.Opaque() {
			media = "image/png"
			err = png.Encode(&buf, img)
		} else {
			err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
		}
		if err != nil {
			return best
		}
		prefix := "data:" + media + ";base64,"
		if len(prefix)+base64.StdEncoding.EncodedLen(buf.Len()) < len(best) {
			best = prefix + base64.StdEncoding.EncodeToString(buf.Bytes())
		}
		if !resize || len(best) <= target {
			return best
		}
	}
}
