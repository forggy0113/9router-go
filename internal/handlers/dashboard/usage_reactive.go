package dashboard

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"9router/proxy/internal/codexquota"
	"9router/proxy/internal/handlers/chat"
	"9router/proxy/internal/proxy/executor"
	"9router/proxy/internal/schedule"
)

var (
	errReactiveAuthExpired = errors.New("reactive usage authentication expired")
)

// reactiveRateLimited marks a 429 from the usage endpoint. retryAfter is the
// provider's requested delay; the cooldown applied is max(retryAfter, house
// floor) so a 429 can never shorten the failure cooldown.
type reactiveRateLimited struct{ retryAfter time.Duration }

func (e *reactiveRateLimited) Error() string { return "reactive usage rate limited" }

// parseRetryAfter reads a Retry-After header (delta-seconds or HTTP-date). A
// missing, negative or unparseable value yields 0, so the house cooldown still
// applies; an overflowing delta is capped at maxRetryAfter.
const maxRetryAfter = 24 * time.Hour

func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs < 0 {
			return 0
		}
		if secs > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > maxRetryAfter {
			return maxRetryAfter
		} else if d > 0 {
			return d
		}
	}
	return 0
}

// reactiveObservation is one quota reading: the session window's remaining
// fraction and reset deadline, plus whether any blocking (non-session) window
// is spent. Only fresh reads can trigger a ping.
type reactiveObservation struct {
	targetID       string
	remaining      float64
	resetAt        string
	blockingDead   bool
	headerRollover bool
}

// DashboardReactiveDeps is the production ReactiveDeps: it reads the stored
// connection, refreshes its OAuth token through the chat handler (the same
// single-flight path real traffic uses), observes the quota window over the
// connection's own scoped client, and only then asks the scheduler's decision
// function whether a ping is due.
type DashboardReactiveDeps struct {
	chatH *chat.ChatHandler
	now   func() time.Time
}

// NewDashboardReactiveDeps builds the adapter. chatH is the same instance the
// routes serve; a nil handler makes every tick a no-op rather than a panic.
func NewDashboardReactiveDeps(chatH *chat.ChatHandler) *DashboardReactiveDeps {
	return &DashboardReactiveDeps{chatH: chatH}
}

func (d *DashboardReactiveDeps) nowUTC() time.Time {
	if d != nil && d.now != nil {
		return d.now().UTC()
	}
	return time.Now().UTC()
}

// reactiveTickCache shares raw quota reads across multiple On reset rules on
// the same (provider, connID) within a single scheduler tick.
type reactiveTickCacheKey struct{}

type reactiveTickCache struct {
	mu    sync.Mutex
	reads map[[3]string]reactiveRead
}

type reactiveRead struct {
	codex         *codexquota.Usage
	quotas        map[string]any
	expiredHeader string
	err           error
}

func (d *DashboardReactiveDeps) ScopeReactiveTick(ctx context.Context) context.Context {
	return context.WithValue(ctx, reactiveTickCacheKey{}, &reactiveTickCache{reads: map[[3]string]reactiveRead{}})
}

// reactiveObsCache is the last reading per provider:connection. Bounded by the
// number of configured connections and overwritten every tick.
var (
	reactiveObsMu sync.RWMutex
	reactiveObs   = map[string]reactiveObservation{}
)

// pruneReactiveObs drops cache entries for connections that are no longer
// enabled, so a removed or opted-out connection cannot leave state behind. It
// takes the full keep set (every enabled provider:connection this pass) — a
// per-connection keep set would delete the peer baselines the other
// connections need for Codex drift and Claude catch-up.
func pruneReactiveObs(keep map[string]struct{}) {
	reactiveObsMu.Lock()
	defer reactiveObsMu.Unlock()
	for k := range reactiveObs {
		if _, ok := keep[k]; !ok {
			delete(reactiveObs, k)
		}
	}
}

// PruneReactiveObservations drops cached observations for connections that are
// no longer enabled. The scheduler calls it once per pass with the full enabled
// set; keep is keyed by "provider:connID".
func PruneReactiveObservations(keep map[string]struct{}) { pruneReactiveObs(keep) }

func (d *DashboardReactiveDeps) PruneReactiveObservations(keep map[string]struct{}) {
	pruneReactiveObs(keep)
}

// ReactiveTick implements schedule.ReactiveDeps.
func (d *DashboardReactiveDeps) ReactiveTick(ctx context.Context, provider, connID string, cfg schedule.Config, last schedule.ReactiveState, ping schedule.PingFunc) (schedule.ReactiveState, bool, error) {
	if d == nil || d.chatH == nil || ping == nil || !cfg.Connections[connID] && cfg.Current.WindowKey == "" || !reactiveUsageScoped(provider) {
		return last, false, nil
	}
	now := d.nowUTC()
	// Pruning is the scheduler's job, once per pass, against the full enabled
	// set (see PruneReactiveObservations). A per-connection prune here would
	// delete the peer baselines the other connections need.
	if last.FailedAt != "" && now.Before(parseReactiveTime(last.FailedAt)) {
		return last, false, nil
	}
	key := provider + ":" + cfg.ReactiveID(connID)
	ctx, err := d.chatH.BindPingTarget(ctx, provider, connID)
	if err != nil {
		d.storeObservation(key, reactiveObservation{})
		return failedReactiveState(last, now, err), false, err
	}
	target := chat.PingTargetID(ctx)
	if last.TargetID != target {
		last = schedule.ReactiveState{TargetID: target}
	}
	reactiveObsMu.RLock()
	cached := reactiveObs[key]
	reactiveObsMu.RUnlock()
	if cached.targetID != target && cached.resetAt != "" {
		cached = reactiveObservation{}
		d.storeObservation(key, cached)
	}
	if provider != "codex" && !schedule.ReactiveRefreshAhead(cached.resetAt, now) {
		return last, false, nil
	}
	window := cfg.Current.WindowKey
	obs, err := d.observe(ctx, provider, connID, window, now)
	now = d.nowUTC()
	if changed := chat.CheckPingTarget(ctx); changed != nil || errors.Is(err, executor.ErrACPSourceChanged) {
		d.storeObservation(key, reactiveObservation{})
		return last, false, errors.Join(schedule.ErrPingTargetChanged, changed, err)
	}
	if err != nil {
		// A usage read failure (unreachable provider, 5xx) is a connection
		// failure too: cool down rather than hammering the endpoint. A 429
		// extends the cooldown to the provider's Retry-After when it is longer.
		return failedReactiveState(last, now, err), false, err
	}
	obs.targetID = target
	// A complete header deadline seen before reset may roll over once. The old
	// counters describe the previous window, not the new one.
	if obs.headerRollover && cached.resetAt != obs.resetAt {
		obs = reactiveObservation{}
	}
	if obs.resetAt == "" || !obs.headerRollover && (schedule.ReactiveExhausted(obs.remaining) || obs.blockingDead) {
		d.storeObservation(key, obs)
		return last, false, nil
	}
	shouldPing, resetAt := schedule.ShouldReactivePing(provider, last, cached.resetAt, obs.resetAt, now)
	if !shouldPing {
		d.storeObservation(key, obs)
		return last, false, nil
	}
	state := last
	if err := ping(ctx, provider, connID); err != nil {
		if errors.Is(err, executor.ErrACPSourceChanged) {
			err = errors.Join(schedule.ErrPingTargetChanged, err)
		}
		if errors.Is(err, chat.ErrPingNotSent) || errors.Is(err, schedule.ErrPingTargetChanged) {
			if target != "" && errors.Is(err, schedule.ErrPingTargetChanged) {
				d.storeObservation(key, reactiveObservation{})
			}
			return last, false, err
		}
		// The ping failed, so nothing was consumed: the deadline that was due
		// stays unmarked and cached, so the catch-up fires again after the
		// cooldown. The fresh reading is dropped for now.
		return failedReactiveState(last, now, err), false, err
	}
	// The ping succeeded: the fresh reading becomes both the cache baseline and
	// the marked window.
	d.storeObservation(key, obs)
	state.LastPingAt = now.UTC().Format(time.RFC3339Nano)
	state.LastResetAt = resetAt
	state.FailedAt = ""
	return state, true, nil
}

// storeObservation records one reading as the connection's cache baseline.
func (d *DashboardReactiveDeps) storeObservation(key string, obs reactiveObservation) {
	reactiveObsMu.Lock()
	if obs.resetAt == "" {
		delete(reactiveObs, key)
	} else {
		reactiveObs[key] = obs
	}
	reactiveObsMu.Unlock()
}

// failedReactiveState records a failure marker so the cooldown applies. A 429
// extends the marker to the provider's Retry-After when that is longer than the
// house cooldown, so the next tick waits until ReactiveCooldownEnd.
func failedReactiveState(last schedule.ReactiveState, now time.Time, cause error) schedule.ReactiveState {
	var requested time.Duration
	var rl *reactiveRateLimited
	var status *codexquota.StatusError
	if errors.As(cause, &rl) {
		requested = rl.retryAfter
	} else if errors.As(cause, &status) && status.Status == http.StatusTooManyRequests {
		requested = parseRetryAfter(status.RetryAfter, now)
	}
	last.FailedAt = schedule.ReactiveCooldownEnd(now, requested).UTC().Format(time.RFC3339Nano)
	return last
}

// reactiveCredentials resolves the connection's current access token and the
// http client its proxy pool mandates. The token goes through the chat
// handler's single-flight refresh so a reactive tick can never spend a refresh
// token real traffic just rotated.
func (d *DashboardReactiveDeps) reactiveCredentials(ctx context.Context, provider, connID string) (string, *http.Client, error) {
	token, client, err := d.reactiveCredentialSnapshot(ctx, provider, connID)
	if err != nil || token == "" {
		return "", nil, err
	}
	if _, _, err := d.chatH.RefreshOAuthForClient(chat.WithStrictOAuthEgress(ctx), client, connID, token); err != nil {
		return "", nil, err
	}
	return d.reactiveCredentialSnapshot(ctx, provider, connID)
}

func (d *DashboardReactiveDeps) reactiveCredentialSnapshot(ctx context.Context, provider, connID string) (string, *http.Client, error) {
	conn, err := d.chatH.Repo.GetProviderConnectionByID(connID)
	if err != nil {
		return "", nil, err
	}
	// Eligibility is the connection row, not the settings map: an inactive,
	// removed or non-oauth connection must never be pinged.
	if conn == nil || conn.Provider != provider || conn.AuthType != "oauth" || conn.IsActive != 1 {
		return "", nil, nil
	}
	data, err := d.chatH.EffectiveConnectionData(ctx, provider, conn)
	if err != nil {
		return "", nil, err
	}
	token := strings.TrimSpace(data.AccessToken)
	if token == "" {
		return "", nil, nil
	}
	client, err := d.chatH.PingClient(data)
	if err != nil || client == nil {
		return "", nil, err
	}
	return token, client, nil
}

func (d *DashboardReactiveDeps) observe(ctx context.Context, provider, connID, key string, now time.Time) (reactiveObservation, error) {
	if key == "" {
		key = schedule.DefaultReactiveWindow(provider)
	}
	if key == "" {
		return reactiveObservation{}, nil
	}
	read := d.readAccount(ctx, provider, connID, now)
	if read.err != nil {
		return reactiveObservation{}, read.err
	}
	if read.codex != nil {
		return codexObservation(read.codex, key, now), nil
	}
	if key == "daily" && read.expiredHeader != "" {
		return reactiveObservation{resetAt: read.expiredHeader, headerRollover: true}, nil
	}
	return genericObservation(read.quotas, key), nil
}

func (d *DashboardReactiveDeps) readAccount(ctx context.Context, provider, connID string, now time.Time) reactiveRead {
	cache, _ := ctx.Value(reactiveTickCacheKey{}).(*reactiveTickCache)
	account := [3]string{provider, connID, chat.PingTargetID(ctx)}
	if cache != nil {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if read, ok := cache.reads[account]; ok {
			return read
		}
	}
	var read reactiveRead
	switch provider {
	case "codex":
		token, client, err := d.reactiveCredentials(ctx, provider, connID)
		read.err = err
		if err == nil && token != "" && client != nil {
			read.codex, read.err = codexquota.Fetch(ctx, client, token)
		}
	case "claude":
		read.quotas, read.err = d.fetchClaudeQuotasLive(ctx, connID, now)
	default:
		read.quotas, read.err = d.fetchGenericQuotasLive(ctx, provider, connID, now, &read.expiredHeader)
	}
	if cache != nil {
		cache.reads[account] = read
	}
	return read
}

func (d *DashboardReactiveDeps) fetchClaudeQuotasLive(ctx context.Context, connID string, now time.Time) (map[string]any, error) {
	token, client, err := d.reactiveCredentials(ctx, "claude", connID)
	if err != nil || token == "" || client == nil {
		return nil, err
	}
	headers := map[string]string{
		"Authorization":     "Bearer " + token,
		"Accept":            "application/json",
		"anthropic-beta":    claudeUsageBeta,
		"anthropic-version": claudeUsageVersion,
		"User-Agent":        chat.ApplyClaudeCLIVersionHeader(claudeUsageUserAgent),
	}
	fetchURL := claudeUsageURL
	if !strings.Contains(fetchURL, "?") {
		fetchURL += "?"
	} else {
		fetchURL += "&"
	}
	status, hdr, body, err := usageDoWithClient(ctx, client, http.MethodGet, fetchURL+"cedar_ember=1&skip_spend=1", headers, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, errReactiveAuthExpired
	}
	if status == http.StatusTooManyRequests {
		// Respect the provider's Retry-After, but never retry sooner than
		// the house failure cooldown.
		return nil, &reactiveRateLimited{retryAfter: parseRetryAfter(hdr.Get("Retry-After"), now)}
	}
	if status < 200 || status >= 300 {
		return nil, errors.New("claude reactive usage unavailable")
	}
	return parseClaudeUsage(usageJSON(body)).quotas, nil
}

func codexObservation(q *codexquota.Usage, key string, now time.Time) reactiveObservation {
	w, other := q.Session, q.Weekly
	switch key {
	case "", "session":
	case "weekly":
		w, other = other, w
	default:
		return reactiveObservation{}
	}
	if w == nil || !w.UsageKnown || w.ResetAt == nil || w.Blocked {
		return reactiveObservation{}
	}
	if w.ResetAfter != nil && (*w.ResetAfter < 0 || *w.ResetAfter > 0 && !w.ResetAt.After(now)) {
		return reactiveObservation{}
	}
	blockingDead := other != nil && (other.Blocked || !other.UsageKnown || schedule.ReactiveExhausted(other.Remaining()))
	return reactiveObservation{
		remaining:    w.Remaining(),
		resetAt:      w.ResetAt.UTC().Format(time.RFC3339),
		blockingDead: blockingDead,
	}
}

func parseReactiveTime(v string) time.Time { t, _ := time.Parse(time.RFC3339Nano, v); return t }
