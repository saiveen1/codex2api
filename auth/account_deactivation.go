package auth

import (
	"context"
	"log"
	"sync/atomic"
	"time"
)

// ObserveAccountDeactivation accepts an upstream code, never free-text hints.
func (s *Store) ObserveAccountDeactivation(acc *Account, status int, body []byte) bool {
	if s == nil || acc == nil || acc.IsRelayStyle() || acc.IsCodexAgentIdentity() || (status != 400 && status != 401 && status != 402 && status != 403) || oauthRejectionCode(body) != "account_deactivated" {
		return false
	}
	s.markAccountDeactivated(acc, acc.GetCredentialGeneration(), acc.GetCredentialFamilyID())
	return true
}

// MarkRecoveryAccountDeactivated ignores a terminal result for replaced credentials.
func (s *Store) MarkRecoveryAccountDeactivated(id, generation int64, family string) {
	if acc := s.FindByID(id); acc != nil {
		s.markAccountDeactivated(acc, generation, family)
	}
}

func (s *Store) markAccountDeactivated(acc *Account, generation int64, family string) {
	acc.usageCooldownPersistMu.Lock()
	defer acc.usageCooldownPersistMu.Unlock()
	acc.mu.RLock()
	pin, current := acc.ProxyURL, acc.CredentialGeneration == generation && acc.CredentialFamilyID == family
	acc.mu.RUnlock()
	if !current {
		return
	}
	unbind := s.AutoUnbindDeactivatedProxyEnabled()
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		applied, cleared, err := s.db.MarkAccountDeactivated(ctx, acc.DBID, generation, family, pin, unbind)
		cancel()
		if err != nil {
			log.Printf("[账号 %d] 保存停用状态失败: %v", acc.DBID, err)
		}
		if !applied && err == nil {
			return
		}
		unbind = cleared
	}
	acc.mu.Lock()
	if acc.CredentialGeneration != generation || acc.CredentialFamilyID != family {
		acc.mu.Unlock()
		return
	}
	if unbind && acc.ProxyURL == pin {
		acc.ProxyURL = ""
	}
	acc.Status, acc.ErrorMsg = StatusError, "account_deactivated"
	acc.CooldownReason, acc.CooldownUtil = "", time.Time{}
	atomic.StoreInt32(&acc.Disabled, 1)
	acc.recomputeSchedulerLocked(s.maxConcurrency.Load())
	acc.mu.Unlock()
	s.fastSchedulerUpdate(acc)
	s.deleteCachedAccountCooldown(acc.DBID)
}
