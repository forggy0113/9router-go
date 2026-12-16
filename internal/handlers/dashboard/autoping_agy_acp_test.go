package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/oauth"
	"9router/proxy/internal/schedule"
)

func TestACPUsageNeverRefreshesReferencedInline(t *testing.T) {
	fastQuotaGate(t)
	useAntigravityQuotaServer(t, antigravityPaidQuotaServer(t))
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	addOAuthConn(t, repo, "src", "antigravity", "source")
	registerStubRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		t.Error("refreshed inline grant on referenced account")
		return nil, errors.New("wrong account")
	})
	data := `{"accessToken":"inline","refreshToken":"grant","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"sourceConnection":"src"}}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
		t.Fatal(err)
	}
	conn, err := repo.GetProviderConnectionByID("acp")
	if err != nil || conn == nil {
		t.Fatalf("read ACP: %v", err)
	}
	// A queued refresh may still hold an inline snapshot from before the edit.
	stale := usageCredentials{provider: conn.Provider, raw: map[string]any{"refreshToken": "stale"}}
	(&DashboardHandler{Repo: repo}).runUsageRefresh(t.Context(), conn, stale)
	rec := httptest.NewRecorder()
	dash := NewDashboardHandler(repo)
	dash.ChatH = h
	setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
	if rec.Code != http.StatusOK || !hasQuotaRow(rec.Body.String(), "gemini-4-hydrogen-high") {
		t.Errorf("dashboard status=%d: %s", rec.Code, rec.Body.String())
	}
	read := NewDashboardReactiveDeps(h).readAccount(t.Context(), "agy-acp", "acp", time.Now())
	if read.err != nil || len(read.quotas) == 0 {
		t.Errorf("reactive quota: %v", read.err)
	}
}

func TestACPUsageRejectsInvalidReferences(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	defer cleanup()
	addOAuthConn(t, repo, "disabled", "antigravity", "disabled")
	addOAuthConn(t, repo, "wrong", "claude", "wrong")
	if err := repo.UpdateProviderConnection("disabled", "disabled", nil, false, `{"accessToken":"disabled"}`); err != nil {
		t.Fatal(err)
	}
	h := &DashboardHandler{Repo: repo}
	for _, bad := range []any{nil, false, 42, "", " ", "missing", "disabled", "wrong"} {
		data := map[string]any{"accessToken": "inline", "providerSpecificData": map[string]any{"sourceConnection": bad}}
		if token, _ := h.antigravityUsageToken(t.Context(), "agy-acp", data); token != "" {
			t.Errorf("accepted invalid reference %v", bad)
		}
	}
}

func TestACPResetBoundToObservedSource(t *testing.T) {
	fastQuotaGate(t)
	const window = "gemini-4-hydrogen-high"
	reset := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			fmt.Fprint(w, `{"cloudaicompanionProject":"proj","paidTier":{"id":"pro"}}`)
			return
		}
		deadline := reset
		if r.Header.Get("Authorization") == "Bearer B" {
			deadline = reset.Add(time.Hour)
		}
		fmt.Fprintf(w, `{"models":{"%s":{"quotaInfo":{"remainingFraction":0.8,"resetTime":%q}}}}`, window, deadline.Format(time.RFC3339))
	}))
	defer srv.Close()
	useAntigravityQuotaServer(t, srv)
	for _, when := range []string{"unchanged", "between ticks", "during dispatch"} {
		t.Run(when, func(t *testing.T) {
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			defer PruneReactiveObservations(nil)
			addOAuthConn(t, repo, "A", "antigravity", "A")
			addOAuthConn(t, repo, "B", "antigravity", "B")
			if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"A"}`); err != nil {
				t.Fatal(err)
			}
			switchSource := func() {
				if err := repo.UpdateProviderConnection("acp", "acp", nil, true, `{"providerSpecificData":{"sourceConnection":"B"}}`); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := schedule.MergeConfig(nil, map[string]any{"rules": map[string]any{"acp": []schedule.Rule{{ID: "r", WindowKey: window, Model: window}}}})
			if err != nil {
				t.Fatal(err)
			}
			reads, calls := 0, 0
			s := schedule.NewSettingsScheduler(func() (map[string]any, error) {
				reads++
				if when == "during dispatch" && reads == 3 {
					switchSource()
				}
				return map[string]any{schedule.SettingsKey("agy-acp"): raw}, nil
			}, h)
			s.Ping = func(context.Context, string, string) error { calls++; return nil }
			now := reset.Add(-time.Minute)
			s.Now = func() time.Time { return now }
			s.Reactive = &DashboardReactiveDeps{chatH: h, now: s.Now}
			if errs := s.Tick(t.Context()); len(errs) != 0 || calls != 0 {
				t.Fatalf("first tick: %v calls=%d", errs, calls)
			}
			if when == "between ticks" {
				switchSource()
			}
			now = reset
			errs := s.Tick(t.Context())
			if when == "unchanged" {
				if calls != 1 || len(errs) != 0 {
					t.Fatalf("unchanged source: %v calls=%d", errs, calls)
				}
			} else if calls != 0 || when == "during dispatch" && reads != 3 {
				t.Fatalf("changed source: %v calls=%d reads=%d", errs, calls, reads)
			}
		})
	}
}

func TestACPUsageInlineEditDuringOAuth(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	data := `{"accessToken":"old","refreshToken":"inline-dashboard","expiresAt":"2000-01-01T00:00:00Z"}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
		t.Fatal(err)
	}
	const edit = `{"sourceConnection":"B"}`
	registerStubRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		if err := repo.UpdateProviderConnection("acp", "acp", nil, true, edit); err != nil {
			t.Fatal(err)
		}
		return &oauth.TokenResult{AccessToken: "new", RefreshToken: "rotated", ExpiresIn: 3600}, nil
	})
	conn, err := repo.GetProviderConnectionByID("acp")
	if err != nil || conn == nil {
		t.Fatal(err)
	}
	creds, err := latestStoredCredentials(conn)
	if err != nil {
		t.Fatal(err)
	}
	out := (&DashboardHandler{Repo: repo, ChatH: h}).runUsageRefresh(t.Context(), conn, creds)
	latest, err := repo.GetProviderConnectionByID("acp")
	if err != nil || latest == nil || latest.Data != edit || out.refreshed || out.err == nil {
		t.Errorf("stale dashboard refresh accepted or operator edit lost: %+v", out)
	}
	// A rejected write must not leave the rotated inline token usable by the quota RPC.
	fastQuotaGate(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("dashboard used stale inline token after binding change")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	useAntigravityQuotaServer(t, srv)
	if err := repo.UpdateProviderConnection("acp", "acp", nil, true, data); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	setupTestRouter(repo).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
	latest, err = repo.GetProviderConnectionByID("acp")
	if rec.Code != http.StatusOK || err != nil || latest == nil || latest.Data != edit {
		t.Fatalf("dashboard status=%d, reference not preserved: %v", rec.Code, err)
	}
}

func TestACPQuotaUsesFreshSourceEgress(t *testing.T) {
	fastQuotaGate(t)
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	var leaked, proxied atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1); w.WriteHeader(http.StatusForbidden) }))
	defer direct.Close()
	useAntigravityQuotaServer(t, direct)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer source" {
			t.Error("wrong quota account")
		}
		proxied.Add(1)
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			fmt.Fprint(w, `{"cloudaicompanionProject":"proj","paidTier":{"id":"pro"}}`)
			return
		}
		fmt.Fprint(w, antigravityHydrogenModelsBody)
	}))
	defer proxy.Close()
	if _, err := repo.RawDB().Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	pool, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "source", ProxyURL: proxy.URL, Type: "http", StrictProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"A"}`); err != nil {
		t.Fatal(err)
	}
	addOAuthConn(t, repo, "A", "antigravity", "source")
	for _, id := range []string{"absent", pool["id"].(string)} {
		data := `{"accessToken":"source","providerSpecificData":{"proxyPoolId":"` + id + `"}}`
		if err := repo.UpdateConnectionData(t.Context(), "A", data); err != nil {
			t.Fatal(err)
		}
		read := NewDashboardReactiveDeps(h).readAccount(t.Context(), "agy-acp", "acp", time.Now())
		if leaked.Load() != 0 {
			t.Error("sent source quota request through ACP client")
		}
		if id == "absent" {
			if read.err == nil || proxied.Load() != 0 {
				t.Error("missing source pool did not fail closed")
			}
		} else if read.err != nil || proxied.Load() == 0 || len(read.quotas) == 0 {
			t.Errorf("source pool not used: %v", read.err)
		}
	}
}

func TestACPDispatchBindingChangeInvalidatesObservation(t *testing.T) {
	fastQuotaGate(t)
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	defer PruneReactiveObservations(nil)
	const window = "gemini-4-hydrogen-high"
	now := time.Now().UTC().Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			fmt.Fprint(w, `{"cloudaicompanionProject":"proj","paidTier":{"id":"pro"}}`)
			return
		}
		fmt.Fprintf(w, `{"models":{"%s":{"quotaInfo":{"remainingFraction":0.8,"resetTime":%q}}}}`, window, now.Add(time.Hour).Format(time.RFC3339))
	}))
	defer srv.Close()
	useAntigravityQuotaServer(t, srv)
	addOAuthConn(t, repo, "A", "antigravity", "source")
	addOAuthConn(t, repo, "B", "antigravity", "other")
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"A"}`); err != nil {
		t.Fatal(err)
	}
	registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		if err := repo.UpdateProviderConnection("acp", "acp", nil, true, `{"sourceConnection":"B"}`); err != nil {
			t.Fatal(err)
		}
		return &oauth.TokenResult{AccessToken: "rotated", RefreshToken: "next", ExpiresIn: 3600}, nil
	})
	d := &DashboardReactiveDeps{chatH: h, now: func() time.Time { return now }}
	cfg := schedule.Config{Current: schedule.Rule{WindowKey: window, ID: "r"}}
	key := "agy-acp:" + cfg.ReactiveID("acp")
	d.storeObservation(key, reactiveObservation{targetID: "A", resetAt: now.Format(time.RFC3339)})
	state, did, err := d.ReactiveTick(t.Context(), "agy-acp", "acp", cfg, schedule.ReactiveState{}, func(ctx context.Context, provider, id string) error {
		if err := repo.UpdateConnectionData(ctx, "A", `{"accessToken":"old","refreshToken":"a-dispatch","expiresAt":"2000-01-01T00:00:00Z"}`); err != nil {
			t.Fatal(err)
		}
		return h.PingConnection(ctx, provider, "gemini-2.5-flash", id, []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`))
	})
	reactiveObsMu.RLock()
	cached := reactiveObs[key]
	reactiveObsMu.RUnlock()
	if !errors.Is(err, schedule.ErrPingTargetChanged) || did || state.FailedAt != "" || cached.resetAt != "" {
		t.Fatalf("binding change misclassified: %v, state=%+v cache=%+v", err, state, cached)
	}
}

func TestACPAutoPingSettingsSurviveDBReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.sqlite")
	key := schedule.SettingsKey("agy-acp")
	rows := []schedule.Rule{
		{ID: "first", Model: "gemini-2.5-flash", Schedule: &schedule.Schedule{Enabled: true, Anchor: "12:00", Timezone: "UTC", WindowHours: 5, SlotsPerDay: 3}},
		{ID: "second", Model: "gemini-2.5-pro", Schedule: &schedule.Schedule{Enabled: true, Anchor: "13:00", Timezone: "UTC", WindowHours: 4, SlotsPerDay: 2}},
	}
	raw, err := schedule.MergeConfig(nil, map[string]any{"rules": map[string]any{"acp": rows}})
	if err != nil {
		t.Fatal(err)
	}
	for boot := range 2 {
		store, err := db.OpenDatabase(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.EnsureCoreSchema(store); err != nil {
			t.Fatal(err)
		}
		repo := db.NewRepo(store)
		if boot == 0 {
			if err := repo.UpdateSettingsRaw(map[string]any{key: raw}); err != nil {
				t.Fatal(err)
			}
		}
		calls := 0
		s := schedule.NewSettingsScheduler(repo.GetSettingsRaw, nil)
		s.Now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
		s.Ping = func(_ context.Context, p, id string) error {
			if p != "agy-acp" || id != "acp" {
				t.Fatal(p, id)
			}
			calls++
			return nil
		}
		for range 2 {
			if errs := s.Tick(t.Context()); len(errs) != 0 {
				t.Fatal(errs)
			}
		}
		got := s.Source("agy-acp").Rules["acp"]
		if calls != 1 || len(got) != 2 || got[0].Model != rows[0].Model || got[1].Model != rows[1].Model || *got[1].Schedule != *rows[1].Schedule {
			t.Fatalf("boot %d: calls=%d rules=%+v", boot, calls, got)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestACPManualUsageUsesStrictSourceEgress(t *testing.T) {
	fastQuotaGate(t)
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	var leaked, oauthCalls, oauthProxied, quotaProxied atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer direct.Close()
	useAntigravityQuotaServer(t, direct)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth-probe" {
			oauthProxied.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-source" {
			t.Errorf("wrong quota Authorization %q", r.Header.Get("Authorization"))
		}
		quotaProxied.Add(1)
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			fmt.Fprint(w, `{"cloudaicompanionProject":"proj","paidTier":{"id":"pro"}}`)
			return
		}
		fmt.Fprint(w, antigravityHydrogenModelsBody)
	}))
	defer proxy.Close()
	registerStubRefresher(t, "antigravity", func(ctx context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
		oauthCalls.Add(1)
		if p.Client == nil {
			t.Error("OAuth refresh received nil client")
			return nil, errors.New("nil client")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, direct.URL+"/oauth-probe", nil)
		if err != nil {
			return nil, err
		}
		resp, err := p.Client.Do(req)
		if err != nil {
			return nil, err
		}
		resp.Body.Close()
		return &oauth.TokenResult{AccessToken: "fresh-source", RefreshToken: "rt-2", ExpiresIn: 3600}, nil
	})
	if _, err := repo.RawDB().Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	pool, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "source", ProxyURL: proxy.URL, Type: "http", StrictProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"A"}`); err != nil {
		t.Fatal(err)
	}
	addOAuthConn(t, repo, "A", "antigravity", "old-source")

	dash := NewDashboardHandler(repo)
	dash.ChatH = h
	router := setupTestRouterWith(repo, dash)

	// 1. Missing source proxy pool must fail closed: no OAuth and no direct quota read.
	if err := repo.UpdateConnectionData(t.Context(), "A", `{"accessToken":"old-source","refreshToken":"rt-1","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"absent"}}`); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
	if leaked.Load() != 0 || oauthCalls.Load() != 0 || quotaProxied.Load() != 0 || hasQuotaRow(rec.Body.String(), "gemini-4-hydrogen-high") {
		t.Fatalf("missing source pool leaked or bypassed egress: leaked=%d oauth=%d proxied=%d body=%s",
			leaked.Load(), oauthCalls.Load(), quotaProxied.Load(), rec.Body.String())
	}

	// 2. Valid strict source pool must route both OAuth refresh and quota RPCs through source proxy.
	if err := repo.UpdateConnectionData(t.Context(), "A", `{"accessToken":"old-source","refreshToken":"rt-1","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"`+pool["id"].(string)+`"}}`); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
	if leaked.Load() != 0 {
		t.Fatalf("manual GET leaked %d request(s) to direct egress", leaked.Load())
	}
	if oauthCalls.Load() != 1 || oauthProxied.Load() != 1 {
		t.Fatalf("OAuth refresh did not use source proxy: calls=%d proxied=%d", oauthCalls.Load(), oauthProxied.Load())
	}
	if rec.Code != http.StatusOK || quotaProxied.Load() == 0 || !hasQuotaRow(rec.Body.String(), "gemini-4-hydrogen-high") {
		t.Fatalf("manual GET did not read quota via source proxy: status=%d proxied=%d body=%s", rec.Code, quotaProxied.Load(), rec.Body.String())
	}

	// 3. Handler without ChatH egress resolver must fail closed instead of falling back to default client.
	rec = httptest.NewRecorder()
	setupTestRouter(repo).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
	if leaked.Load() != 0 || hasQuotaRow(rec.Body.String(), "gemini-4-hydrogen-high") {
		t.Fatalf("handler without ChatH fell back to default egress: leaked=%d body=%s", leaked.Load(), rec.Body.String())
	}
}

func TestACPUsageStaleLockWaiterNeverLosesRotatedGrant(t *testing.T) {
	t.Run("skips stale exchange when lock holder already refreshed", func(t *testing.T) {
		h, repo, cleanup := newReactiveAdapterEnv(t)
		defer cleanup()
		const initial = `{"accessToken":"tok-1","refreshToken":"rt-1","expiresAt":"2000-01-01T00:00:00Z"}`
		const rotated = `{"accessToken":"tok-2","refreshToken":"rt-2","expiresAt":"2099-01-01T00:00:00Z"}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp-fresh", "agy-acp", "oauth", "acp", nil, initial); err != nil {
			t.Fatal(err)
		}
		staleConn, err := repo.GetProviderConnectionByID("acp-fresh")
		if err != nil || staleConn == nil {
			t.Fatal(err)
		}
		staleCreds, err := latestStoredCredentials(staleConn)
		if err != nil {
			t.Fatal(err)
		}
		var oauthCalls atomic.Int32
		registerStubRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			oauthCalls.Add(1)
			return &oauth.TokenResult{AccessToken: "tok-3", RefreshToken: "rt-3", ExpiresIn: 3600}, nil
		})

		// Simulate a concurrent lock holder rotating the grant while the stale waiter blocks on slot.Mu.
		locked := make(chan struct{})
		release := make(chan struct{})
		lockDone := make(chan struct{})
		go func() {
			defer close(lockDone)
			_ = oauth.WithRefreshLock("acp-fresh", func() error {
				close(locked)
				<-release
				return repo.UpdateConnectionData(t.Context(), "acp-fresh", rotated)
			})
		}()
		<-locked
		outCh := make(chan usageRefreshOutcome, 1)
		go func() {
			outCh <- (&DashboardHandler{Repo: repo, ChatH: h}).runUsageRefresh(t.Context(), staleConn, staleCreds)
		}()
		time.Sleep(15 * time.Millisecond)
		close(release)
		<-lockDone
		out := <-outCh

		if out.err != nil || !out.refreshed {
			t.Fatalf("stale waiter outcome = %+v, want refreshed without error", out)
		}
		if oauthCalls.Load() != 0 {
			t.Fatalf("stale waiter spent rotated grant unnecessarily: oauthCalls=%d", oauthCalls.Load())
		}
		if got := staleCreds.accessToken(); got != "tok-2" {
			t.Fatalf("caller accessToken = %q, want tok-2", got)
		}
		stored := readConnectionData(t, repo, "acp-fresh")
		if stored["accessToken"] != "tok-2" || stored["refreshToken"] != "rt-2" {
			t.Fatalf("DB lost rotated grant: %v", stored)
		}
	})

	t.Run("exchanges and CASes against current snapshot when still expired", func(t *testing.T) {
		h, repo, cleanup := newReactiveAdapterEnv(t)
		defer cleanup()
		const initial = `{"accessToken":"tok-1","refreshToken":"rt-1","expiresAt":"2000-01-01T00:00:00Z"}`
		const rotatedExpired = `{"accessToken":"tok-2","refreshToken":"rt-2","expiresAt":"2000-01-01T00:00:00Z","note":"keep"}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp-reexpire", "agy-acp", "oauth", "acp", nil, initial); err != nil {
			t.Fatal(err)
		}
		staleConn, err := repo.GetProviderConnectionByID("acp-reexpire")
		if err != nil || staleConn == nil {
			t.Fatal(err)
		}
		staleCreds, err := latestStoredCredentials(staleConn)
		if err != nil {
			t.Fatal(err)
		}
		var spent string
		registerStubRefresher(t, "agy-acp", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			spent = p.RefreshToken
			return &oauth.TokenResult{AccessToken: "tok-3", RefreshToken: "rt-3", ExpiresIn: 3600}, nil
		})
		if err := repo.UpdateConnectionData(t.Context(), "acp-reexpire", rotatedExpired); err != nil {
			t.Fatal(err)
		}

		out := (&DashboardHandler{Repo: repo, ChatH: h}).runUsageRefresh(t.Context(), staleConn, staleCreds)
		if out.err != nil || !out.refreshed {
			t.Fatalf("stale waiter CAS lost rotated grant: outcome=%+v", out)
		}
		if spent != "rt-2" {
			t.Fatalf("refresh spent %q, want current rt-2", spent)
		}
		if got := staleCreds.accessToken(); got != "tok-3" {
			t.Fatalf("caller accessToken = %q, want tok-3", got)
		}
		stored := readConnectionData(t, repo, "acp-reexpire")
		if stored["accessToken"] != "tok-3" || stored["refreshToken"] != "rt-3" || stored["note"] != "keep" {
			t.Fatalf("DB lost rotated grant or concurrent field: %v", stored)
		}
	})
}

func TestACPSourceRefreshPreservesConcurrentEdit(t *testing.T) {
	for _, mode := range []string{"manual", "reactive"} {
		t.Run(mode, func(t *testing.T) {
			oauth.ResetRefreshCache()
			t.Cleanup(oauth.ResetRefreshCache)
			fastQuotaGate(t)
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			var quotaCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				quotaCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer srv.Close()
			useAntigravityQuotaServer(t, srv)

			const initial = `{"accessToken":"old","refreshToken":"rt-1","expiresAt":"2000-01-01T00:00:00Z"}`
			const edit = `{"accessToken":"edited","refreshToken":"rt-new","expiresAt":"2099-01-01T00:00:00Z","note":"keep"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, initial); err != nil {
				t.Fatal(err)
			}
			if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"providerSpecificData":{"sourceConnection":"src"}}`); err != nil {
				t.Fatal(err)
			}
			registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				if err := repo.UpdateProviderConnection("src", "src", nil, true, edit); err != nil {
					t.Fatal(err)
				}
				return &oauth.TokenResult{AccessToken: "rotated", RefreshToken: "rt-rotated", ExpiresIn: 3600}, nil
			})

			if mode == "manual" {
				dash := NewDashboardHandler(repo)
				dash.ChatH = h
				rec := httptest.NewRecorder()
				setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
			} else {
				read := NewDashboardReactiveDeps(h).readAccount(t.Context(), "agy-acp", "acp", time.Now())
				if read.err == nil {
					t.Fatalf("reactive read accepted stale CAS write: %+v", read)
				}
			}
			latest, err := repo.GetProviderConnectionByID("src")
			if err != nil || latest == nil || latest.Data != edit {
				t.Fatalf("concurrent edit on source lost: got=%q want=%q err=%v", latest.Data, edit, err)
			}
			if quotaCalls.Load() != 0 {
				t.Fatalf("quota API called with stale/uncommitted credentials: calls=%d", quotaCalls.Load())
			}
		})
	}
}

func TestACPInvalidGrantParkingUsesSnapshotCAS(t *testing.T) {
	t.Cleanup(oauth.ResetRefreshCache)
	deadErr := &providers.OAuthRefreshError{Status: http.StatusBadRequest, Body: `{"error":"invalid_grant"}`}

	t.Run("inline agy-acp rebound during invalid_grant is not parked", func(t *testing.T) {
		h, repo, cleanup := newReactiveAdapterEnv(t)
		defer cleanup()
		const initial = `{"accessToken":"old","refreshToken":"rt-dead","expiresAt":"2000-01-01T00:00:00Z"}`
		const rebound = `{"providerSpecificData":{"sourceConnection":"B"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, initial); err != nil {
			t.Fatal(err)
		}
		registerStubRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			if err := repo.UpdateProviderConnection("acp", "acp", nil, true, rebound); err != nil {
				t.Fatal(err)
			}
			return nil, deadErr
		})
		conn, err := repo.GetProviderConnectionByID("acp")
		if err != nil || conn == nil {
			t.Fatal(err)
		}
		creds, err := latestStoredCredentials(conn)
		if err != nil {
			t.Fatal(err)
		}
		out := (&DashboardHandler{Repo: repo, ChatH: h}).runUsageRefresh(t.Context(), conn, creds)
		if out.err == nil {
			t.Fatalf("expected refresh error, got %+v", out)
		}
		latest, err := repo.GetProviderConnectionByID("acp")
		if err != nil || latest == nil {
			t.Fatal(err)
		}
		if latest.Data != rebound || db.ConnectionRequiresReauth(latest.Data) {
			t.Fatalf("rebound inline account was parked or overwritten: %s", latest.Data)
		}
	})

	t.Run("referenced antigravity source reconnected during invalid_grant is not parked", func(t *testing.T) {
		fastQuotaGate(t)
		h, repo, cleanup := newReactiveAdapterEnv(t)
		defer cleanup()
		var quotaCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			quotaCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()
		useAntigravityQuotaServer(t, srv)
		const initial = `{"accessToken":"old","refreshToken":"rt-dead","expiresAt":"2000-01-01T00:00:00Z"}`
		const reconnected = `{"accessToken":"good","refreshToken":"rt-good","expiresAt":"2099-01-01T00:00:00Z"}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, initial); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"providerSpecificData":{"sourceConnection":"src"}}`); err != nil {
			t.Fatal(err)
		}
		registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			if err := repo.UpdateProviderConnection("src", "src", nil, true, reconnected); err != nil {
				t.Fatal(err)
			}
			return nil, deadErr
		})
		dash := NewDashboardHandler(repo)
		dash.ChatH = h
		rec := httptest.NewRecorder()
		setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
		latest, err := repo.GetProviderConnectionByID("src")
		if err != nil || latest == nil {
			t.Fatal(err)
		}
		if latest.Data != reconnected || db.ConnectionRequiresReauth(latest.Data) {
			t.Fatalf("reconnected source account was parked or overwritten: %s", latest.Data)
		}
		if quotaCalls.Load() != 0 {
			t.Fatalf("quota API called with stale credentials after source changed: calls=%d", quotaCalls.Load())
		}
	})

	t.Run("unchanged row is still parked on invalid_grant", func(t *testing.T) {
		h, repo, cleanup := newReactiveAdapterEnv(t)
		defer cleanup()
		const initial = `{"accessToken":"old","refreshToken":"rt-dead","expiresAt":"2000-01-01T00:00:00Z"}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src-unchanged", "antigravity", "oauth", "src", nil, initial); err != nil {
			t.Fatal(err)
		}
		registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			return nil, deadErr
		})
		conn, err := repo.GetProviderConnectionByID("src-unchanged")
		if err != nil || conn == nil {
			t.Fatal(err)
		}
		creds, err := latestStoredCredentials(conn)
		if err != nil {
			t.Fatal(err)
		}
		out := (&DashboardHandler{Repo: repo, ChatH: h}).runUsageRefresh(t.Context(), conn, creds)
		if out.err == nil {
			t.Fatalf("expected refresh error, got %+v", out)
		}
		latest, err := repo.GetProviderConnectionByID("src-unchanged")
		if err != nil || latest == nil {
			t.Fatal(err)
		}
		if !db.ConnectionRequiresReauth(latest.Data) {
			t.Fatalf("unchanged dead grant was not parked: %s", latest.Data)
		}
	})
}

func TestACPStaleSourceProxyNeverUsedForNewCredentials(t *testing.T) {
	t.Cleanup(oauth.ResetRefreshCache)

	newPoolEnv := func(t *testing.T) (*DashboardHandler, *db.Repo, func(), string, string, *atomic.Int32, *atomic.Int32, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		oauth.ResetRefreshCache()
		t.Cleanup(oauth.ResetRefreshCache)
		fastQuotaGate(t)
		h, repo, cleanup := newReactiveAdapterEnv(t)
		var directHits, oldProxyHits, newProxyOAuthHits, newProxyQuotaHits atomic.Int32
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			directHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(direct.Close)
		useAntigravityQuotaServer(t, direct)

		oldProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			oldProxyHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(oldProxy.Close)

		newProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/oauth/token" {
				newProxyOAuthHits.Add(1)
				fmt.Fprint(w, `{"ok":true}`)
				return
			}
			newProxyQuotaHits.Add(1)
			if r.URL.Path == "/v1internal:loadCodeAssist" {
				fmt.Fprint(w, `{"cloudaicompanionProject":"proj","paidTier":{"id":"pro"}}`)
				return
			}
			fmt.Fprint(w, antigravityHydrogenModelsBody)
		}))
		t.Cleanup(newProxy.Close)

		if _, err := repo.RawDB().Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		poolOld, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "old", ProxyURL: oldProxy.URL, Type: "http", StrictProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		poolNew, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "new", ProxyURL: newProxy.URL, Type: "http", StrictProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		dash := NewDashboardHandler(repo)
		dash.ChatH = h
		return dash, repo, cleanup, poolOld["id"].(string), poolNew["id"].(string), &directHits, &oldProxyHits, &newProxyOAuthHits, &newProxyQuotaHits
	}

	t.Run("manual GET uses fresh source proxy for OAuth and quota after lock wait", func(t *testing.T) {
		dash, repo, cleanup, poolOldID, poolNewID, directHits, oldProxyHits, newProxyOAuthHits, newProxyQuotaHits := newPoolEnv(t)
		defer cleanup()

		oldSrc := `{"accessToken":"tok-old","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolOldID + `"}}`
		newSrc := `{"accessToken":"tok-new-exp","refreshToken":"rt-new","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolNewID + `"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src-swap", "antigravity", "oauth", "src", nil, oldSrc); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp-swap", "agy-acp", "oauth", "acp", nil, `{"providerSpecificData":{"sourceConnection":"src-swap"}}`); err != nil {
			t.Fatal(err)
		}
		var spent string
		registerStubRefresher(t, "antigravity", func(ctx context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			spent = p.RefreshToken
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, antigravityDashboardBaseURL+"/oauth/token", nil)
			if err != nil {
				return nil, err
			}
			resp, err := p.Client.Do(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("oauth proxy status %d", resp.StatusCode)
			}
			return &oauth.TokenResult{AccessToken: "tok-fresh", RefreshToken: "rt-fresh", ExpiresIn: 3600}, nil
		})

		locked := make(chan struct{})
		release := make(chan struct{})
		lockDone := make(chan struct{})
		go func() {
			defer close(lockDone)
			_ = oauth.WithRefreshLock("src-swap", func() error {
				close(locked)
				<-release
				return repo.UpdateConnectionData(t.Context(), "src-swap", newSrc)
			})
		}()
		<-locked
		rec := httptest.NewRecorder()
		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp-swap", nil))
		}()
		time.Sleep(25 * time.Millisecond)
		close(release)
		<-lockDone
		<-reqDone

		if oldProxyHits.Load() != 0 || directHits.Load() != 0 {
			t.Fatalf("new credentials leaked to stale proxy or direct: oldProxy=%d direct=%d", oldProxyHits.Load(), directHits.Load())
		}
		if spent != "rt-new" || newProxyOAuthHits.Load() != 1 || newProxyQuotaHits.Load() == 0 {
			t.Fatalf("expected fresh proxy for OAuth+quota: spent=%q oauth=%d quota=%d body=%s", spent, newProxyOAuthHits.Load(), newProxyQuotaHits.Load(), rec.Body.String())
		}
	})

	t.Run("manual GET uses fresh source proxy for quota when lock holder already refreshed", func(t *testing.T) {
		dash, repo, cleanup, poolOldID, poolNewID, directHits, oldProxyHits, _, newProxyQuotaHits := newPoolEnv(t)
		defer cleanup()

		oldSrc := `{"accessToken":"tok-old","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolOldID + `"}}`
		newFreshSrc := `{"accessToken":"tok-fresh","refreshToken":"rt-fresh","expiresAt":"2099-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolNewID + `"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src-fresh-swap", "antigravity", "oauth", "src", nil, oldSrc); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp-fresh-swap", "agy-acp", "oauth", "acp", nil, `{"providerSpecificData":{"sourceConnection":"src-fresh-swap"}}`); err != nil {
			t.Fatal(err)
		}
		var oauthCalls atomic.Int32
		registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			oauthCalls.Add(1)
			return nil, errors.New("should not call oauth")
		})

		locked := make(chan struct{})
		release := make(chan struct{})
		lockDone := make(chan struct{})
		go func() {
			defer close(lockDone)
			_ = oauth.WithRefreshLock("src-fresh-swap", func() error {
				close(locked)
				<-release
				return repo.UpdateConnectionData(t.Context(), "src-fresh-swap", newFreshSrc)
			})
		}()
		<-locked
		rec := httptest.NewRecorder()
		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp-fresh-swap", nil))
		}()
		time.Sleep(25 * time.Millisecond)
		close(release)
		<-lockDone
		<-reqDone

		if oauthCalls.Load() != 0 || oldProxyHits.Load() != 0 || directHits.Load() != 0 || newProxyQuotaHits.Load() == 0 {
			t.Fatalf("stale proxy used for already-fresh creds: oauth=%d oldProxy=%d direct=%d newQuota=%d body=%s",
				oauthCalls.Load(), oldProxyHits.Load(), directHits.Load(), newProxyQuotaHits.Load(), rec.Body.String())
		}
	})

	t.Run("reactive read uses fresh source proxy for OAuth and quota after lock wait", func(t *testing.T) {
		dash, repo, cleanup, poolOldID, poolNewID, directHits, oldProxyHits, newProxyOAuthHits, newProxyQuotaHits := newPoolEnv(t)
		defer cleanup()

		oldSrc := `{"accessToken":"tok-old","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolOldID + `"}}`
		newSrc := `{"accessToken":"tok-new-exp","refreshToken":"rt-new","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolNewID + `"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src-react-swap", "antigravity", "oauth", "src", nil, oldSrc); err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateProviderConnectionFull(t.Context(), "acp-react-swap", "agy-acp", "oauth", "acp", nil, `{"providerSpecificData":{"sourceConnection":"src-react-swap"}}`); err != nil {
			t.Fatal(err)
		}
		var spent string
		registerStubRefresher(t, "antigravity", func(ctx context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			spent = p.RefreshToken
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, antigravityDashboardBaseURL+"/oauth/token", nil)
			if err != nil {
				return nil, err
			}
			resp, err := p.Client.Do(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("oauth proxy status %d", resp.StatusCode)
			}
			return &oauth.TokenResult{AccessToken: "tok-fresh", RefreshToken: "rt-fresh", ExpiresIn: 3600}, nil
		})

		locked := make(chan struct{})
		release := make(chan struct{})
		lockDone := make(chan struct{})
		go func() {
			defer close(lockDone)
			_ = oauth.WithRefreshLock("src-react-swap", func() error {
				close(locked)
				<-release
				return repo.UpdateConnectionData(t.Context(), "src-react-swap", newSrc)
			})
		}()
		<-locked
		readCh := make(chan reactiveRead, 1)
		go func() {
			readCh <- NewDashboardReactiveDeps(dash.ChatH).readAccount(t.Context(), "agy-acp", "acp-react-swap", time.Now())
		}()
		time.Sleep(25 * time.Millisecond)
		close(release)
		<-lockDone
		read := <-readCh

		if read.err != nil || oldProxyHits.Load() != 0 || directHits.Load() != 0 {
			t.Fatalf("reactive read leaked to stale proxy or failed: oldProxy=%d direct=%d err=%v", oldProxyHits.Load(), directHits.Load(), read.err)
		}
		if spent != "rt-new" || newProxyOAuthHits.Load() != 1 || newProxyQuotaHits.Load() == 0 {
			t.Fatalf("expected fresh proxy for reactive OAuth+quota: spent=%q oauth=%d quota=%d", spent, newProxyOAuthHits.Load(), newProxyQuotaHits.Load())
		}
	})
}
