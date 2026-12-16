package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	json "encoding/json/v2"

	"9router/proxy/internal/handlers/chat"
	"9router/proxy/internal/headerquota"
	"9router/proxy/internal/models"
	"9router/proxy/internal/schedule"
)

func (d *DashboardReactiveDeps) fetchGenericQuotasLive(ctx context.Context, provider, connID string, now time.Time, expiredHeader *string) (map[string]any, error) {
	snap, hasSnap := headerquota.SnapshotFor(connID)
	hasSnap = hasSnap && provider != "agy-acp" // Connection headers cannot identify an ACP source.
	fresh := hasSnap && snap.Fresh(now)
	if !fresh {
		// Read the live credentials, binding and egress only after waiting for a slot.
		if err := quotaFetchGate.Acquire(ctx); err != nil {
			return nil, err
		}
	}
	conn, err := d.chatH.Repo.GetProviderConnectionByID(connID)
	if err != nil {
		return nil, err
	}
	if conn == nil || conn.Provider != provider || conn.IsActive != 1 {
		return nil, nil
	}
	if fresh {
		if !snap.Complete {
			return nil, nil
		}
		quotas, _ := headerQuotaResponse(provider, snap)["quotas"].(map[string]any)
		return quotas, nil
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(conn.Data), &data); err != nil {
		return nil, err
	}
	if provider == "agy-acp" {
		source, err := chat.ACPSourceConnection(data)
		if err != nil {
			return nil, err
		}
		if err := chat.CheckACPSource(ctx, connID, source); err != nil {
			return nil, err
		}
	}
	// The typed decode is memoized, so only the fetchers' map costs a parse.
	cd, err := d.chatH.EffectiveConnectionData(ctx, provider, conn)
	if err != nil {
		return nil, err
	}
	client, err := d.chatH.PingClient(cd)
	if err != nil {
		return nil, err
	}
	scope := &usageScope{client: client}
	ctx = context.WithValue(ctx, usageScopeKey{}, scope)
	h := &DashboardHandler{Repo: d.chatH.Repo, ChatH: d.chatH}
	creds := usageCredentials{raw: data, provider: conn.Provider}
	if creds.needsRefresh() && canAttemptRefresh(conn, data) {
		if err := h.refreshScopedUsageCredentials(ctx, conn, data, client); err != nil {
			return nil, err
		}
	}
	// Borrow only into the request-local decode, never the cached credentials.
	applyMiniMaxLeaseForUsage(ctx, conn.Provider, conn.AuthType, data)
	res, ok := fetchProviderUsage(ctx, conn.Provider, data)
	if !ok && (provider == "antigravity" || provider == "agy-acp") && data != nil {
		token, projectID, err := h.antigravityUsageTokenErr(ctx, provider, data)
		if err != nil {
			return nil, err
		}
		if token != "" {
			res, ok = fetchAntigravityDashboardUsage(ctx, token, projectID), true
		}
	}
	if !ok {
		// Only a header-only account can catch up without a new live reading.
		if reset := parseReactiveTime(snap.ResetAt); hasSnap && snap.Complete && !now.Before(reset) && now.Sub(reset) <= schedule.DefaultTickInterval {
			*expiredHeader = snap.ResetAt
		}
		return nil, nil
	}
	if err := scope.failure(); err != nil {
		return nil, err
	}
	if len(res.quotas) == 0 && res.message != "" {
		return nil, errors.New("reactive quota unavailable")
	}
	return res.quotas, nil
}

func genericObservation(quotas map[string]any, windowKey string) reactiveObservation {
	row, _ := quotas[windowKey].(map[string]any)
	resetAt, _ := row["resetAt"].(string)
	if parseReactiveTime(resetAt).IsZero() || row["unlimited"] == true {
		return reactiveObservation{}
	}
	total, hasTotal := usageFiniteNum(row["total"])
	used, hasUsed := usageFiniteNum(row["used"])
	if hasTotal && total <= 0 || hasUsed && used < 0 {
		return reactiveObservation{}
	}
	for _, key := range []string{"remainingPercentage", "colorPercentage", "remaining"} {
		if row[key] == nil {
			continue
		}
		n, ok := usageFiniteNum(row[key])
		if !ok || n < 0 || key != "remaining" && n > 100 || key == "remaining" && hasTotal && n > total {
			return reactiveObservation{}
		}
		return reactiveObservation{remaining: n, resetAt: resetAt}
	}
	if !hasTotal || !hasUsed {
		return reactiveObservation{}
	}
	return reactiveObservation{remaining: total - used, resetAt: resetAt}
}

// The usage fetchers normally turn HTTP failures into display messages. Keep
// the status for the scheduler, including failures from auxiliary quota calls.
type usageScopeKey struct{}
type usageScope struct {
	client *http.Client
	mu     sync.Mutex
	err    error
}

func (s *usageScope) failure() error { s.mu.Lock(); defer s.mu.Unlock(); return s.err }

// sourceRefreshScope binds a read to the source connection's own strict
// egress, so refreshing or querying a referenced account never falls back to
// the referencing account's proxy or a default direct client.
func (h *DashboardHandler) sourceRefreshScope(ctx context.Context, src *models.ProviderConnection) (context.Context, bool) {
	if h.ChatH == nil {
		return ctx, false
	}
	cd, err := h.ChatH.EffectiveConnectionData(ctx, src.Provider, src)
	if err != nil {
		return ctx, false
	}
	client, err := h.ChatH.PingClient(cd)
	if err != nil {
		return ctx, false
	}
	if scope, scoped := ctx.Value(usageScopeKey{}).(*usageScope); scoped {
		// The request owns this scope. Keep the shared error collector for the quota RPCs.
		scope.client = client
		return ctx, true
	}
	return context.WithValue(ctx, usageScopeKey{}, &usageScope{client: client}), true
}
func scopedUsageClient(ctx context.Context, fallback *http.Client) *http.Client {
	if scope, ok := ctx.Value(usageScopeKey{}).(*usageScope); ok {
		return scope.client
	}
	return fallback
}
func doUsageRequest(req *http.Request, fallback *http.Client) (*http.Response, error) {
	scope, ok := req.Context().Value(usageScopeKey{}).(*usageScope)
	if !ok {
		return fallback.Do(req)
	}
	resp, err := scope.client.Do(req)
	scope.mu.Lock()
	defer scope.mu.Unlock()
	// Concurrent auxiliary calls may finish in either order. Preserve the longest 429.
	prior, _ := errors.AsType[*reactiveRateLimited](scope.err)
	switch {
	case err == nil && resp.StatusCode == http.StatusTooManyRequests:
		delay := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if prior == nil || delay > prior.retryAfter {
			scope.err = &reactiveRateLimited{retryAfter: delay}
		}
	case prior == nil && err != nil:
		scope.err = err
	case prior == nil && resp.StatusCode >= 500:
		scope.err = fmt.Errorf("quota request returned %d", resp.StatusCode)
	}
	return resp, err
}
