package proxy

import (
	"crypto/sha256"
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

func (s *aeonContinuationStore) writePending(id string, v parkedSnapshot) error {
	if err := os.MkdirAll(s.journalDir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.journalDir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = gob.NewEncoder(f).Encode(pendingRecord{id, v})
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.pendingPath(id))
}

func (s *aeonContinuationStore) removePending(id string) error {
	return os.Remove(s.pendingPath(id))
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
	s.journalDir = dir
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
		if !time.Now().Before(record.Park.Expires) {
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
