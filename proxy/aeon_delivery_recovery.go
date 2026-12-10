package proxy

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"sync"
	"time"
)

// Only consumed continuations are eligible. Identical fresh prompts can
// represent independent model calls and cannot identify a delivery retry.
type aeonDeliveryKey struct {
	owner, account   int64
	credential, tier string
	request          [sha256.Size]byte
}

type aeonDeliveryCopy struct {
	key     aeonDeliveryKey
	header  http.Header
	wire    []byte
	expires time.Time
	timer   *time.Timer // protected by aeonFailedDeliveries
}

var aeonFailedDeliveries = struct {
	sync.Mutex
	entries map[aeonDeliveryKey]*aeonDeliveryCopy
	bytes   int
}{entries: make(map[aeonDeliveryKey]*aeonDeliveryCopy)}

func (c *aeonDeliveryCopy) save() {
	s := &aeonFailedDeliveries
	s.Lock()
	defer s.Unlock()
	if !time.Now().Before(c.expires) || len(c.wire) == 0 || s.entries[c.key] != nil ||
		len(s.entries) >= aeonParkCapacity || len(c.wire) > aeonDeliveryMaxBytes-s.bytes {
		return
	}
	s.entries[c.key] = c
	s.bytes += len(c.wire)
	c.timer = time.AfterFunc(time.Until(c.expires), func() {
		s.Lock()
		defer s.Unlock()
		if s.entries[c.key] == c {
			delete(s.entries, c.key)
			s.bytes -= len(c.wire)
		}
	})
}

// The HTTP router can pin a retry before account selection. The executor also
// checks account, credential and requested tier when consuming the copy.
func aeonDeliveryAccount(owner int64, body []byte) int64 {
	digest := sha256.Sum256(body)
	s := &aeonFailedDeliveries
	s.Lock()
	defer s.Unlock()
	var account int64
	for k, c := range s.entries {
		if k.owner == owner && k.request == digest && time.Now().Before(c.expires) {
			if account != 0 && account != k.account {
				return 0
			}
			account = k.account
		}
	}
	return account
}

func (k aeonDeliveryKey) take() *http.Response {
	s := &aeonFailedDeliveries
	s.Lock()
	defer s.Unlock()
	c := s.entries[k]
	if c == nil || !time.Now().Before(c.expires) {
		return nil
	}
	c.timer.Stop()
	delete(s.entries, k)
	s.bytes -= len(c.wire)
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: c.header.Clone(),
		Body:          &aeonDeliveryReader{ReadCloser: io.NopCloser(bytes.NewReader(c.wire)), failure: sync.OnceFunc(c.save), replay: true},
		ContentLength: int64(len(c.wire))}
}

type aeonDeliveryReader struct {
	io.ReadCloser
	failure func()
	replay  bool
}

// Keep io.Copy's destination error visible even when it selects WriterTo.
func (b *aeonReceiptBody) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(w, b.ReadCloser)
}

func (r *aeonDeliveryReader) WriteTo(w io.Writer) (int64, error) {
	n, err := io.Copy(w, r.ReadCloser)
	if err != nil {
		r.failure() // the source is an immutable bytes.Reader
	}
	return n, err
}

type aeonDeliveryWriter struct {
	writer io.Writer
	notice *aeonDeliveryNotice
}

func (w aeonDeliveryWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.notice.fail()
	}
	return n, err
}

func (b *aeonStreamBody) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(aeonDeliveryWriter{w, &b.delivery}, b.PipeReader)
}

// Call on a failed downstream write or flush, including after the upstream
// body reached EOF. Closing an upstream reader alone does not prove failure.
func aeonDeliveryFailed(resp *http.Response) {
	if resp == nil {
		return
	}
	switch b := resp.Body.(type) {
	case *aeonStreamBody:
		b.delivery.fail()
	case *aeonReceiptBody:
		if r, ok := b.ReadCloser.(*aeonDeliveryReader); ok {
			r.failure()
		}
	case *aeonDeliveryReader:
		b.failure()
	}
}

func aeonDeliveryReplayed(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	r, ok := resp.Body.(*aeonDeliveryReader)
	return ok && r.replay
}

const aeonDeliveryMaxBytes = 64 << 20

// Capture complete SSE frames up to the cache budget. Dropping an oversized
// copy must not interrupt a successful live delivery.
type aeonDeliveryBuffer struct {
	bytes.Buffer
	full bool
}

func (b *aeonDeliveryBuffer) Write(p []byte) (int, error) {
	if !b.full && len(p) <= aeonDeliveryMaxBytes-b.Len() {
		return b.Buffer.Write(p)
	}
	b.Buffer = bytes.Buffer{}
	b.full = true
	return len(p), nil
}

// A streaming writer can fail before the terminal result is published.
type aeonDeliveryNotice struct {
	mu     sync.Mutex
	failed bool
	save   func()
}

func (n *aeonDeliveryNotice) fail() {
	n.mu.Lock()
	n.failed = true
	save := n.save
	n.mu.Unlock()
	if save != nil {
		save()
	}
}

func (n *aeonDeliveryNotice) arm(save func()) {
	n.mu.Lock()
	n.save = save
	failed := n.failed
	n.mu.Unlock()
	if failed {
		save()
	}
}
