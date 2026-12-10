package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/codex2api/security"
	"github.com/tidwall/gjson"
)

type aeonOwnerKey struct{}

func withAeonOwner(ctx context.Context, owner int64) context.Context {
	return context.WithValue(ctx, aeonOwnerKey{}, owner)
}

const (
	aeonChatPrefix    = "resp_aeon_chat_"
	aeonMaxChatTurns  = 256
	aeonParkTTL       = 10 * time.Minute
	aeonParkCapacity  = 256 // per store, including checked-out slots
	aeonMaxChainItems = 512
	aeonMaxChainCalls = 128
)

var errAeonContinuation = errors.New("unknown, expired, consumed or mismatched ASB continuation")

type aeonDigest = [sha256.Size]byte

// Digests, not credentials, media, tool arguments or tool outputs, survive a request.
// Canonical JSON keeps object key ordering immaterial without rounding numbers.
func aeonDigestJSON(raw string, inputItem bool) aeonDigest {
	var v any
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return sha256.Sum256([]byte(raw))
	}
	if inputItem {
		if s, ok := v.(string); ok {
			v = map[string]any{"role": "user", "content": s}
		}
		if m, ok := v.(map[string]any); ok {
			switch m["type"] {
			case "message":
				delete(m, "type")
			case "function_call", "custom_tool_call":
				// SDKs may omit these generated fields when echoing a call.
				if m["type"] == "function_call" {
					// PI parses then re-serializes function arguments. Never
					// normalize custom input, invalid JSON or round integers.
					if args, ok := m["arguments"].(string); ok && gjson.Valid(args) && gjson.Parse(args).IsObject() {
						dec := json.NewDecoder(strings.NewReader(args))
						dec.UseNumber()
						var obj map[string]any
						if dec.Decode(&obj) == nil {
							canonical, _ := json.Marshal(aeonArgumentNumbers(obj))
							m["arguments"] = string(canonical)
						}
					}
				}
				id, _ := m["call_id"].(string)
				if m["id"] == "fc_"+id || m["id"] == "ctc_"+id {
					delete(m, "id")
				}
				if m["status"] == "completed" {
					delete(m, "status")
				}
			}
			if _, typed := m["type"]; !typed && m["role"] == "assistant" {
				// Message display IDs aren't call IDs. PI synthesizes them
				// when the original assistant signature wasn't preserved.
				if id, ok := m["id"].(string); ok && strings.HasPrefix(id, "msg_") {
					delete(m, "id")
				}
				if m["status"] == "completed" {
					delete(m, "status")
				}
			}
		}
	}
	b, _ := json.Marshal(v)
	return sha256.Sum256(b)
}

type aeonPendingCall struct {
	id, request string
	custom      bool
}
type aeonTextPrefix struct {
	bytes int
	sum   aeonDigest
}

// Deltas on a reattached stream have no offset. A byte-for-byte replay may be
// discarded; only an authoritative snapshot can establish a longer prefix.
func (p aeonTextPrefix) suffix(id string, full []byte, snapshot bool) ([]byte, error) {
	if id == "" || len(full) < p.bytes || (!snapshot && len(full) != p.bytes) || sha256.Sum256(full[:p.bytes]) != p.sum {
		return nil, errors.New("ASB could not verify replayed text against the parked prefix")
	}
	return full[p.bytes:], nil
}

type aeonParked struct {
	owner, account              int64
	thread, turn, model, effort string
	requestedServiceTier        string
	actualServiceTier           string
	credential                  string // one-way fingerprint, never the token
	instructions                aeonDigest
	ephemeral                   bool // Prewarm supplied the live thread ID
	completedTurns              map[aeonDigest]bool
	kinds                       map[string]aeonToolKind
	history, lastOutput         aeonHistoryDigest
	readRetry                   *aeonHistoryDigest // binds a retry to the validated batch
	repliesStarted              int                // prefix handed to transport, including uncertain deliveries
	unpublishedUsage            map[string]any
	calls                       []aeonPendingCall
	seenRequests                map[string]bool
	late                        *aeonReceipt
	usageSeen                   map[aeonDigest]bool
	seenText                    map[aeonDigest]aeonTextPrefix
	expires                     time.Time
}

type aeonAnswer struct {
	id     string
	custom bool
	failed bool
	values []any
}
type aeonResume struct {
	interruptedUsage map[string]any // same HTTP request, after a read-only reattach
	repliesStarted   int            // absolute prefix length in park.calls
	replyConsumed    bool
	park             *aeonParked
	answers          []aeonAnswer
	outputHashes     []aeonDigest
	chat             bool
	slot             *aeonParkSlot
	values           []any // validated new message, never stored in the cache
}

// Kept separate so ordinary chats cannot exhaust pending tool capacity.
var (
	aeonChatStore = newAeonContinuationStore()
	aeonParkStore = newAeonContinuationStore()
)

func aeonSaveChat(id string, p *aeonParked) error {
	return (*aeonParkSlot)(nil).saveChat(id, p)
}

func (s *aeonParkSlot) saveChat(id string, p *aeonParked) error {
	if p.owner == 0 || p.account <= 0 {
		return errors.New("ASB conversation requires a key owner and stable account")
	}
	if p.turn == "" || len(p.turn) > 256 || p.thread == "" || len(p.thread) > 256 || len(p.model) > 256 || len(p.completedTurns) >= aeonMaxChatTurns {
		return errors.New("ASB conversation limit reached")
	}
	turns := make(map[aeonDigest]bool, len(p.completedTurns)+1)
	for h := range p.completedTurns {
		turns[h] = true
	}
	turns[sha256.Sum256([]byte(p.turn))] = true
	p.completedTurns = turns
	return aeonChatStore.save(s, id, p, "/ChatCapacity", "ASB conversation storage is full")
}

// A tool receipt answers a specific server request, not a declaration list.
// Keep original wire aliases: reordering collisions may allocate different ones
// on the client. Only tools present with the original contract may be called.
func (p *aeonParked) withToolInventory(plan *aeonToolPlan, topSupplied bool) *aeonParked {
	if !topSupplied && !plan.hasAdditional {
		return p
	}
	byName := make(map[string]aeonToolKind, len(plan.kinds))
	for _, k := range plan.kinds {
		byName[aeonToolKey(k.namespace, k.name)] = k
	}
	view := *p
	view.kinds = make(map[string]aeonToolKind, len(p.kinds))
	for wire, old := range p.kinds {
		now, present := byName[aeonToolKey(old.namespace, old.name)]
		if present || topSupplied || (old.additional && plan.hasAdditional) {
			old.disabled = !present || old.custom != now.custom || old.nonemptySource != now.nonemptySource || old.schema != now.schema || (old.strict == nil) != (now.strict == nil)
		}
		view.kinds[wire] = old
	}
	return &view
}

func (p *aeonParked) activeTools() int {
	n := 0
	for _, k := range p.kinds {
		if !k.disabled {
			n++
		}
	}
	return n
}

func aeonLookupChat(owner int64, root gjson.Result, body []byte, account int64, credential string) (*aeonResume, error) {
	key := root.Get("previous_response_id").String()
	aeonChatStore.Lock()
	p := aeonChatStore.entries[key]
	if p != nil && !time.Now().Before(p.expires) {
		delete(aeonChatStore.entries, key)
		p = nil
	}
	aeonChatStore.Unlock()
	if p == nil || owner == 0 || owner != p.owner || account != 0 && (account != p.account || credential != p.credential) {
		return nil, errAeonContinuation
	}
	if len(p.completedTurns) >= aeonMaxChatTurns {
		return nil, errors.New("ASB conversation limit reached")
	}
	if model := strings.TrimPrefix(root.Get("model").String(), "aeon/"); model != "" && model != p.model {
		return nil, errAeonContinuation
	}
	plan, err := aeonPlanTools(body)
	if err != nil {
		return nil, err
	}
	input := root.Get("input")
	if input.IsArray() {
		var bad bool
		input.ForEach(func(_, it gjson.Result) bool {
			switch it.Get("type").String() {
			case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output", "reasoning", "item_reference":
				bad = true
			}
			return !bad
		})
		if bad {
			return nil, errors.New("ASB completed response expects new message input, not tool history")
		}
	}
	view := p.withToolInventory(plan, root.Get("tools").Exists())
	// Unlike a receipt, this is a *new* user message. Do not admit it on a
	// resumed thread lacking a capability the caller is asking to use.
	matched := 0
	for _, k := range view.kinds {
		if !k.disabled && plan.names[aeonToolKey(k.namespace, k.name)] {
			matched++
		}
	}
	if matched != len(plan.kinds) {
		return nil, errors.New("new or redefined ASB tools require a fresh thread; send the full conversation instead of previous_response_id")
	}
	r := &aeonResume{park: view, chat: true}
	if account == 0 {
		return r, nil
	}
	inputBody, err := plan.inputBody(body)
	if err != nil {
		return nil, err
	}
	r.values, err = aeonInputValues(inputBody)
	if err != nil {
		return nil, err
	}
	aeonChatStore.Lock()
	defer aeonChatStore.Unlock()
	if aeonChatStore.entries[key] != p || !time.Now().Before(p.expires) {
		return nil, errAeonContinuation
	}
	r.slot = aeonChatStore.checkoutLocked(key, p)
	return r, nil
}

// A checked-out entry becomes one reservation, not a second slot.
// The caller owns it until release or conversion to the next entry.
type aeonParkSlot struct {
	store   *aeonContinuationStore
	owner   int64
	key     string
	restore *aeonParked // cleared immediately before handing the first mutating RPC to HTTP
}

type aeonContinuationStore struct {
	sync.Mutex
	journalDir string // single-instance, shared across container replacements
	entries    map[string]*aeonParked
	slots      map[string]*aeonParkSlot
}

func newAeonContinuationStore() *aeonContinuationStore {
	return &aeonContinuationStore{entries: make(map[string]*aeonParked), slots: make(map[string]*aeonParkSlot)}
}

// Reserve only when a new turn is known to need a completed-chat handle.
// Tool declarations never reserve capacity before a tool is actually requested.
func aeonReserveNewChat(owner int64, id string) (*aeonParkSlot, error) {
	store := aeonChatStore
	store.Lock()
	defer store.Unlock()
	store.pruneLocked(time.Now())
	if len(store.entries)+len(store.slots) >= aeonParkCapacity {
		return nil, &AeonRPCError{Method: "/ChatCapacity", HTTPStatus: http.StatusTooManyRequests, Message: "ASB conversation storage is full"}
	}
	if store.entries[id] != nil || store.slots[id] != nil {
		return nil, errors.New("duplicate ASB conversation ID")
	}
	s := &aeonParkSlot{store: store, owner: owner, key: id}
	store.slots[id] = s
	return s, nil
}

func (store *aeonContinuationStore) checkoutLocked(key string, p *aeonParked) *aeonParkSlot {
	s := &aeonParkSlot{store: store, owner: p.owner, key: key, restore: p}
	delete(store.entries, key)
	store.slots[key] = s
	return s
}

func (s *aeonParkSlot) beginReply() error {
	store := s.store
	if store == nil || store.journalDir == "" {
		s.restore = nil
		return nil
	}
	store.Lock()
	defer store.Unlock()
	if s.restore != nil {
		if err := store.removePending(s.key); err != nil {
			return err
		}
	}
	s.restore = nil
	return nil
}

func (r *aeonResume) outputsDigest() (d aeonHistoryDigest) {
	for _, hash := range r.outputHashes {
		d.add(hash)
	}
	return d
}

// Restore the unsent suffix and any usage awaiting a terminal response.
func (r *aeonResume) allowReadRetry() error {
	return r.finishReply(false)
}

func (r *aeonResume) finishReply(completed bool) error {
	if r == nil || r.slot == nil || r.repliesStarted == 0 {
		return nil
	}
	slot := r.slot
	store := slot.store
	if store == nil {
		return nil
	}
	store.Lock()
	defer store.Unlock()
	if r.replyConsumed || store.slots[slot.key] != slot {
		return errAeonContinuation
	}
	slot.restore = nil
	p := *r.park
	digest := r.outputsDigest()
	p.readRetry = &digest
	p.repliesStarted = r.repliesStarted
	p.unpublishedUsage = r.interruptedUsage
	if store.journalDir != "" {
		err := store.withJournal(false, func() error {
			path := store.pendingPath(slot.key)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			var record pendingRecord
			err = gob.NewDecoder(io.LimitReader(f, 128<<20)).Decode(&record)
			f.Close()
			if err != nil {
				return err
			}
			v := record.Park
			if record.ID != slot.key || v.ReadRetry == nil || v.repliesStarted() != p.repliesStarted ||
				v.Owner != p.owner || v.Account != p.account || v.Credential != p.credential ||
				v.Thread != p.thread || v.Turn != p.turn || !v.expiry().Equal(p.expires) ||
				v.ReadRetry.Outputs != (prefixSnapshot{digest.count, digest.sum}) {
				return errAeonContinuation
			}
			if completed {
				return os.Remove(path)
			}
			v.ReadRetry.Usage = p.unpublishedUsage
			if v.UsageSeen == nil {
				v.UsageSeen = make(map[aeonDigest]bool)
			}
			for fingerprint := range p.usageSeen {
				v.UsageSeen[fingerprint] = true
			}
			p.usageSeen = v.UsageSeen
			return store.publishPending(slot.key, v)
		})
		if err != nil {
			return err
		}
	}
	if completed {
		r.replyConsumed = true
	} else {
		slot.restore = &p
	}
	return nil
}

func (s *aeonParkSlot) release() {
	if s == nil {
		return
	}
	store := s.store
	store.Lock()
	defer store.Unlock()
	if store.slots[s.key] != s {
		return
	}
	delete(store.slots, s.key)
	if s.restore != nil && time.Now().Before(s.restore.expires) {
		store.entries[s.key] = s.restore // preserve the original expiry
	}
}

func (store *aeonContinuationStore) pruneLocked(now time.Time) {
	for id, p := range store.entries {
		if !now.Before(p.expires) {
			if store.journalDir != "" {
				_ = store.removePending(id) // expired records are also discarded on startup
			}
			delete(store.entries, id)
		}
	}
}

func (store *aeonContinuationStore) save(s *aeonParkSlot, id string, p *aeonParked, method, fullMessage string) error {
	store.Lock()
	defer store.Unlock()
	now := time.Now()
	store.pruneLocked(now)
	if store.entries[id] != nil || (store.slots[id] != nil && store.slots[id] != s) || (s != nil && s.owner != p.owner) {
		return errors.New("invalid ASB continuation reservation")
	}
	if s != nil && s.store == store {
		if store.slots[s.key] != s {
			return errors.New("invalid ASB continuation reservation")
		}
	} else if len(store.entries)+len(store.slots) >= aeonParkCapacity {
		// Crossing between tool and chat stores doesn't reserve room in the
		// destination. Never evict live IDs to admit a new entry.
		return &AeonRPCError{Method: method, HTTPStatus: http.StatusTooManyRequests, Message: fullMessage}
	}
	p.expires = now.Add(aeonParkTTL)
	if store.journalDir != "" {
		if err := store.persistPending(id, p); err != nil {
			return err
		}
	}
	if s != nil && s.store == store {
		delete(store.slots, s.key)
	}
	store.entries[id] = p
	return nil
}

func (s *aeonParkSlot) park(id string, p *aeonParked) error {
	if p.owner == 0 || p.account <= 0 {
		return errors.New("ASB tools require a key owner and stable account")
	}
	if len(p.seenRequests) > aeonMaxChainCalls || len(p.seenText) > aeonMaxChainItems || len(p.thread) > 256 || len(p.turn) > 256 || len(p.model) > 256 {
		return errors.New("ASB tool continuation exceeded its limit")
	}
	return aeonParkStore.save(s, id, p, "/ToolCapacity", "ASB pending tool continuation storage is full")
}

func aeonOutputKind(t string) bool {
	return t == "function_call_output" || t == "custom_tool_call_output"
}

// Validate all images in the submitted batch together so image/pixel budgets
// cannot be reset by splitting a tool result across calls. No remote fetch.
type aeonAnswerImages struct {
	parts []json.RawMessage
	slots []map[string]any
}

func (images *aeonAnswerImages) validate() error {
	if len(images.parts) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{"input": images.parts})
	if err != nil {
		return err
	}
	values, err := aeonInputValues(body)
	if err != nil {
		return err
	}
	if len(values) != len(images.slots) {
		return errors.New("invalid validated ASB tool images")
	}
	for i, v := range values {
		item, _ := v.(map[string]any)
		outer, _ := item["image"].(map[string]any)
		inner, _ := outer["image"].(map[string]any)
		url, _ := inner["url"].(string)
		if !strings.HasPrefix(url, "data:image/") {
			return errors.New("invalid validated ASB tool image")
		}
		images.slots[i]["imageUrl"] = url
	}
	return nil
}

func aeonAnswerValues(output gjson.Result, images *aeonAnswerImages) ([]any, error) {
	// Text uses the request body limit, while media is validated across all
	// answers below using the ordinary ASB image limits.
	text := func(s string) any { return map[string]any{"inputText": map[string]any{"text": s}} }
	if output.Type == gjson.String {
		return []any{text(output.String())}, nil
	}
	if !output.IsArray() {
		return nil, errors.New("ASB tool output must be a string or text-part array")
	}
	if output.Get("#").Int() > 256 {
		return nil, errors.New("oversized ASB tool output array")
	}
	parts := output.Array()
	if len(parts) == 0 {
		return nil, errors.New("empty or oversized ASB tool output array")
	}
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		if part.Type == gjson.String {
			out = append(out, text(part.String()))
			continue
		}
		switch typ := part.Get("type").String(); typ {
		case "input_text", "output_text", "text":
			if part.Get("text").Type != gjson.String {
				return nil, errors.New("invalid ASB text tool output")
			}
			out = append(out, text(part.Get("text").String()))
		case "input_image":
			if len(images.parts) >= aeonInputMaxImages {
				return nil, errors.New("too many ASB tool output images")
			}
			if !aeonOnlyFields(part, "type", "image_url", "file_id", "detail") {
				return nil, errors.New("unsupported ASB tool image fields")
			}
			image := map[string]any{}
			images.parts = append(images.parts, json.RawMessage(part.Raw))
			images.slots = append(images.slots, image)
			out = append(out, map[string]any{"inputImage": image})
		default:
			return nil, fmt.Errorf("unsupported ASB tool output content type: %.64s", typ)
		}
	}
	return out, nil
}

// An affinity lookup is read-only. The executor repeats validation and atomically
// checks out the entry before Attach; the first reply makes consumption final.
func aeonContinuationAccount(owner int64, body []byte) (int64, error) {
	r, err := aeonLookupContinuation(owner, body, 0, "")
	if err != nil || r == nil {
		return 0, err
	}
	return r.park.account, nil
}

func aeonLookupContinuation(owner int64, body []byte, claimAccount int64, credential string) (*aeonResume, error) {
	return aeonLookupContinuationForTier(owner, body, claimAccount, credential, "")
}

func aeonLookupContinuationForTier(owner int64, body []byte, claimAccount int64, credential, requestedTier string) (*aeonResume, error) {
	if len(body) > security.MaxRequestBodySize || !utf8.Valid(body) || !json.Valid(body) {
		return nil, errors.New("invalid or oversized ASB request")
	}
	root := jsonbody.View(body)
	prev := root.Get("previous_response_id")
	input := root.Get("input")
	if input.IsArray() && input.Get("#").Int() > maxResponsesInputItems {
		return nil, errors.New("too many ASB input items")
	}
	var items []gjson.Result
	if prev.Type == gjson.String && strings.HasPrefix(prev.String(), aeonChatPrefix) {
		// A streamed response can announce its ID before it knows whether it
		// ends in text or tool calls. The tail selects the store, not the ID alone.
		if input.IsArray() {
			items = input.Array()
		}
		if len(items) == 0 || !aeonOutputKind(items[len(items)-1].Get("type").String()) {
			return aeonLookupChat(owner, root, body, claimAccount, credential)
		}
	}
	if prev.Type == gjson.Null && aeonIsNewTranscript(body) {
		return nil, nil
	}
	wanted := prev.Exists() && prev.Type != gjson.Null
	if !wanted && input.IsArray() {
		input.ForEach(func(_, it gjson.Result) bool {
			switch it.Get("type").String() {
			case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
				wanted = true
			}
			return !wanted
		})
	}
	if !wanted {
		return nil, nil
	}
	if items == nil && input.IsArray() {
		items = input.Array()
	}
	if owner == 0 || len(items) == 0 || !aeonOutputKind(items[len(items)-1].Get("type").String()) {
		return nil, errAeonContinuation
	}
	if prev.Exists() && prev.Type != gjson.Null && (prev.Type != gjson.String || prev.String() == "") {
		return nil, errAeonContinuation
	}
	// Resolve using the last call ID even for a full replay containing older outputs.
	last := items[len(items)-1].Get("call_id")
	if last.Type != gjson.String || last.String() == "" {
		return nil, errAeonContinuation
	}
	aeonParkStore.Lock()
	aeonParkStore.pruneLocked(time.Now())
	key := prev.String()
	p := aeonParkStore.entries[key]
	if key == "" {
		for k, entry := range aeonParkStore.entries {
			if entry.owner == owner {
				for _, c := range entry.calls {
					if c.id == last.String() {
						key, p = k, entry
						break
					}
				}
			}
			if p != nil {
				break
			}
		}
	}
	aeonParkStore.Unlock()
	if p == nil || p.owner != owner || claimAccount != 0 && (p.account != claimAccount || p.credential != credential) || len(items) < len(p.calls) {
		return nil, errAeonContinuation
	}
	if m := strings.TrimPrefix(root.Get("model").String(), "aeon/"); m != "" && m != p.model {
		return nil, errAeonContinuation
	}
	if i := root.Get("instructions"); i.Exists() && aeonDigestJSON(i.Raw, false) != p.instructions {
		return nil, errors.New("ASB continuation cannot change instructions")
	}
	// RespondServerRequest resumes an already admitted turn and cannot change
	// its tier. Reject conflicts before checkout so the tool reply can be fixed.
	if requestedTier != "" && aeonWireServiceTier(requestedTier) != aeonWireServiceTier(p.requestedServiceTier) {
		return nil, errors.New("ASB tool continuation cannot change the service tier of an already admitted turn")
	}
	if value := root.Get("reasoning.effort"); value.Type != gjson.Null && aeonNormalizeEffort(value.Str) != p.effort {
		return nil, errors.New("ASB tool continuation cannot change the effort of an already admitted turn")
	}
	cut := len(items) - len(p.calls)
	if cut > 0 && !aeonMatchesReplayPrefix(items[:cut], p) {
		return nil, errors.New("ASB continuation history does not match the parked turn")
	}
	plan, err := aeonPlanTools(body)
	if err != nil {
		return nil, err
	}
	r := &aeonResume{park: p.withToolInventory(plan, root.Get("tools").Exists())}
	byID := make(map[string]aeonAnswer, len(p.calls))
	var images aeonAnswerImages
	for _, it := range items[cut:] {
		typ := it.Get("type").String()
		callID := it.Get("call_id")
		id := callID.String()
		if !aeonOutputKind(typ) || callID.Type != gjson.String || id == "" || byID[id].id != "" {
			return nil, errAeonContinuation
		}
		status := it.Get("status")
		failed := status.Type == gjson.String && status.Str == "incomplete"
		if status.Exists() && status.String() != "completed" && !failed {
			return nil, errors.New("ASB requires completed or incomplete tool outputs")
		}
		values, err := aeonAnswerValues(it.Get("output"), &images)
		if err != nil {
			return nil, err
		}
		byID[id] = aeonAnswer{id: id, custom: typ == "custom_tool_call_output", failed: failed, values: values}
		r.outputHashes = append(r.outputHashes, aeonDigestJSON(it.Raw, true))
	}
	for _, c := range p.calls {
		a, ok := byID[c.id]
		if !ok || a.custom != c.custom {
			return nil, errAeonContinuation
		}
		r.answers = append(r.answers, a)
	}
	if err := images.validate(); err != nil {
		return nil, err
	}
	aeonParkStore.Lock()
	defer aeonParkStore.Unlock()
	if aeonParkStore.entries[key] != p || !time.Now().Before(p.expires) {
		return nil, errAeonContinuation
	}
	if p.readRetry != nil {
		if r.outputsDigest() != *p.readRetry || p.repliesStarted <= 0 || p.repliesStarted > len(r.answers) {
			return nil, errAeonContinuation
		}
		r.repliesStarted = p.repliesStarted
		r.answers = r.answers[p.repliesStarted:]
		r.interruptedUsage = p.unpublishedUsage
	}
	if claimAccount != 0 {
		r.slot = aeonParkStore.checkoutLocked(key, p)
	}
	return r, nil
}
