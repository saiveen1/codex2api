package auth

import (
	"context"
	"log"
	"time"
)

// AutoUnbindDeactivatedProxyEnabled reports whether account deactivation should release its proxy.
func (s *Store) AutoUnbindDeactivatedProxyEnabled() bool {
	return s == nil || !s.autoUnbindDeactivatedProxyDisabled.Load()
}

// SetAutoUnbindDeactivatedProxyEnabled applies a committed setting to this Store.
func (s *Store) SetAutoUnbindDeactivatedProxyEnabled(enabled bool) {
	s.autoUnbindDeactivatedProxyDisabled.Store(!enabled)
}

func (s *Store) loadAutoUnbindDeactivatedProxySetting(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	enabled, err := s.db.LoadAutoUnbindDeactivatedProxyEnabled(ctx)
	if err != nil {
		log.Printf("读取账号停用自动解绑设置失败，暂不自动解绑: %v", err)
	}
	s.SetAutoUnbindDeactivatedProxyEnabled(enabled)
}
