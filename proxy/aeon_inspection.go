package proxy

import (
	"fmt"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Inspect the same filename and decoded text sent to ASB; keep the signed
// ingress and the actual executor payload untouched. Never traverse tool args.
func aeonFileInspectionBody(body []byte) ([]byte, error) {
	out := body
	count, total := 0, 0
	visit := func(p gjson.Result, path string, top bool) error {
		kind := p.Get("type").String()
		if kind != "input_file" && kind != "file" {
			return nil
		}
		count++
		if count > aeonInputMaxFiles {
			return errAeonFileExpansion
		}
		var b aeonInputBuilder
		turn := aeonInputTurn{b: &b, first: true}
		if err := turn.file(p); err != nil {
			return err
		}
		text := b.pending.String()
		total += len(text)
		if total > aeonInputMaxText {
			return errAeonFileExpansion
		}
		var v any = map[string]any{"type": "input_text", "text": text}
		if top {
			v = map[string]any{"role": "user", "content": []any{v}}
		}
		var err error
		out, err = sjson.SetBytes(out, path, v)
		return err
	}
	in := gjson.GetBytes(body, "input")
	if !in.IsArray() {
		return body, nil
	}
	var err error
	in.ForEach(func(i, it gjson.Result) bool {
		if !it.IsObject() {
			return true
		}
		p := fmt.Sprintf("input.%d", i.Int())
		if err = visit(it, p, true); err != nil {
			return false
		}
		if it.Get("type").String() != "message" && it.Get("type").String() != "" {
			return true
		}
		ct := it.Get("content")
		if ct.IsArray() {
			ct.ForEach(func(j, part gjson.Result) bool {
				if k := part.Get("type").String(); k == "input_file" || k == "file" {
					err = visit(part, fmt.Sprintf("%s.content.%d", p, j.Int()), false)
				}
				return err == nil
			})
		}
		return err == nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
