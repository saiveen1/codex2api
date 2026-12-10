package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"time"

	"github.com/tidwall/gjson"
)

// Only a bounded number of finished HTTP requests can retain an upstream stream.
var aeonUsageReaders = make(chan struct{}, 64)

type aeonUsageEvidence struct {
	Turn       string `json:"turn"`
	Tool       bool   `json:"tool,omitempty"`
	Receipts   int    `json:"receipts"`
	Cumulative int64  `json:"upstream_total,omitempty"`
}

type aeonReceipt struct {
	done        chan struct{}
	cancel      context.CancelFunc
	usage       *UsageInfo
	fingerprint aeonDigest
	cumulative  int64
}

type aeonReceiptBody struct {
	io.ReadCloser
	receipt  *aeonReceipt
	evidence aeonUsageEvidence
}

// Start a scanner pump only when a tool batch or terminal event has a deadline.
// Once the response is delivered the same scanner can collect a late receipt.
func aeonTailFrames(ctx context.Context, scanner *bufio.Scanner) <-chan []byte {
	frames := make(chan []byte)
	go func() {
		defer close(frames)
		for scanner.Scan() {
			frame := bytes.Clone(scanner.Bytes())
			select {
			case frames <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	return frames
}

// Each distinct last receipt describes one model call within the turn.
func (r *AeonResponsesResult) addUsage(usage map[string]any) bool {
	if r.Usage == nil {
		r.Usage = usage
		return true
	}
	return addAeonCounts(r.Usage, usage)
}

func addAeonCounts(dst, src map[string]any) bool {
	for key, value := range src {
		switch count := value.(type) {
		case int64:
			prior, _ := dst[key].(int64)
			if count > (1<<63-1)-prior {
				return false
			}
			dst[key] = prior + count
		case map[string]any:
			prior, ok := dst[key].(map[string]any)
			if !ok {
				dst[key] = count
			} else if !addAeonCounts(prior, count) {
				return false
			}
		}
	}
	return true
}

func aeonUsageFingerprint(params gjson.Result, usage map[string]any) aeonDigest {
	// The cumulative snapshot distinguishes successive equally sized model calls.
	// Without it identical receipts on reattach have ambiguous ownership.
	total := params.Get("tokenUsage.total")
	// Keep full precision even for a long-lived thread's int64 counters.
	cumulative := aeonDigestJSON(total.Raw, false)
	raw, _ := json.Marshal([]any{cumulative, usage})
	return sha256.Sum256(raw)
}

// The tool's completion belongs to the parked request. A new assistant item
// or tool request belongs to the next model step, even with the same turn ID.
func aeonNextGeneration(frame []byte, thread, turn string, calls []aeonToolCallItem) bool {
	result := gjson.GetBytes(frame, "result")
	if call := result.Get("serverRequest.itemToolCall"); call.Exists() && call.Get("params.turnId").String() == turn {
		id := aeonRequestID(call.Get("id"))
		for _, pending := range calls {
			if pending.RequestID == id {
				return false
			}
		}
		return true
	}
	n := result.Get("notification")
	event := n.Get("@keys.0").String()
	p := n.Get(event + ".params")
	if id := p.Get("threadId").String(); id != "" && id != thread {
		return false
	}
	if event == "turnCompleted" {
		return p.Get("turn.id").String() == turn
	}
	if p.Get("turnId").String() != turn {
		return false
	}
	switch event {
	case "itemStarted", "itemCompleted":
		item := p.Get("item")
		return item.Get("agentMessage").Exists() || item.Get("reasoning").Exists()
	case "itemAgentMessageDelta", "itemReasoningTextDelta", "itemReasoningSummaryTextDelta":
		return true
	}
	return false
}

func collectAeonReceipt(frames <-chan []byte, cancel context.CancelFunc, body io.ReadCloser, thread, turn string, seen map[aeonDigest]bool, calls []aeonToolCallItem) *aeonReceipt {
	select {
	case aeonUsageReaders <- struct{}{}:
	default:
		return nil
	}
	receipt := &aeonReceipt{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(receipt.done)
		defer func() { <-aeonUsageReaders }()
		defer body.Close()
		defer cancel()
		window := 5 * time.Second
		if len(calls) > 0 {
			// Keep listening while the client executes its tool. A continuation
			// ends this wait promptly after it submits the answers.
			window = 30 * time.Second
		}
		timer := time.AfterFunc(window, cancel)
		defer timer.Stop()
		for frame := range frames {
			if len(calls) > 0 && aeonNextGeneration(frame, thread, turn, calls) {
				return
			}
			p := gjson.GetBytes(frame, "result.notification.threadTokenUsageUpdated.params")
			if p.Get("turnId").String() != turn || turn == "" {
				continue
			}
			if id := p.Get("threadId").String(); id != "" && id != thread {
				continue
			}
			usage := aeonReportedUsage(p.Get("tokenUsage.last"))
			if usage == nil {
				continue
			}
			digest := aeonUsageFingerprint(p, usage)
			if seen[digest] {
				continue
			}
			raw, _ := json.Marshal(usage)
			receipt.usage = extractUsageFromResult(gjson.ParseBytes(raw))
			receipt.cumulative = p.Get("tokenUsage.total.totalTokens").Int()
			receipt.fingerprint = digest
			return
		}
	}()
	return receipt
}
