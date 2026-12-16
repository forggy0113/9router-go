package proxy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"9router/proxy/internal/log"
)

// transientRetryPolicy is the Go form of upstream's DEFAULT_RETRY_CONFIG
// (open-sse/config/runtimeConfig.js:78-83): how many extra attempts a
// temporarily-unavailable upstream gets, and how long to wait between them.
//
//	502: 3 attempts @3s   503: 3 attempts @2s   504: 2 attempts @3s
//
// 429 is deliberately absent. Upstream sets its attempts to 0 there so a
// throttled credential is handed to the next account instead of being retried
// against the same window, and this gateway keeps that contract: a 429 belongs
// to the account-fallback path, not here.
var transientRetryPolicy = map[int]transientRetry{
	http.StatusBadGateway:         {attempts: 3, delay: 3 * time.Second},
	http.StatusServiceUnavailable: {attempts: 3, delay: 2 * time.Second},
	http.StatusGatewayTimeout:     {attempts: 2, delay: 3 * time.Second},
}

type transientRetry struct {
	attempts int
	delay    time.Duration
}

type noReplayKey struct{}

type dispatchScope struct{ sent *atomic.Bool }

// WithoutReplay gives a trigger and all its descendants one model attempt.
func WithoutReplay(ctx context.Context) context.Context {
	if ReplayDisabled(ctx) {
		return ctx
	}
	return context.WithValue(ctx, noReplayKey{}, dispatchScope{sent: new(atomic.Bool)})
}

// NonModelCall preserves egress and redirect restrictions for setup and polling
// without spending the model attempt. Use only on the auxiliary call itself.
func NonModelCall(ctx context.Context) context.Context {
	if !ReplayDisabled(ctx) {
		return ctx
	}
	return context.WithValue(ctx, noReplayKey{}, dispatchScope{})
}

// ReplayDisabled also applies to executor-owned retries, such as forced refresh on 401.
func ReplayDisabled(ctx context.Context) bool {
	return ctx != nil && ctx.Value(noReplayKey{}) != nil
}

// ClaimModelDispatch runs at each transport exit, before any bytes can be sent.
// Even a failed send spends the attempt: the provider may have received it.
func ClaimModelDispatch(ctx context.Context) error {
	scope, _ := ctx.Value(noReplayKey{}).(dispatchScope)
	if scope.sent != nil && !scope.sent.CompareAndSwap(false, true) {
		return errors.New("auto-ping model already dispatched")
	}
	return nil
}

// ModelDispatched distinguishes a real attempt from a local executor response.
func ModelDispatched(ctx context.Context) bool {
	scope, _ := ctx.Value(noReplayKey{}).(dispatchScope)
	return scope.sent != nil && scope.sent.Load()
}

type seatBudgetCtxKey struct{}

// WithSeatBudget attaches a seat attempt budget in milliseconds to ctx.
func WithSeatBudget(ctx context.Context, ms int) context.Context {
	return context.WithValue(ctx, seatBudgetCtxKey{}, ms)
}

func resolveSeatBudget(ctx context.Context) int {
	if ctx != nil {
		if val, ok := ctx.Value(seatBudgetCtxKey{}).(int); ok && val > 0 {
			return val
		}
	}
	for _, envVar := range []string{"SEAT_ATTEMPT_BUDGET_MS", "NINEROUTER_SEAT_ATTEMPT_BUDGET_MS"} {
		if val := os.Getenv(envVar); val != "" {
			if ms, err := strconv.Atoi(val); err == nil && ms > 0 {
				return ms
			}
		}
	}
	return 0
}

// retryTransientUpstream repeats a failed transient attempt per
// transientRetryPolicy, bounded by per-seat attempt budget (upstream #5341).
func retryTransientUpstream(
	ctx context.Context,
	send func(context.Context) (*http.Response, error),
) (*http.Response, error) {
	seatBudgetMs := resolveSeatBudget(ctx)
	startTime := time.Now()

	executeAttempt := func() (*http.Response, error) {
		return send(ctx)
	}

	resp, err := executeAttempt()
	var ue *UpstreamError
	if !errors.As(err, &ue) || ReplayDisabled(ctx) {
		return resp, err
	}

	policy, retryable := transientRetryPolicy[ue.StatusCode]
	for attempt := 1; retryable && attempt <= policy.attempts; attempt++ {
		elapsed := time.Since(startTime).Milliseconds()
		waitMs := policy.delay.Milliseconds()

		if seatBudgetMs > 0 {
			if elapsed+waitMs > int64(seatBudgetMs) {
				log.Debug("retry", "seat attempt budget exceeded, skipping retry", "status", ue.StatusCode, "elapsed_ms", elapsed, "budget_ms", seatBudgetMs, "wait_ms", waitMs)
				return resp, err
			}
		}

		if waitErr := sleepCtx(ctx, policy.delay); waitErr != nil {
			log.Debug("retry", "retry abandoned, client gone", "status", ue.StatusCode, "attempt", attempt)
			return nil, err
		}
		log.Debug("retry", "transient upstream failure, retrying", "status", ue.StatusCode, "attempt", attempt, "max", policy.attempts, "delay_ms", policy.delay.Milliseconds())

		resp, err = executeAttempt()
		if !errors.As(err, &ue) {
			return resp, err
		}
		_, retryable = transientRetryPolicy[ue.StatusCode]
	}
	return resp, err
}

// sleepCtx waits for d, or returns early when ctx ends. A plain time.Sleep would
// keep the request alive for the whole backoff after the client disconnected.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
