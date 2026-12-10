package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
)

// Only the turn goroutine writes events. Closing the consumer cancels Attach
// as well as unblocking a write if a client leaves between events.
type aeonStreamBody struct {
	*io.PipeReader
	delivery   aeonDeliveryNotice
	cancel     context.CancelFunc
	actual     atomic.Value // confirmed tier may change after headers
	usageState atomic.Value
	late       atomic.Pointer[aeonReceipt]
	evidence   atomic.Value // aeonUsageEvidence after terminal validation
}

func (b *aeonStreamBody) Close() error { b.cancel(); return b.PipeReader.Close() }

type aeonLiveStream struct {
	id             string
	w              io.Writer
	body           *aeonStreamBody
	ready          func(*AeonResponsesResult)
	base           map[string]any
	seq, textBytes int
	err            error
	copy           *aeonDeliveryCopy
	copyTier       string
	prefix         *aeonDeliveryBuffer
	clientWriter   io.Writer
}

func (s *aeonLiveStream) emit(event string, payload map[string]any) {
	if s.err != nil {
		return
	}
	payload["type"], payload["sequence_number"] = event, s.seq
	raw, err := json.Marshal(payload)
	if err == nil && len(raw)+len("data: ") > maxSSELineBytes {
		err = errors.New("ASB encoded event exceeds the gateway SSE line budget")
	}
	if err == nil {
		_, err = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, raw)
	}
	if err == nil {
		s.seq++
	}
	s.err = err
}
func (s *aeonLiveStream) start(r *AeonResponsesResult) {
	if s.base != nil {
		return
	}
	s.base = map[string]any{"id": s.id, "object": "response", "created_at": time.Now().Unix(), "model": r.Model}
	if s.ready != nil {
		s.ready(r)
	}
	s.emit("response.created", map[string]any{"response": mergeAeonMap(s.base, map[string]any{"status": "in_progress", "output": []any{}})})
}
func (s *aeonLiveStream) delta(r *AeonResponsesResult, text string) error {
	if text == "" {
		return nil
	}
	s.start(r)
	id := "msg_" + s.id
	if s.textBytes == 0 {
		s.emit("response.output_item.added", map[string]any{"item_id": id, "output_index": 0, "item": map[string]any{"type": "message", "id": id, "role": "assistant", "status": "in_progress", "content": []any{}}})
		s.emit("response.content_part.added", map[string]any{"item_id": id, "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	}
	s.emit("response.output_text.delta", map[string]any{"item_id": id, "output_index": 0, "content_index": 0, "delta": text})
	s.textBytes += len(text)
	return s.err
}

// Only the suffix is buffered: output_text.delta has already reached the reader.
// A parked tool must be claimable before its call ID reaches a client.
func (s *aeonLiveStream) prepareTerminal(result *AeonResponsesResult) (func() error, error) {
	var tail bytes.Buffer
	next := *s
	next.w, next.body, next.ready = &tail, nil, nil
	if err := next.finish(result); err != nil {
		return nil, err
	}
	return func() error {
		if s.base == nil {
			s.base = next.base
			s.ready(result)
		}
		s.seq = next.seq
		s.body.actual.Store(result.ActualServiceTier)
		s.body.usageState.Store(result.usageState())
		s.body.late.Store(result.late)
		s.body.evidence.Store(result.evidence)
		if s.copy != nil {
			_, _ = s.prefix.Write(tail.Bytes())
			s.w = s.clientWriter
			if !s.prefix.full {
				s.copy.wire = s.prefix.Bytes()
				s.copy.header = aeonStreamHeaders(result, s.copyTier)
				s.body.delivery.arm(sync.OnceFunc(s.copy.save))
			}
		}
		_, err := tail.WriteTo(s.w)
		return err
	}, nil
}

func aeonStreamHeaders(r *AeonResponsesResult, tier string) http.Header {
	h := http.Header{"Content-Type": []string{"text/event-stream"}}
	h.Set("X-Aeon-Thread-Id", r.ThreadID)
	h.Set("X-Aeon-Turn-Id", r.TurnID)
	h.Set(aeonActualTierHeader, r.ActualServiceTier)
	h.Set(aeonRequestedTierHeader, tier)
	return h
}

func aeonRunStream(parent context.Context, id, tier string, run func(context.Context, *aeonLiveStream) (*http.Response, error)) (*http.Response, error) {
	ctx, cancel := context.WithCancel(parent)
	rd, wr := io.Pipe()
	body := &aeonStreamBody{PipeReader: rd, cancel: cancel}
	stop := context.AfterFunc(parent, func() { _ = rd.CloseWithError(parent.Err()) })
	type reply struct {
		resp *http.Response
		err  error
	}
	ready := make(chan reply, 1)
	s := &aeonLiveStream{id: id, w: wr, body: body}
	s.ready = func(r *AeonResponsesResult) {
		h := aeonStreamHeaders(r, tier)
		ready <- reply{resp: &http.Response{StatusCode: 200, Status: "200 OK", Header: h, Body: body, ContentLength: -1}}
	}
	go func() {
		defer stop()
		defer cancel()
		defer wr.Close()
		resp, err := run(withAeonResultDelta(ctx, s.delta), s)
		if s.base == nil {
			_ = rd.Close()
			ready <- reply{resp, err}
			return
		}
		if err == nil && resp == nil {
			return
		}
		// Do not reflect transport details, input, or tool output in a mid-stream error.
		code, msg := "asb_stream_error", "ASB stream did not complete"
		if resp != nil && resp.Body != nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if v := gjson.GetBytes(raw, "error.code").String(); v != "" {
				code = v
			}
		}
		s.err = nil
		s.emit("response.failed", map[string]any{"response": mergeAeonMap(s.base, map[string]any{"status": "failed", "error": map[string]any{"code": code, "message": msg}})})
	}()
	out := <-ready
	return out.resp, out.err
}
