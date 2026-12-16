package dashboard

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"time"

	"9router/proxy/internal/fetchgate"
	"9router/proxy/internal/handlers/chat"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/headerquota"
	"9router/proxy/internal/log"
	"9router/proxy/internal/models"
	"9router/proxy/internal/providers"
)

// refuseTurnedOffConnection writes the typed refusal for an inactive
// connection and reports whether it refused.
//
// 9router-pro v0.5.109-pro.16 (operator behaviour, not upstream parity): a
// quota endpoint must never refresh a token or call the provider for a
// connection the operator switched off. The old paths either spent the
// upstream call anyway, or answered an empty-quota payload that read as real
// exhaustion.
func refuseTurnedOffConnection(w http.ResponseWriter, conn *models.ProviderConnection) bool {
	if conn == nil || conn.IsActive == 1 {
		return false
	}
	writePlainError(w, http.StatusBadRequest, "Connection is turned off.")
	return true
}

// quotaFetchGate paces every live quota read this handler makes (issue #30).
//
// The quota tracker refreshes every visible connection in one tick, so a user
// with ten accounts behind one office IP fired ten quota reads within a few
// milliseconds. Google answered 429, and the chat path reads a 429 as real
// quota exhaustion — locking accounts whose tokens were still live, and taking
// the paid combos down with them. Upstream decolua/9router has no throttle here
// either, so this is a deliberate gap and not a parity regression.
//
// The floor is 250ms with up to 120ms of jitter on top: enough that a burst
// stops looking like a fleet sharing one egress IP, cheap enough that ten
// accounts still refresh inside a couple of seconds. Only the start of a
// request is paced, so a single account's manual refresh is never delayed.
var quotaFetchGate = fetchgate.New(250*time.Millisecond, 120*time.Millisecond)

// acquireQuotaSlot blocks until this request may talk to the provider. It
// returns false when the client gave up while queued — usually a dashboard
// that navigated away mid-refresh — in which case the caller abandons the
// fetch instead of spending an upstream request on a response nobody reads.
func acquireQuotaSlot(w http.ResponseWriter, r *http.Request) bool {
	if err := quotaFetchGate.Acquire(r.Context()); err != nil {
		if r.Context().Err() == nil {
			handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return false
	}
	return true
}

// antigravityUsageToken resolves the Google token and project used by the
// dashboard quota RPCs. agy-acp connections either carry their own token or
// reference an antigravity source connection; both read the same quota API.
func (h *DashboardHandler) antigravityUsageToken(ctx context.Context, provider string, data map[string]any) (string, string) {
	_, token, projectID, _ := h.antigravityUsageContext(ctx, provider, data)
	return token, projectID
}

// antigravityUsageTokenErr resolves the Google token and project, propagating
// operational errors in scoped (reactive auto-ping) reads so failures enter
// cooldown instead of silently retrying every tick.
func (h *DashboardHandler) antigravityUsageTokenErr(ctx context.Context, provider string, data map[string]any) (string, string, error) {
	_, token, projectID, err := h.antigravityUsageContext(ctx, provider, data)
	return token, projectID, err
}

func (h *DashboardHandler) antigravityUsageContext(ctx context.Context, provider string, data map[string]any) (context.Context, string, string, error) {
	accessToken, _ := data["accessToken"].(string)
	projectID, _ := data["projectId"].(string)
	scope, scoped := ctx.Value(usageScopeKey{}).(*usageScope)
	if provider != "agy-acp" {
		return ctx, accessToken, projectID, nil
	}
	source, err := chat.ACPSourceConnection(data)
	if err != nil {
		return ctx, "", "", err
	}
	if source == "" {
		return ctx, accessToken, projectID, nil
	}
	src, err := chat.ACPSourceAccount(h.Repo, source)
	if err != nil {
		return ctx, "", "", err
	}
	var srcData map[string]any
	if err := json.Unmarshal([]byte(src.Data), &srcData); err != nil {
		return ctx, "", "", fmt.Errorf("agy-acp: decode source connection %q: %w", source, err)
	}
	// Bind this request's strict source egress before any OAuth refresh or quota RPC.
	srcCtx, ok := h.sourceRefreshScope(ctx, src)
	if !ok {
		return ctx, "", "", fmt.Errorf("agy-acp: source connection %q egress unavailable", source)
	}
	srcCreds := usageCredentials{raw: srcData, provider: "antigravity"}
	if srcCreds.needsRefresh() {
		if !scoped {
			out := h.runUsageRefresh(srcCtx, src, srcCreds)
			if out.err != nil {
				log.Warn("usage", "source credential refresh failed", "provider", src.Provider, "conn", src.ID, "error", out.err)
			}
			current, readErr := chat.ACPSourceAccount(h.Repo, source)
			if readErr != nil {
				return srcCtx, "", "", readErr
			}
			if !out.refreshed && current.Data != src.Data {
				return srcCtx, "", "", fmt.Errorf("agy-acp: source connection %q changed during refresh", source)
			}
			srcCtx, ok = h.sourceRefreshScope(srcCtx, current)
			if !ok {
				return srcCtx, "", "", fmt.Errorf("agy-acp: source connection %q egress unavailable", source)
			}
			if out.refreshed {
				var fresh map[string]any
				if err := json.Unmarshal([]byte(current.Data), &fresh); err != nil {
					return srcCtx, "", "", fmt.Errorf("agy-acp: decode source connection %q: %w", source, err)
				}
				srcData = fresh
			}
		} else {
			if err := h.refreshScopedUsageCredentials(srcCtx, src, srcData, scope.client); err != nil {
				return srcCtx, "", "", err
			}
		}
	}
	accessToken, _ = srcData["accessToken"].(string)
	projectID, _ = srcData["projectId"].(string)
	if scoped && accessToken == "" {
		return srcCtx, "", "", fmt.Errorf("agy-acp: source connection %q has no access token", source)
	}
	return srcCtx, accessToken, projectID, nil
}

// manualUsageSnapshot keeps the requested owner pinned across the gate and source refresh.
func (h *DashboardHandler) manualUsageSnapshot(conn *models.ProviderConnection, source string) (*models.ProviderConnection, map[string]any, error) {
	latest, err := h.Repo.GetProviderConnectionByID(conn.ID)
	if err != nil {
		return nil, nil, err
	}
	if latest == nil || latest.IsActive != 1 || latest.Provider != conn.Provider || latest.AuthType != conn.AuthType {
		return latest, nil, errReactiveAuthExpired
	}
	stored, err := latestStoredCredentials(latest)
	if err != nil {
		return nil, nil, err
	}
	if conn.Provider == "agy-acp" {
		if current, err := chat.ACPSourceConnection(stored.raw); err != nil || current != source || stored.raw == nil {
			return nil, nil, errReactiveAuthExpired
		}
	}
	return latest, stored.raw, nil
}

// HandleGetConnectionUsage handles GET /api/usage/{connectionId}
//
// Upstream parity (src/app/api/usage/[connectionId]/route.js): an OAuth
// connection inside its expiry window is refreshed before the read, and a
// provider that reports an auth failure as a message rather than a status is
// force-refreshed and read once more. Both halves are what keep a stale token
// from surfacing as "quota API rejected the current token. Chat may still
// work." while chat traffic — refreshing on its own path — keeps working
// (#78 item 4).
func (h *DashboardHandler) HandleGetConnectionUsage(w http.ResponseWriter, r *http.Request) {
	connID := getURLParam(r, "connectionId")
	if connID == "" {
		connID = getURLParam(r, "id")
	}
	if connID == "" {
		handlerutil.WriteJSONError(w, http.StatusBadRequest, "missing connectionId")
		return
	}

	conn, err := h.Repo.GetProviderConnectionByID(connID)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if conn == nil {
		handlerutil.WriteJSONError(w, http.StatusNotFound, "connection not found")
		return
	}
	// A turned-off connection is never read against upstream (9router-pro
	// v0.5.109-pro.16, operator behaviour): the empty-quota answer it used
	// to fall through to read as real exhaustion, and the token refresh
	// before it spent an upstream call on an account the operator switched
	// off. Refuse with a typed error instead.
	if refuseTurnedOffConnection(w, conn) {
		return
	}

	var data map[string]any
	if conn.Data != "" {
		_ = json.Unmarshal([]byte(conn.Data), &data)
	}
	writeUsage := func(response map[string]any) {
		h.pingWindows.remember(conn.Provider, connID, response)
		handlerutil.WriteJSON(w, http.StatusOK, response)
	}
	// A quota captured from an upstream response's headers (issue #2137) is
	// preferred over a live usage call: the numbers arrived on traffic the
	// gateway already served, so serving them costs one cache read instead
	// of an upstream request and a 250ms gate slot. Only a fresh, complete
	// reading qualifies; anything else falls through to the fetcher below.
	if snap, ok := headerquota.SnapshotFor(connID); ok && conn.Provider != "agy-acp" && snap.Fresh(time.Now().UTC()) {
		if !snap.Complete {
			h.pingWindows.remember(conn.Provider, connID, nil)
			handlerutil.WriteJSON(w, http.StatusOK, headerQuotaResponse(conn.Provider, snap))
			return
		}
		writeUsage(headerQuotaResponse(conn.Provider, snap))
		return
	}

	// Live provider quota fetchers (ports of open-sse/services/usage/*.js).
	// Antigravity keeps its existing dedicated path below.
	if !acquireQuotaSlot(w, r) {
		return
	}

	usageCtx := r.Context()
	var source string
	if conn.Provider == "agy-acp" {
		source, err = chat.ACPSourceConnection(data)
		if err == nil && source != "" && h.ChatH != nil {
			usageCtx, err = h.ChatH.BindPingTarget(usageCtx, conn.Provider, connID)
			if err == nil {
				err = chat.CheckACPSource(usageCtx, connID, source)
			}
		}
	}
	// Even unexpired credentials and their proxy may have changed while queued.
	if chat.UsesOAuthSnapshotCAS(conn.Provider) {
		provider := conn.Provider
		if err == nil {
			conn, data, err = h.manualUsageSnapshot(conn, source)
		}
		if err != nil {
			h.pingWindows.remember(provider, connID, nil)
			if provider != "agy-acp" && refuseTurnedOffConnection(w, conn) {
				return
			}
			handlerutil.WriteJSON(w, http.StatusOK, map[string]any{"plan": provider, "quotas": map[string]any{}})
			return
		}
		if source == "" && h.ChatH != nil {
			var ok bool
			if usageCtx, ok = h.sourceRefreshScope(usageCtx, conn); !ok {
				data = nil
			}
		}
	}
	creds := usageCredentials{raw: data, provider: conn.Provider}
	// A pre-read refresh only makes sense when the token is inside its expiry
	// window. When it is not, the single retry below is the one attempt: a
	// second call would repeat a request whose outcome is already known.
	preRead := usageRefreshOutcome{}
	if creds.needsRefresh() {
		preRead = h.runUsageRefresh(usageCtx, conn, creds)
		if preRead.err != nil {
			log.Warn("usage", "credential refresh failed", "provider", conn.Provider, "conn", connID, "error", preRead.err)
		}
	}

	// Never use a rejected write's in-memory grant. Fallback requires an unchanged owner.
	if chat.UsesOAuthSnapshotCAS(conn.Provider) && preRead.attempted {
		var latest *models.ProviderConnection
		latest, data, err = h.usageAfterRefresh(conn, preRead.refreshed)
		if err != nil {
			log.Warn("usage", "credential snapshot unavailable", "conn", connID, "error", err)
		} else if h.ChatH != nil {
			var ok bool
			if usageCtx, ok = h.sourceRefreshScope(usageCtx, latest); !ok {
				data = nil
			}
		}
	}

	readStartedAt := time.Now().UTC()
	// A MiniMax Code desktop-lease connection stores no token of its own:
	// borrow the desktop app's sign-in from the broker so the usage fetcher
	// reads the account's quota instead of refusing the connection (upstream
	// decolua/9router@201e81fb). The eligibility gate already accepts lease
	// connections (connections.go); this is the fetch-side half.
	applyMiniMaxLeaseForUsage(r.Context(), conn.Provider, conn.AuthType, data)

	res, ok := fetchProviderUsage(usageCtx, conn.Provider, data)
	// Upstream force-refreshes and retries exactly once here
	// (src/app/api/usage/[connectionId]/route.js): a stored access token can age
	// out while the refresh token is still good. That retry is only worth a call
	// when this request has not already had one and it failed — repeating a
	// rejected exchange just spent the call twice and logged the same failure
	// twice, which is what the double warning per account came from.
	if ok && !preRead.attempted && isAuthExpiredUsageMessage(res) {
		retry := h.runUsageRefresh(usageCtx, conn, creds)
		if retry.err != nil {
			log.Warn("usage", "forced credential refresh failed", "provider", conn.Provider, "conn", connID, "error", retry.err)
		} else if retry.refreshed {
			retryData := data
			if chat.UsesOAuthSnapshotCAS(conn.Provider) {
				var latest *models.ProviderConnection
				latest, retryData, err = h.usageAfterRefresh(conn, retry.refreshed)
				if err != nil {
					log.Warn("usage", "credential snapshot unavailable after retry", "conn", connID, "error", err)
					retryData = nil
				} else if h.ChatH != nil {
					var scopeOK bool
					if usageCtx, scopeOK = h.sourceRefreshScope(usageCtx, latest); !scopeOK {
						retryData = nil
					}
				}
			}
			if retryData != nil {
				if retried, retryOK := fetchProviderUsage(usageCtx, conn.Provider, retryData); retryOK {
					h.recoverClaudeUsageLocks(r.Context(), conn, retried)
					h.releaseRateLimitLocksOnUsage(r.Context(), connID, retried, readStartedAt)
					h.releaseBillingHoldoutOnUsage(r.Context(), connID, retried, readStartedAt)
					writeUsage(retried.toResponse())
					return
				}
			}
		}
	}
	if ok {
		h.syncCodexPlanFromUsage(r.Context(), conn, data, res.plan)
		h.recoverClaudeUsageLocks(r.Context(), conn, res)
		h.releaseRateLimitLocksOnUsage(r.Context(), connID, res, readStartedAt)
		h.releaseBillingHoldoutOnUsage(r.Context(), connID, res, readStartedAt)
		writeUsage(res.toResponse())
		return
	}

	// Antigravity quota resolution (dashboard presentation with tier check +
	// weekly overlay — parity with open-sse/services/usage/google.js).
	// agy-acp reads the same Google quota RPCs; it used to fall through to
	// the lock-only fallback and never show per-model rows.
	if (conn.Provider == "antigravity" || conn.Provider == "agy-acp") && data != nil {
		usageCtx, accessToken, projectID, err := h.antigravityUsageContext(usageCtx, conn.Provider, data)
		if err == nil && source != "" {
			_, _, err = h.manualUsageSnapshot(conn, source)
		}
		if err == nil && accessToken != "" {
			// The slot above is already held; taking a second one made every
			// Antigravity account queue for two consecutive 250ms gaps even
			// though it issues one burst of upstream reads.

			// The gate is paced on the request context, not this deadline, so a
			// long queue cannot expire a fetch that has not started yet; the
			// 30s budget covers the upstream call itself.
			ctx, cancel := context.WithTimeout(usageCtx, 30*time.Second)
			defer cancel()

			res := fetchAntigravityDashboardUsage(ctx, accessToken, projectID)
			h.releaseRateLimitLocksOnUsage(r.Context(), connID, res, readStartedAt)
			h.releaseBillingHoldoutOnUsage(r.Context(), connID, res, readStartedAt)
			writeUsage(res.toResponse())
			return
		}
	}

	// Fallback for connections with rate limit or locks in data
	respQuotas := make(map[string]any)
	if data != nil {
		if rateLimitedUntil, ok := data["rateLimitedUntil"].(string); ok && rateLimitedUntil != "" {
			respQuotas["default"] = map[string]any{
				"remainingPercentage": 0,
				"resetAt":             rateLimitedUntil,
				"displayName":         conn.Provider,
			}
		}
		for k, v := range data {
			if len(k) > 10 && k[:10] == "modelLock_" {
				model := k[10:]
				if lockStr, ok := v.(string); ok && lockStr != "" {
					respQuotas[model] = map[string]any{
						"remainingPercentage": 0,
						"resetAt":             lockStr,
						"displayName":         model,
					}
				}
			}
		}
	}

	h.pingWindows.remember(conn.Provider, connID, nil)
	handlerutil.WriteJSON(w, http.StatusOK, map[string]any{
		"plan":   conn.Provider,
		"quotas": respQuotas,
	})
}

// HandleGetUsageProviders handles GET /api/usage/providers
func (h *DashboardHandler) HandleGetUsageProviders(w http.ResponseWriter, r *http.Request) {
	conns, err := h.Repo.GetProviderConnections("", false)
	if err != nil {
		handlerutil.WriteJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	seen := make(map[string]bool)
	type ProviderItem struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var list []ProviderItem
	activeKeys := make(map[string]int)
	for _, c := range conns {
		if c.Provider != "" && !seen[c.Provider] {
			canonical := providers.ResolveAlias(c.Provider)
			if cfg, ok := providers.KnownProviders[canonical]; ok && cfg.Hidden {
				continue
			}
			seen[c.Provider] = true
			list = append(list, ProviderItem{
				ID:   c.Provider,
				Name: c.Provider,
			})
		}
		if c.IsActive == 1 && seen[c.Provider] {
			activeKeys[c.Provider]++
		}
	}
	resp := map[string]any{"providers": list}
	// Additive aggregate (9router-pro v0.5.109-pro.19, opt83): the provider
	// holding the most active keys, with the count. Ties go to the first
	// provider in the list, so the answer is deterministic, and an install
	// with no active keys omits the field entirely — the response is then
	// byte-identical to what this endpoint returned before.
	top, topCount := "", 0
	for _, item := range list {
		if n := activeKeys[item.ID]; n > topCount {
			top, topCount = item.ID, n
		}
	}
	if top != "" {
		resp["mostKeysProvider"] = map[string]any{"provider": top, "activeKeys": topCount}
	}
	handlerutil.WriteJSON(w, http.StatusOK, resp)
}
