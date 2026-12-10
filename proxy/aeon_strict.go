package proxy

import (
	"errors"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// ASB registers inputSchema but does not promise constrained generation. Only
// publish a strict call if its actual arguments satisfy every declared keyword.
type aeonStrictSchema struct {
	types    map[string]bool
	props    map[string]*aeonStrictSchema
	required map[string]bool
	enum     map[string]bool // string enums only; other enum types fail at registration
	items    *aeonStrictSchema
	closed   bool
}

func aeonCompileStrict(schema gjson.Result) (*aeonStrictSchema, error) {
	if !schema.Exists() {
		schema = gjson.Parse(`{"type":"object"}`)
	}
	return aeonStrictNode(schema, 0)
}

func aeonStrictNode(v gjson.Result, depth int) (*aeonStrictSchema, error) {
	invalid := errors.New("unsupported or malformed ASB strict function schema")
	if depth > 32 || !v.IsObject() {
		return nil, invalid
	}
	s := &aeonStrictSchema{}
	seen := map[string]bool{}
	ok := true
	v.ForEach(func(k, x gjson.Result) bool {
		key := k.Str
		if seen[key] {
			ok = false
			return false
		}
		seen[key] = true
		switch key {
		case "description", "title":
			ok = x.Type == gjson.String
		case "type":
			s.types = map[string]bool{}
			add := func(t gjson.Result) bool {
				switch t.Str {
				case "object", "array", "string", "integer", "number", "boolean", "null":
					if t.Type == gjson.String && !s.types[t.Str] {
						s.types[t.Str] = true
						return true
					}
				}
				return false
			}
			if x.IsArray() {
				x.ForEach(func(_, t gjson.Result) bool { ok = add(t); return ok })
				ok = ok && len(s.types) > 0
			} else {
				ok = add(x)
			}
		case "properties":
			if !x.IsObject() {
				ok = false
				break
			}
			s.props = map[string]*aeonStrictSchema{}
			x.ForEach(func(name, sub gjson.Result) bool {
				if s.props[name.Str] != nil {
					ok = false
					return false
				}
				child, e := aeonStrictNode(sub, depth+1)
				if e != nil {
					ok = false
					return false
				}
				s.props[name.Str] = child
				return true
			})
		case "required", "enum":
			if !x.IsArray() {
				ok = false
				break
			}
			names := map[string]bool{}
			x.ForEach(func(_, t gjson.Result) bool {
				ok = t.Type == gjson.String && !names[t.Str]
				if ok {
					names[t.Str] = true
				}
				return ok
			})
			if key == "required" {
				s.required = names
			} else {
				s.enum = names
				ok = ok && len(names) > 0
			}
		case "additionalProperties":
			ok = x.Type == gjson.True || x.Type == gjson.False
			s.closed = x.Type == gjson.False
		case "items":
			child, e := aeonStrictNode(x, depth+1)
			ok = e == nil
			s.items = child
		default:
			ok = false
		}
		return ok
	})
	if !ok {
		return nil, invalid
	}
	return s, nil
}

// Test integrality directly on the decimal representation. float64 rounds long
// fractional arguments, and arbitrary-precision exponentiation is unnecessary.
func aeonJSONInteger(raw string) bool {
	mantissa, exp := raw, ""
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		mantissa, exp = raw[:i], raw[i+1:]
	}
	mantissa = strings.TrimPrefix(mantissa, "-")
	frac := 0
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		frac = len(mantissa) - i - 1
		mantissa = mantissa[:i] + mantissa[i+1:]
	}
	significant := strings.TrimRight(mantissa, "0")
	if significant == "" {
		return true
	}
	var exponent int64
	if exp != "" {
		exponent, _ = strconv.ParseInt(exp, 10, 64)
	}
	return exponent >= int64(frac-(len(mantissa)-len(significant)))
}

func (s *aeonStrictSchema) matches(args string) bool {
	return gjson.Valid(args) && s.accepts(gjson.Parse(args))
}
func (s *aeonStrictSchema) accepts(v gjson.Result) bool {
	typ := "null"
	switch v.Type {
	case gjson.True, gjson.False:
		typ = "boolean"
	case gjson.String:
		typ = "string"
	case gjson.Number:
		typ = "number"
	case gjson.JSON:
		if v.IsObject() {
			typ = "object"
		} else {
			typ = "array"
		}
	}
	if len(s.types) > 0 && !s.types[typ] && !(typ == "number" && s.types["integer"] && aeonJSONInteger(v.Raw)) {
		return false
	}
	if s.enum != nil && (typ != "string" || !s.enum[v.Str]) {
		return false
	}
	ok := true
	switch typ {
	case "object":
		seen := map[string]bool{}
		v.ForEach(func(k, x gjson.Result) bool {
			child := s.props[k.Str]
			ok = !seen[k.Str] && (child == nil && !s.closed || child != nil && child.accepts(x))
			seen[k.Str] = true
			return ok
		})
		for k := range s.required {
			if !seen[k] {
				return false
			}
		}
	case "array":
		if s.items != nil {
			v.ForEach(func(_, x gjson.Result) bool { ok = s.items.accepts(x); return ok })
		}
	}
	return ok
}
