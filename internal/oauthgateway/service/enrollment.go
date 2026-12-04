package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/codex2api/internal/oauthgateway/upstream"
)

// EnrollmentTarget resolves all candidates again at submission, never by taking
// the first email match. It does not mutate account credentials or metadata.
type EnrollmentTarget interface {
	RecoveryEnrollmentCandidates(context.Context, []string) (map[string]EnrollmentCandidate, error)
}

type EnrollmentCandidate struct {
	Snapshot      RecoverySnapshot
	NeedsRecovery bool
	Status        string
}

type EnrollmentAccount struct {
	AccountID         int64  `json:"account_id"`
	CredentialVersion string `json:"credential_version"`
	RecoveryEpoch     int64  `json:"recovery_epoch"`
	Identifier        string `json:"identifier"`
	Password          string `json:"password"`
	TOTPSecret        string `json:"totp_secret"`
}

type EnrollmentInput struct {
	Accounts []EnrollmentAccount `json:"accounts"`
}

type EnrollmentRow struct {
	AccountID  int64  `json:"account_id"`
	Identifier string `json:"identifier"`
	Status     string `json:"status"`
}

type EnrollmentResult struct {
	Enabled        int             `json:"enabled"`
	Queued         int             `json:"queued"`
	AlreadyEnabled int             `json:"already_enabled"`
	Skipped        int             `json:"skipped"`
	Rows           []EnrollmentRow `json:"rows"`
}

// Bind preview to the original row, identity and generation without exposing tokens.
func RecoveryEnrollmentVersion(snap RecoverySnapshot) string {
	raw, _ := json.Marshal(snap)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

type EnrollmentState struct {
	Epoch   int64
	Enabled bool
}

func (a *App) EnrollmentStates() (map[int64]EnrollmentState, error) {
	s, err := a.store.View()
	if err != nil {
		return nil, err
	}
	out := make(map[int64]EnrollmentState, len(s.Recoveries))
	for _, r := range s.Recoveries {
		out[r.Snapshot.AccountID] = EnrollmentState{Epoch: r.Epoch, Enabled: r.Enabled}
	}
	return out, nil
}

// EnrollRecovery records admin-supplied material, not proof of a successful login.
// The existing worker enforces ExpectedIdentity and the credential CAS before
// applying OAuth results. Pending enrollment is durable even across a restart.
func (a *App) EnrollRecovery(ctx context.Context, in EnrollmentInput) (EnrollmentResult, error) {
	result := EnrollmentResult{Rows: []EnrollmentRow{}}
	target, ok := a.target.(EnrollmentTarget)
	if !ok || a.closed.Load() {
		return result, fault(503, "recovery_unsupported", "当前恢复服务不可用。")
	}
	if len(in.Accounts) == 0 || len(in.Accounts) > 100 {
		return result, fault(400, "invalid_accounts", "每次登记需要 1–100 个账号。")
	}
	seen := map[string]bool{}
	seenIDs := map[int64]bool{}
	identifiers := make([]string, 0, len(in.Accounts))
	materials := make(map[string]upstream.Account)
	var options upstream.Options
	for _, item := range in.Accounts {
		id := strings.ToLower(strings.TrimSpace(item.Identifier))
		if seen[id] || seenIDs[item.AccountID] {
			return result, fault(400, "duplicate_identity", "同一账号不能重复登记。")
		}
		seen[id], seenIDs[item.AccountID] = true, true
		identifiers = append(identifiers, id)
		groups, preview, err := normalize(Input{Accounts: []InputAccount{{Identifier: id, Password: item.Password, TOTPSecret: item.TOTPSecret}}})
		if err == nil && preview.Valid && item.AccountID > 0 && item.CredentialVersion != "" && len(item.CredentialVersion) <= 128 && item.RecoveryEpoch >= 0 {
			materials[id] = groups[0].Request.Accounts[0]
			options = groups[0].Request.Options
		}
	}
	settings, err := a.settings()
	if err != nil {
		return result, err
	}
	o, _, err := a.clients(settings)
	if err != nil {
		return result, err
	}
	cap, err := o.Capabilities(ctx)
	if err != nil {
		return result, err
	}
	if err = compatible(cap); err != nil {
		return result, err
	}

	// Serialize with stopping recovery and publishing successful worker results.
	a.recoveryMu.Lock()
	defer a.recoveryMu.Unlock()
	err = a.store.Update(func(s *State) error {
		if s.Settings != settings {
			return fault(409, "settings_changed", "连接设置已变化，请重新匹配。")
		}
		candidates, err := target.RecoveryEnrollmentCandidates(ctx, identifiers)
		if err != nil {
			return err
		}
		for _, item := range in.Accounts {
			id := strings.ToLower(strings.TrimSpace(item.Identifier))
			row := EnrollmentRow{AccountID: item.AccountID, Identifier: id, Status: "invalid_material"}
			material, valid := materials[id]
			candidate, found := candidates[id]
			snap := candidate.Snapshot
			old := EnrollmentState{}
			for _, r := range s.Recoveries {
				if r.Snapshot.AccountID == item.AccountID {
					old = EnrollmentState{Epoch: r.Epoch, Enabled: r.Enabled}
					break
				}
			}
			switch {
			case !valid:
			case !found || candidate.Status != "matched":
				row.Status = "unavailable"
			case snap.AccountID != item.AccountID || RecoveryEnrollmentVersion(snap) != item.CredentialVersion || !strings.EqualFold(snap.Identifier, id):
				row.Status = "account_changed"
			case old.Enabled:
				row.Status = "already_enabled"
			case old.Epoch != item.RecoveryEpoch:
				// A response lost before a subsequent disable cannot re-enroll it.
				row.Status = "account_changed"
			case checkRecoveryCapability(cap, snap) != nil:
				row.Status = "unavailable"
			default:
				busy := false
				for _, j := range s.Jobs {
					if recoveryAccountBusy(j, item.AccountID, id) {
						busy = true
						break
					}
				}
				if busy {
					row.Status = "account_busy"
					break
				}
				material.ExpectedIdentity = snap.expectedIdentity()
				r := Recovery{Snapshot: snap, Material: material, Options: options, Settings: settings, Enabled: true, Epoch: old.Epoch + 1, State: "ready"}
				row.Status = "enabled"
				if candidate.NeedsRecovery {
					r.State, r.PendingGeneration = "pending", snap.Generation
					row.Status = "queued"
				}
				// Replace only an explicitly stopped record, never an enabled one.
				replaced := false
				for i := range s.Recoveries {
					if s.Recoveries[i].Snapshot.AccountID == snap.AccountID {
						s.Recoveries[i] = r
						replaced = true
						break
					}
				}
				if !replaced {
					s.Recoveries = append(s.Recoveries, r)
				}
			}
			result.Rows = append(result.Rows, row)
			switch row.Status {
			case "queued":
				result.Queued++
				result.Enabled++
			case "enabled":
				result.Enabled++
			case "already_enabled":
				result.AlreadyEnabled++
			default:
				result.Skipped++
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return EnrollmentResult{}, err
	}
	for _, row := range result.Rows {
		if row.Status == "enabled" || row.Status == "queued" {
			a.enabled.Store(row.AccountID, true)
		}
	}
	// Close the window where a 401 arrived after candidate lookup but before
	// the memory-only hook learned that this account had opted in.
	if result.Enabled > result.Queued {
		latest, err := target.RecoveryEnrollmentCandidates(ctx, identifiers)
		if err != nil {
			return EnrollmentResult{}, err
		}
		err = a.store.Update(func(s *State) error {
			for i := range result.Rows {
				row := &result.Rows[i]
				candidate := latest[row.Identifier]
				if row.Status != "enabled" || candidate.Status != "matched" || !candidate.NeedsRecovery {
					continue
				}
				for j := range s.Recoveries {
					r := &s.Recoveries[j]
					if r.Enabled && r.State == "ready" && r.Snapshot == candidate.Snapshot && r.Snapshot.AccountID == row.AccountID {
						r.State, r.PendingGeneration = "pending", r.Snapshot.Generation
						row.Status = "queued"
						result.Queued++
					}
				}
			}
			return nil
		})
		if err != nil {
			return EnrollmentResult{}, err
		}
	}
	a.notify()
	return result, nil
}
