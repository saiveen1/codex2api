package proxy

import (
	"context"
	"sync/atomic"
	"time"
)

type wsBusyWaitBudgetKey struct{}

type wsBusyWaitBudget struct {
	spent atomic.Int64
}

func wsBusyWaitBudgetFromContext(ctx context.Context) *wsBusyWaitBudget {
	if ctx == nil {
		return nil
	}
	budget, _ := ctx.Value(wsBusyWaitBudgetKey{}).(*wsBusyWaitBudget)
	return budget
}

func withNewWSBusyWaitBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, wsBusyWaitBudgetKey{}, &wsBusyWaitBudget{})
}

func ensureWSBusyWaitBudget(ctx context.Context) context.Context {
	if wsBusyWaitBudgetFromContext(ctx) != nil {
		return ctx
	}
	return withNewWSBusyWaitBudget(ctx)
}

// WSBusyWaitRemaining returns the request's remaining busy sleep allowance.
// An unmarked context retains maxWait as the manager's per-attempt limit.
func WSBusyWaitRemaining(ctx context.Context, maxWait time.Duration) time.Duration {
	if maxWait <= 0 {
		return 0
	}
	if budget := wsBusyWaitBudgetFromContext(ctx); budget != nil {
		spent := time.Duration(budget.spent.Load())
		if spent >= maxWait {
			return 0
		}
		return maxWait - spent
	}
	return maxWait
}

// ChargeWSBusyWait records time actually spent sleeping for a busy session.
// No accounting is kept here for an unmarked context.
func ChargeWSBusyWait(ctx context.Context, elapsed time.Duration) {
	budget := wsBusyWaitBudgetFromContext(ctx)
	if budget == nil || elapsed <= 0 {
		return
	}
	const maxSpent = int64(1<<63 - 1)
	for {
		spent := budget.spent.Load()
		charge := min(int64(elapsed), maxSpent-spent)
		if budget.spent.CompareAndSwap(spent, spent+charge) {
			return
		}
	}
}
