package proxy

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Unpublished usage contains nested token-detail maps behind interface values.
func init() {
	gob.Register(map[string]any{})
}

type readRetrySnapshot struct {
	Outputs        prefixSnapshot
	Usage          map[string]any
	Expires        time.Time
	RepliesStarted int
	BatchProgress  bool // older read-only records had already attempted every reply
}

type parkedSnapshot struct {
	ReadRetry                                                  *readRetrySnapshot
	Ephemeral                                                  bool
	Owner, Account                                             int64
	Thread, Turn, Model, Effort, Requested, Actual, Credential string
	Instructions                                               aeonDigest
	Completed                                                  map[aeonDigest]bool
	Tools                                                      map[string]toolSnapshot
	History, Last, Policy                                      prefixSnapshot
	Calls                                                      []callSnapshot
	Seen                                                       map[string]bool
	UsageSeen                                                  map[aeonDigest]bool
	Text                                                       map[aeonDigest]prefixSnapshot
	Expires                                                    time.Time
}
type prefixSnapshot struct {
	Count  int
	Digest aeonDigest
}
type callSnapshot struct {
	ID, Request string
	Custom      bool
}
type toolSnapshot struct {
	Name, Namespace                      string
	Source, Custom, Additional, Disabled bool
	Schema                               aeonDigest
	Strict                               *strictSnapshot
}
type strictSnapshot struct {
	Types, Required, Enum map[string]bool
	Props                 map[string]*strictSnapshot
	Items                 *strictSnapshot
	Closed                bool
}

func snapshotStrict(s *aeonStrictSchema) *strictSnapshot {
	if s == nil {
		return nil
	}
	v := &strictSnapshot{Types: s.types, Required: s.required, Enum: s.enum, Items: snapshotStrict(s.items), Closed: s.closed}
	if s.props != nil {
		v.Props = make(map[string]*strictSnapshot, len(s.props))
		for k, p := range s.props {
			v.Props[k] = snapshotStrict(p)
		}
	}
	return v
}
func (s *strictSnapshot) restore() *aeonStrictSchema {
	if s == nil {
		return nil
	}
	v := &aeonStrictSchema{types: s.Types, required: s.Required, enum: s.Enum, items: s.Items.restore(), closed: s.Closed}
	if s.Props != nil {
		v.props = make(map[string]*aeonStrictSchema, len(s.Props))
		for k, p := range s.Props {
			v.props[k] = p.restore()
		}
	}
	return v
}
func snapshotPark(p *aeonParked) parkedSnapshot {
	v := parkedSnapshot{Ephemeral: p.ephemeral, Owner: p.owner, Account: p.account, Thread: p.thread, Turn: p.turn, Model: p.model, Effort: p.effort, Requested: p.requestedServiceTier, Actual: p.actualServiceTier, Credential: p.credential, Instructions: p.instructions, Completed: p.completedTurns, Seen: p.seenRequests, Expires: p.expires, History: prefixSnapshot{p.history.count, p.history.sum}, Last: prefixSnapshot{p.lastOutput.count, p.lastOutput.sum}}
	v.Policy = prefixSnapshot{p.policyHistory.count, p.policyHistory.sum}
	if p.readRetry != nil {
		v.ReadRetry = &readRetrySnapshot{prefixSnapshot{p.readRetry.count, p.readRetry.sum}, p.unpublishedUsage, p.expires, p.repliesStarted, true}
		// Older readers must discard this handle instead of submitting its calls.
		v.Expires = time.Time{}
	}
	v.UsageSeen = make(map[aeonDigest]bool, len(p.usageSeen)+1)
	for id := range p.usageSeen {
		v.UsageSeen[id] = true
	}
	if p.late != nil {
		<-p.late.done
		if p.late.usage != nil {
			v.UsageSeen[p.late.fingerprint] = true
		}
	}
	v.Tools = make(map[string]toolSnapshot, len(p.kinds))
	for k, t := range p.kinds {
		v.Tools[k] = toolSnapshot{t.name, t.namespace, t.nonemptySource, t.custom, t.additional, t.disabled, t.schema, snapshotStrict(t.strict)}
	}
	for _, c := range p.calls {
		v.Calls = append(v.Calls, callSnapshot{c.id, c.request, c.custom})
	}
	v.Text = make(map[aeonDigest]prefixSnapshot, len(p.seenText))
	for k, t := range p.seenText {
		v.Text[k] = prefixSnapshot{t.bytes, t.sum}
	}
	return v
}
func (v parkedSnapshot) repliesStarted() int {
	if v.ReadRetry == nil {
		return 0
	}
	if !v.ReadRetry.BatchProgress {
		return len(v.Calls)
	}
	return v.ReadRetry.RepliesStarted
}

func (v parkedSnapshot) validateProgress() error {
	if n := v.repliesStarted(); v.ReadRetry != nil && (n < 1 || n > len(v.Calls)) {
		return errors.New("invalid ASB reply progress")
	}
	return nil
}

func (v parkedSnapshot) expiry() time.Time {
	if v.ReadRetry != nil {
		return v.ReadRetry.Expires
	}
	return v.Expires
}

func (v parkedSnapshot) restore() *aeonParked {
	p := &aeonParked{ephemeral: v.Ephemeral, owner: v.Owner, account: v.Account, thread: v.Thread, turn: v.Turn, model: v.Model, effort: v.Effort, requestedServiceTier: v.Requested, actualServiceTier: v.Actual, credential: v.Credential, instructions: v.Instructions, completedTurns: v.Completed, seenRequests: v.Seen, usageSeen: v.UsageSeen, expires: v.expiry(), history: aeonHistoryDigest{v.History.Count, v.History.Digest}, lastOutput: aeonHistoryDigest{v.Last.Count, v.Last.Digest}}
	p.policyHistory = aeonHistoryDigest{v.Policy.Count, v.Policy.Digest}
	if retry := v.ReadRetry; retry != nil {
		p.readRetry = &aeonHistoryDigest{retry.Outputs.Count, retry.Outputs.Digest}
		p.unpublishedUsage = retry.Usage
		p.repliesStarted = v.repliesStarted()
	}
	p.kinds = make(map[string]aeonToolKind, len(v.Tools))
	for k, t := range v.Tools {
		p.kinds[k] = aeonToolKind{name: t.Name, namespace: t.Namespace, nonemptySource: t.Source, custom: t.Custom, additional: t.Additional, disabled: t.Disabled, schema: t.Schema, strict: t.Strict.restore()}
	}
	for _, c := range v.Calls {
		p.calls = append(p.calls, aeonPendingCall{c.ID, c.Request, c.Custom})
	}
	p.seenText = make(map[aeonDigest]aeonTextPrefix, len(v.Text))
	for k, t := range v.Text {
		p.seenText[k] = aeonTextPrefix{t.Count, t.Digest}
	}
	return p
}

// SaveAeonHandoff runs after HTTP drain. Checked-out slots are never transferable.
func SaveAeonHandoff(path string) error {
	stores := [2]*aeonContinuationStore{aeonParkStore, aeonChatStore}
	var state [2]map[string]parkedSnapshot
	count := 0
	for i, s := range stores {
		if s.journalDir != "" {
			continue // Per-handle files are authoritative, even on an unclean stop.
		}
		s.Lock()
		s.pruneLocked(time.Now())
		state[i] = make(map[string]parkedSnapshot, len(s.entries))
		for id, p := range s.entries {
			state[i][id] = snapshotPark(p)
		}
		count += len(state[i])
		s.Unlock()
	}
	if count == 0 {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".asb-handoff-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = gob.NewEncoder(f).Encode(state)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// LoadAeonHandoff consumes the single-instance deployment checkpoint before
// serving traffic. Removing it first prevents a later restart from reusing IDs.
func LoadAeonHandoff(path string) error {
	if err := aeonParkStore.loadPending(path + ".pending"); err != nil {
		return err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var state [2]map[string]parkedSnapshot
	err = gob.NewDecoder(io.LimitReader(f, 128<<20)).Decode(&state)
	f.Close()
	if err != nil {
		return err
	}
	for _, entries := range state {
		for _, v := range entries {
			if err := v.validateProgress(); err != nil {
				return err
			}
		}
		if len(entries) > aeonParkCapacity {
			return fmt.Errorf("ASB checkpoint exceeds capacity")
		}
	}
	// Import legacy tool handles before removing the old checkpoint. No HTTP
	// listener is open while importing, so a restart can safely repeat this.
	for id, v := range state[0] {
		if _, exists := aeonParkStore.entries[id]; exists {
			delete(state[0], id) // A newer per-handle record is authoritative.
			continue
		}
		if time.Now().Before(v.expiry()) {
			if err := aeonParkStore.writePending(id, v); err != nil {
				return err
			}
		}
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	for i, s := range [2]*aeonContinuationStore{aeonParkStore, aeonChatStore} {
		s.Lock()
		for id, v := range state[i] {
			if time.Now().Before(v.expiry()) {
				s.entries[id] = v.restore()
			}
		}
		s.Unlock()
	}
	return nil
}
