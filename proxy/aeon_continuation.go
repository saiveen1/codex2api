package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	aeonChatPrefix        = "resp_aeon_chat_"
	aeonMaxChatTurns      = 256
	aeonParkTTL           = 10 * time.Minute
	aeonParkCapacity      = 256
	aeonChatCachePerOwner = 16 // eviction policy for completed chat IDs, not request admission
	aeonMaxChainItems     = 512
	aeonMaxChainCalls     = 128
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
				id, _ := m["call_id"].(string)
				if m["id"] == "fc_"+id || m["id"] == "ctc_"+id {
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
	owner, account                  int64
	thread, turn, model             string
	requestedServiceTier            string
	actualServiceTier               string
	credential                      string // one-way fingerprint, never the token
	tools, instructions, additional aeonDigest
	completedTurns                  map[aeonDigest]bool
	kinds                           map[string]aeonToolKind
	history, lastOutput             aeonHistoryDigest
	calls                           []aeonPendingCall
	seenRequests                    map[string]bool
	seenText                        map[aeonDigest]aeonTextPrefix
	expires                         time.Time
}

type aeonAnswer struct {
	id     string
	custom bool
	values []any
}
type aeonResume struct {
	park         *aeonParked
	answers      []aeonAnswer
	outputHashes []aeonDigest
	chat         bool
	slot         *aeonParkSlot
	values       []any // validated new message, never stored in the cache
}

// Kept separate so a stream of ordinary chats cannot evict pending tool calls.
var aeonChatStore = struct {
	sync.Mutex
	entries map[string]*aeonParked
}{entries: make(map[string]*aeonParked)}

func aeonSaveChat(id string, p *aeonParked) error {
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
	aeonChatStore.Lock()
	defer aeonChatStore.Unlock()
	now := time.Now()
	var oldest, oldestOwned string
	owned := 0
	for key, existing := range aeonChatStore.entries {
		if !now.Before(existing.expires) {
			delete(aeonChatStore.entries, key)
			continue
		}
		if existing.owner == p.owner {
			owned++
			if oldestOwned == "" || existing.expires.Before(aeonChatStore.entries[oldestOwned].expires) {
				oldestOwned = key
			}
		}
		if oldest == "" || existing.expires.Before(aeonChatStore.entries[oldest].expires) {
			oldest = key
		}
	}
	if owned >= aeonChatCachePerOwner {
		delete(aeonChatStore.entries, oldestOwned)
	} else if len(aeonChatStore.entries) >= aeonParkCapacity {
		delete(aeonChatStore.entries, oldest)
	}
	p.expires = now.Add(aeonParkTTL)
	aeonChatStore.entries[id] = p
	return nil
}

func aeonAdditionalDigest(input gjson.Result) aeonDigest {
	h := sha256.New()
	if input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			if item.Get("type").String() == "additional_tools" {
				d := aeonDigestJSON(item.Raw, false)
				h.Write(d[:])
			}
			return true
		})
	}
	var sum aeonDigest
	copy(sum[:], h.Sum(nil))
	return sum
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
	if t := root.Get("tools"); t.Exists() && aeonDigestJSON(t.Raw, false) != p.tools {
		return nil, errors.New("ASB continuation cannot change tools")
	}
	plan, err := aeonPlanTools(body)
	if err != nil {
		return nil, err
	}
	input := root.Get("input")
	if plan.hasAdditional && aeonAdditionalDigest(input) != p.additional {
		return nil, errors.New("ASB continuation cannot change additional tools")
	}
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
	r := &aeonResume{park: p, chat: true}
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
	delete(aeonChatStore.entries, key)
	return r, nil
}

// A checked-out parked entry becomes one reservation, not a second slot.
// The caller owns it until release or conversion to the next parked entry.
type aeonParkSlot struct {
	owner   int64
	key     string
	restore *aeonParked // cleared immediately before handing the first reply to HTTP
}

var aeonParkStore = struct {
	sync.Mutex
	entries map[string]*aeonParked
	slots   map[*aeonParkSlot]bool
}{entries: make(map[string]*aeonParked), slots: make(map[*aeonParkSlot]bool)}

func (s *aeonParkSlot) beginReply() { s.restore = nil }

func (s *aeonParkSlot) release() {
	if s == nil {
		return
	}
	aeonParkStore.Lock()
	defer aeonParkStore.Unlock()
	if !aeonParkStore.slots[s] {
		return
	}
	delete(aeonParkStore.slots, s)
	if s.restore != nil && time.Now().Before(s.restore.expires) {
		aeonParkStore.entries[s.key] = s.restore // preserve the original expiry
	}
}

func aeonPruneLocked(now time.Time) {
	for id, p := range aeonParkStore.entries {
		if !now.Before(p.expires) {
			delete(aeonParkStore.entries, id)
		}
	}
}

func (s *aeonParkSlot) park(id string, p *aeonParked) error {
	if p.owner == 0 || p.account <= 0 {
		return errors.New("ASB tools require a key owner and stable account")
	}
	if len(p.seenRequests) > aeonMaxChainCalls || len(p.seenText) > aeonMaxChainItems || len(p.thread) > 256 || len(p.turn) > 256 || len(p.model) > 256 {
		return errors.New("ASB tool continuation exceeded its limit")
	}
	aeonParkStore.Lock()
	defer aeonParkStore.Unlock()
	now := time.Now()
	aeonPruneLocked(now)
	if aeonParkStore.entries[id] != nil || (s != nil && (s.owner != p.owner || !aeonParkStore.slots[s])) {
		return errors.New("invalid ASB tool continuation reservation")
	}
	if s == nil && len(aeonParkStore.entries)+len(aeonParkStore.slots) >= aeonParkCapacity {
		return &AeonRPCError{Method: "/ToolCapacity", HTTPStatus: 429, Message: "ASB pending tool continuation storage is full"}
	}
	delete(aeonParkStore.slots, s)
	p.expires = now.Add(aeonParkTTL)
	aeonParkStore.entries[id] = p
	return nil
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
	if len(output.Raw) > 1<<20 {
		return nil, errors.New("ASB tool output exceeds 1 MiB")
	}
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
	if prev.Type == gjson.String && strings.HasPrefix(prev.String(), aeonChatPrefix) {
		return aeonLookupChat(owner, root, body, claimAccount, credential)
	}
	if aeonIsNewTranscript(body) {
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
	var items []gjson.Result
	if input.IsArray() {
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
	aeonPruneLocked(time.Now())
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
	if t := root.Get("tools"); t.Exists() && aeonDigestJSON(t.Raw, false) != p.tools {
		return nil, errors.New("ASB continuation cannot change tools")
	}
	if i := root.Get("instructions"); i.Exists() && aeonDigestJSON(i.Raw, false) != p.instructions {
		return nil, errors.New("ASB continuation cannot change instructions")
	}
	// RespondServerRequest resumes an already admitted turn and cannot change
	// its tier. Reject conflicts before checkout so the tool reply can be fixed.
	if requestedTier != "" && aeonWireServiceTier(requestedTier) != aeonWireServiceTier(p.requestedServiceTier) {
		return nil, errors.New("ASB tool continuation cannot change the service tier of an already admitted turn")
	}
	cut := len(items) - len(p.calls)
	if cut > 0 {
		if cut != p.history.count && cut != p.lastOutput.count {
			return nil, errAeonContinuation
		}
		var prefix aeonHistoryDigest
		for _, it := range items[:cut] {
			prefix.add(aeonDigestJSON(it.Raw, true))
		}
		if prefix != p.history && prefix != p.lastOutput {
			return nil, errors.New("ASB continuation history does not match the parked turn")
		}
	}
	r := &aeonResume{park: p}
	byID := make(map[string]aeonAnswer, len(p.calls))
	size := 0
	var images aeonAnswerImages
	for _, it := range items[cut:] {
		typ := it.Get("type").String()
		id := it.Get("call_id").String()
		if !aeonOutputKind(typ) || id == "" || byID[id].id != "" {
			return nil, errAeonContinuation
		}
		if status := it.Get("status"); status.Exists() && status.String() != "completed" {
			return nil, errors.New("ASB requires completed tool outputs")
		}
		output := it.Get("output")
		size += len(output.Raw)
		if size > 2<<20 {
			return nil, errors.New("ASB tool outputs exceed 2 MiB")
		}
		values, err := aeonAnswerValues(output, &images)
		if err != nil {
			return nil, err
		}
		byID[id] = aeonAnswer{id: id, custom: typ == "custom_tool_call_output", values: values}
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
	if claimAccount != 0 {
		r.slot = &aeonParkSlot{owner: owner, key: key, restore: p}
		delete(aeonParkStore.entries, key)
		aeonParkStore.slots[r.slot] = true
	}
	return r, nil
}
