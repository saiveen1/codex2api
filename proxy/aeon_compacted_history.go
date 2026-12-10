package proxy

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const aeonAssistantItemsField = "_aeon_assistant_items"

func aeonPolicyMessage(item gjson.Result) bool {
	role := item.Get("role").Str
	return role == "system" || role == "developer" || item.Get("type").Str == "additional_tools"
}

// ASB reads a single text part and a plain content string identically.
func aeonPolicyDigest(item gjson.Result) aeonDigest {
	content := item.Get("content")
	if item.Get("type").Str != "additional_tools" && content.IsArray() && content.Get("#").Int() == 1 {
		part := content.Get("0")
		if part.Get("type").Str == "input_text" && part.Get("text").Type == gjson.String && aeonOnlyFields(part, "type", "text") {
			raw, err := sjson.SetRaw(item.Raw, "content", part.Get("text").Raw)
			if err == nil {
				return aeonDigestJSON(raw, true)
			}
		}
	}
	return aeonDigestJSON(item.Raw, true)
}

func aeonMatchesReplayPrefix(items []gjson.Result, p *aeonParked) bool {
	matches := func(items []gjson.Result, want aeonHistoryDigest) bool {
		if len(items) != want.count || want.count == 0 {
			return false
		}
		var got aeonHistoryDigest
		for _, item := range items {
			got.add(aeonDigestJSON(item.Raw, true))
		}
		return got == want
	}
	if matches(items, p.history) {
		return true
	}

	// Older conversation content can be summarized or omitted. Only the
	// original assistant output binds this replay to the parked tool batch.
	start := len(items) - p.lastOutput.count
	hasOutput := start >= 0 && matches(items[start:], p.lastOutput)
	if hasOutput {
		items = items[:start]
	}
	var policy aeonHistoryDigest
	for _, item := range items {
		if aeonPolicyMessage(item) {
			policy.add(aeonPolicyDigest(item))
		}
	}
	// Omitted instructions remain on the attached thread. When supplied,
	// the ordered policy messages must match the original commitment.
	if !hasOutput {
		// A result-only request can repeat the parked system instructions.
		return policy.count == len(items) && policy == p.policyHistory
	}
	return policy.count == 0 || policy == p.policyHistory
}
