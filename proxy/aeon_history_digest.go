package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
)

// Canonicalize exact decimals in re-serialized function arguments. Never use
// float64 (which merges distinct integers) or expand an attacker-sized exponent.
func aeonArgumentNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			x[k] = aeonArgumentNumbers(val)
		}
	case []any:
		for i, val := range x {
			x[i] = aeonArgumentNumbers(val)
		}
	case json.Number:
		raw := x.String()
		mant, exp := raw, int64(0)
		if i := strings.IndexAny(raw, "eE"); i >= 0 {
			var err error
			exp, err = strconv.ParseInt(raw[i+1:], 10, 32)
			if err != nil {
				return x
			}
			mant = raw[:i]
		}
		digits, negative := strings.CutPrefix(mant, "-")
		if i := strings.IndexByte(digits, '.'); i >= 0 {
			exp -= int64(len(digits) - i - 1)
			digits = digits[:i] + digits[i+1:]
		}
		digits = strings.TrimLeft(digits, "0")
		if digits == "" {
			return json.Number("0")
		}
		trimmed := strings.TrimRight(digits, "0")
		exp += int64(len(digits) - len(trimmed))
		digits = trimmed
		if negative {
			digits = "-" + digits
		}
		if exp != 0 {
			digits += "e" + strconv.FormatInt(exp, 10)
		}
		return json.Number(digits)
	}
	return v
}

// A parked turn needs to compare a replay of the complete history or just its
// last response, not retrieve individual messages. Keep those commitments in
// constant space and extend the full one across successive tool calls.
type aeonHistoryDigest struct {
	count int
	sum   aeonDigest
}

func (d *aeonHistoryDigest) add(item aeonDigest) {
	var pair [2 * sha256.Size]byte
	copy(pair[:sha256.Size], d.sum[:])
	copy(pair[sha256.Size:], item[:])
	d.sum = sha256.Sum256(pair[:])
	d.count++
}
