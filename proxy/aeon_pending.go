package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Tool handles live on the shared data volume until the first mutating RPC.
// Atomic rename publishes a complete record. Unlink before sending prevents
// another process from submitting the same receipt after a container switch.
type pendingRecord struct {
	ID   string
	Park parkedSnapshot
}

func (s *aeonContinuationStore) pendingPath(id string) string {
	return filepath.Join(s.journalDir, fmt.Sprintf("%x.gob", sha256.Sum256([]byte(id))))
}

// A replacement process claims the journal before loading it. Every mutation,
// including late usage and unlink, holds the same SQLite write transaction
// from the owner check through publication of the file.
var aeonJournalProcess = rand.Text()
var errAeonJournalReplaced = errors.New("ASB journal claimed by another process")

func (s *aeonContinuationStore) withJournal(claim bool, fn func() error) error {
	db, err := sql.Open("sqlite", filepath.Join(s.journalDir, ".journal-lock.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 5000"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "ROLLBACK")

	ownerPath := filepath.Join(s.journalDir, ".journal-owner")
	if claim {
		if err := fn(); err != nil {
			return err
		}
		return s.publishJournalFile(ownerPath, func(w io.Writer) error {
			_, err := io.WriteString(w, aeonJournalProcess)
			return err
		})
	}
	owner, err := os.ReadFile(ownerPath)
	if err != nil {
		return err
	}
	if string(owner) != aeonJournalProcess {
		return errAeonJournalReplaced
	}
	return fn()
}

func (s *aeonContinuationStore) writePending(id string, v parkedSnapshot) error {
	if err := v.validateProgress(); err != nil {
		return err
	}
	return s.withJournal(false, func() error {
		return s.publishPending(id, v)
	})
}

func (s *aeonContinuationStore) publishPending(id string, v parkedSnapshot) error {
	return s.publishJournalFile(s.pendingPath(id), func(w io.Writer) error {
		return gob.NewEncoder(w).Encode(pendingRecord{id, v})
	})
}

func (s *aeonContinuationStore) publishJournalFile(path string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(s.journalDir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *aeonContinuationStore) removePending(id string) error {
	return s.withJournal(false, func() error { return os.Remove(s.pendingPath(id)) })
}

// checkpointReply runs in the transport's before-send hook. The caller
// increments r.repliesStarted only after success, immediately before sending.
func (r *aeonResume) checkpointReply() error {
	slot := r.slot
	store := slot.store
	if store == nil {
		return slot.beginReply()
	}
	store.Lock()
	defer store.Unlock()
	if store.slots[slot.key] != slot || r.repliesStarted < 0 || r.repliesStarted >= len(r.park.calls) {
		return errAeonContinuation
	}
	if store.journalDir != "" {
		park := *r.park
		digest := r.outputsDigest()
		park.readRetry = &digest
		park.repliesStarted = r.repliesStarted + 1
		park.unpublishedUsage = r.interruptedUsage
		park.late = nil // the callback also takes store.Lock()
		v := snapshotPark(&park)
		if err := store.withJournal(false, func() error {
			f, err := os.Open(store.pendingPath(slot.key))
			if err != nil {
				return err
			}
			var current pendingRecord
			err = gob.NewDecoder(io.LimitReader(f, 128<<20)).Decode(&current)
			f.Close()
			if err != nil {
				return err
			}
			p := current.Park
			if current.ID != slot.key || p.Owner != park.owner || p.Account != park.account || p.Credential != park.credential ||
				p.Thread != park.thread || p.Turn != park.turn || !p.expiry().Equal(park.expires) || !time.Now().Before(park.expires) {
				return errAeonContinuation
			}
			if p.ReadRetry == nil {
				if r.repliesStarted != 0 {
					return errAeonContinuation
				}
			} else if p.repliesStarted() != r.repliesStarted || p.ReadRetry.Outputs != v.ReadRetry.Outputs {
				return errAeonContinuation
			}
			for fingerprint := range p.UsageSeen {
				v.UsageSeen[fingerprint] = true
			}
			return store.publishPending(slot.key, v)
		}); err != nil {
			return err
		}
	}
	slot.restore = nil
	return nil
}

func (s *aeonContinuationStore) persistPending(id string, p *aeonParked) error {
	initial := *p
	initial.late = nil
	v := snapshotPark(&initial)
	if err := s.writePending(id, v); err != nil {
		return err
	}
	// Keep tool delivery independent of the late-usage window. Record any
	// eventual usage fingerprint before releasing it to the billing reader.
	if source := p.late; source != nil {
		receipt := &aeonReceipt{done: make(chan struct{}), cancel: source.cancel}
		p.late = receipt
		go func() {
			defer close(receipt.done)
			<-source.done
			if source.usage == nil {
				return
			}
			s.Lock()
			defer s.Unlock()
			slot := s.slots[id]
			if s.entries[id] == p || (slot != nil && slot.restore == p) {
				v.UsageSeen[source.fingerprint] = true
				if err := s.writePending(id, v); err != nil {
					log.Printf("ASB late usage checkpoint failed: %v", err)
					return
				}
			}
			receipt.cumulative = source.cumulative
			receipt.usage, receipt.fingerprint = source.usage, source.fingerprint
		}()
	}
	return nil
}

// Called at startup, before admitting any requests. Leave live records on disk
// so a second crash during or immediately after startup needs no special case.
func (s *aeonContinuationStore) loadPending(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	s.journalDir = dir
	return s.withJournal(true, func() error { return s.readPendingDirectory(dir) })
}

func (s *aeonContinuationStore) readPendingDirectory(dir string) error {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range files {
		path := filepath.Join(dir, entry.Name())
		if strings.HasPrefix(entry.Name(), ".writing-") {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if filepath.Ext(path) != ".gob" {
			continue
		}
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
		if record.ID == "" || path != s.pendingPath(record.ID) {
			return errors.New("invalid ASB pending record")
		}
		if err := record.Park.validateProgress(); err != nil {
			return err
		}
		if !time.Now().Before(record.Park.expiry()) {
			if err = os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if len(s.entries) >= aeonParkCapacity {
			return errors.New("ASB pending record capacity exceeded")
		}
		s.entries[record.ID] = record.Park.restore()
	}
	return nil
}
