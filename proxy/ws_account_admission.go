package proxy

import (
	"context"

	"github.com/codex2api/auth"
)

type wsAccountAdmissionKey struct{}

// WithWSAccountAdmission marks one upstream attempt after the scheduler has
// acquired its account slot. Never derive admission from a header or a pool size.
func WithWSAccountAdmission(ctx context.Context, account *auth.Account) context.Context {
	return context.WithValue(ctx, wsAccountAdmissionKey{}, account)
}

func HasWSAccountAdmission(ctx context.Context, account *auth.Account) bool {
	return account != nil && ctx != nil && ctx.Value(wsAccountAdmissionKey{}) == account
}
