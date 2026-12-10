package proxy

import (
	"strings"

	"github.com/tidwall/gjson"
)

func aeonMatchesReplayPrefix(items []gjson.Result, p *aeonParked) bool {
	digest := func(items []gjson.Result) (d aeonHistoryDigest) {
		for _, item := range items {
			d.add(aeonDigestJSON(item.Raw, true))
		}
		return d
	}
	if len(items) == p.history.count || len(items) == p.lastOutput.count {
		full := digest(items)
		if full == p.history || full == p.lastOutput {
			return true
		}
	}

	// PI replaces older messages with a checkpoint while keeping the live
	// tool turn. Only the exact parked output can identify that retained tail.
	start := len(items) - p.lastOutput.count
	if start <= 0 || p.lastOutput.count == 0 {
		return false
	}
	for _, item := range items[:start] {
		if item.Get("role").Str != "user" {
			continue
		}
		content := item.Get("content")
		if content.IsArray() {
			content = content.Get("0.text")
		}
		if (strings.HasPrefix(content.Str, "The conversation history before this point was compacted into the following summary:") ||
			strings.HasPrefix(content.Str, "This harness-generated checkpoint is newer than the original request above.")) &&
			strings.Contains(content.Str, "\n<summary>\n") && strings.Contains(content.Str, "\n</summary>") {
			return digest(items[start:]) == p.lastOutput
		}
	}
	return false
}
