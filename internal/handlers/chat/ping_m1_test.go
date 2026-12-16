package chat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/proxy"
	"9router/proxy/internal/proxy/oauth"
)

// TestPingDoesNotRedirectToAnotherAccount pins the M1 contract: a ping pinned
// to a disabled connection must not be answered by a different account.
//
// A probe bypasses cooldown, model locks and the quota cache, but "disabled"
// is the operator's decision about the account, not a temporary condition. The
// pin was dropped anyway and the strategy picked the other connection, so a
// ping for the disabled account started the window of a healthy one and left
// the disabled account's window exactly as closed as it was.
func TestPingDoesNotRedirectToAnotherAccount(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	if _, err := database.Exec(`DELETE FROM providerConnections WHERE id IN ('conn-1', 'conn-2')`); err != nil {
		t.Fatalf("clear seeded connections: %v", err)
	}

	var healthyHits atomic.Int32
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer healthy.Close()

	var disabledHits atomic.Int32
	disabled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		disabledHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-2","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer disabled.Close()

	seedConnDB(t, database, "deepseek", "conn-healthy", "sk-1", healthy.URL)
	seedConnDB(t, database, "deepseek", "conn-disabled", "sk-2", disabled.URL)
	if _, err := database.Exec(`UPDATE providerConnections SET isActive = 0 WHERE id = 'conn-disabled'`); err != nil {
		t.Fatalf("disable connection: %v", err)
	}

	h := NewChatHandler(db.NewRepo(database))
	body := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`)

	err := h.PingConnection(handlerutil.WithProbeContext(context.Background()), "deepseek", "deepseek-chat", "conn-disabled", body)
	if err == nil {
		t.Fatal("PingConnection routed a disabled connection and reported success")
	}
	if got := healthyHits.Load(); got != 0 {
		t.Errorf("healthy connection was pinged %d times, want 0 (the pin must not be redirected)", got)
	}
	if got := disabledHits.Load(); got != 0 {
		t.Errorf("disabled connection was pinged %d times, want 0", got)
	}
}

// TestPingStaysOnThePinnedActiveConnection is the other half: an active pinned
// connection is still used, so the rule above does not turn the ping into a
// no-op.
func TestPingStaysOnThePinnedActiveConnection(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	if _, err := database.Exec(`DELETE FROM providerConnections WHERE id IN ('conn-1', 'conn-2')`); err != nil {
		t.Fatalf("clear seeded connections: %v", err)
	}

	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer other.Close()

	var pinnedHits atomic.Int32
	pinned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pinnedHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp-2","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer pinned.Close()

	seedConnDB(t, database, "deepseek", "conn-other", "sk-1", other.URL)
	seedConnDB(t, database, "deepseek", "conn-pinned", "sk-2", pinned.URL)

	h := NewChatHandler(db.NewRepo(database))
	body := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`)

	if err := h.PingConnection(handlerutil.WithProbeContext(context.Background()), "deepseek", "deepseek-chat", "conn-pinned", body); err != nil {
		t.Fatalf("PingConnection on the pinned connection: %v", err)
	}
	if got := pinnedHits.Load(); got != 1 {
		t.Errorf("pinned connection hit %d times, want 1", got)
	}
	if got := otherHits.Load(); got != 0 {
		t.Errorf("other connection hit %d times, want 0", got)
	}
}

// A parked dead-grant account must stay ineligible even under a probe: the
// upstream answer is already known (401 invalid access token), and the probe
// bypass exists to test live reachability, not to re-spend a dead grant.
func TestPingDoesNotBypassParkedDeadGrant(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()

	if _, err := database.Exec(`DELETE FROM providerConnections WHERE id IN ('conn-1', 'conn-2')`); err != nil {
		t.Fatalf("clear seeded connections: %v", err)
	}
	var hits atomic.Int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, `{"error":"invalid access token"}`, http.StatusUnauthorized)
	}))
	defer dead.Close()

	seedConnDB(t, database, "deepseek", "conn-dead", "sk-dead", dead.URL)
	parkedData := `{"apiKey":"sk-dead","baseUrl":"` + dead.URL + `","oauthLockedUntil":"2099-01-01T00:00:00Z","testStatus":"reauth_required"}`
	if _, err := database.Exec(`UPDATE providerConnections SET data = ? WHERE id = 'conn-dead'`, parkedData); err != nil {
		t.Fatalf("park connection: %v", err)
	}

	h := NewChatHandler(db.NewRepo(database))
	body := []byte(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`)
	if err := h.PingConnection(handlerutil.WithProbeContext(context.Background()), "deepseek", "deepseek-chat", "conn-dead", body); err == nil {
		t.Fatal("PingConnection must refuse a parked dead-grant account")
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("parked connection hit %d times, want 0", got)
	}
}

func TestPingNeverReplaysDispatchedChat(t *testing.T) {
	for _, tc := range []struct {
		provider, model string
		status          int
	}{
		{"autoclaw", "zai_auto", http.StatusUnauthorized},
		{"deepseek", "deepseek-chat", http.StatusBadGateway},
		{"deepseek", "deepseek-chat", http.StatusServiceUnavailable},
		{"deepseek", "deepseek-chat", http.StatusGatewayTimeout},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			h := NewChatHandler(db.NewRepo(database))
			var hits, forced atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if hits.Add(1) == 1 {
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
			}))
			defer origin.Close()
			if tc.provider == "autoclaw" {
				data := `{"baseUrl":"` + origin.URL + `","apiKey":"grant|device|app","refreshToken":"grant","accessToken":"current","expiresAt":"2099-01-01T00:00:00Z"}`
				if err := h.Repo.CreateProviderConnectionFull(t.Context(), "pin", tc.provider, "oauth", "pin", nil, data); err != nil {
					t.Fatal(err)
				}
				registerMockOAuthRefresher(t, tc.provider, func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
					if p.Force {
						forced.Add(1)
					}
					return &oauth.TokenResult{AccessToken: "current", ExpiresIn: 3600}, nil
				})
			} else {
				seedConnDB(t, database, tc.provider, "pin", "sk", origin.URL)
			}
			body := []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`)
			err := h.PingConnection(t.Context(), tc.provider, tc.model, "pin", body)
			if err == nil || errors.Is(err, ErrPingNotSent) || hits.Load() != 1 || forced.Load() != 0 {
				t.Fatalf("chat requests=%d forced refreshes=%d err=%v", hits.Load(), forced.Load(), err)
			}
		})
	}
}

func TestPingRejectsModelIneligiblePin(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got.Model != "deepseek-chat" || got.MaxTokens != 1 || r.Header.Get("Authorization") != "Bearer sk-right" {
			t.Errorf("wrong upstream request model=%q max_tokens=%d err=%v", got.Model, got.MaxTokens, err)
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()
	for id, model := range map[string]string{"wrong": "other", "right": "deepseek-chat"} {
		seedConnDB(t, database, "deepseek", id, "sk-"+id, upstream.URL)
		if _, err := database.Exec(`UPDATE providerConnections SET data=json_set(data,'$.providerSpecificData.assignedModel',?) WHERE id=?`, model, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.Exec(`INSERT INTO settings (id,data) VALUES (1,'{"providerStrategies":{"deepseek":{"strictModelAssignment":true}}}') ON CONFLICT(id) DO UPDATE SET data=excluded.data`); err != nil {
		t.Fatal(err)
	}
	h := NewChatHandler(db.NewRepo(database))
	body := []byte(`{"model":"deepseek-chat","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	for _, provider := range []string{"deepseek", "claude"} {
		if err := h.PingConnection(t.Context(), provider, "deepseek-chat", "wrong", body); err == nil || hits.Load() != 0 {
			t.Fatalf("%s: pin redirected, hits=%d err=%v", provider, hits.Load(), err)
		}
	}
	if err := h.PingConnection(t.Context(), "deepseek", "deepseek-chat", "right", body); err != nil || hits.Load() != 1 {
		t.Fatalf("eligible pin: hits=%d err=%v", hits.Load(), err)
	}
}

// Pre-dispatch operational failures (broken/strict proxy or OAuth refresh
// errors) must NOT wrap ErrPingNotSent, so the scheduler cools the account down
// instead of retrying every minute. Local policy skips (disabled account) keep
// ErrPingNotSent.
func TestPingPreDispatchOperationalErrorsDoNotWrapErrPingNotSent(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	repo := db.NewRepo(database)
	h := NewChatHandler(repo)
	body := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)

	// 1. Disabled account -> local policy skip wraps ErrPingNotSent.
	seedConnDB(t, database, "deepseek", "disabled-skip", "sk-1", "http://127.0.0.1:1")
	if _, err := database.Exec(`UPDATE providerConnections SET isActive = 0 WHERE id = 'disabled-skip'`); err != nil {
		t.Fatal(err)
	}
	if err := h.PingConnection(t.Context(), "deepseek", "deepseek-chat", "disabled-skip", body); !errors.Is(err, ErrPingNotSent) {
		t.Errorf("disabled account err = %v, want ErrPingNotSent", err)
	}

	// 2. Broken proxy pool -> operational error, must NOT wrap ErrPingNotSent.
	if err := repo.CreateProviderConnectionFull(t.Context(), "bad-proxy", "claude", "oauth", "bad-proxy", nil,
		`{"accessToken":"tok","refreshToken":"rt","providerSpecificData":{"proxyPoolId":"missing-pool"}}`); err != nil {
		t.Fatal(err)
	}
	if err := h.PingConnection(t.Context(), "claude", "claude-haiku-4-5-20251001", "bad-proxy", body); err == nil || errors.Is(err, ErrPingNotSent) {
		t.Errorf("missing proxy pool err = %v, want operational error (not ErrPingNotSent)", err)
	}

	// 3. OAuth refresh failure (429/5xx/invalid_grant) -> operational error, must NOT wrap ErrPingNotSent.
	limited := errors.New("oauth refresh 429 rate limited")
	registerMockOAuthRefresher(t, "claude", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		return nil, limited
	})
	if err := repo.CreateProviderConnectionFull(t.Context(), "expired-oauth", "claude", "oauth", "expired-oauth", nil,
		`{"accessToken":"old","refreshToken":"rt","expiresAt":"2020-01-01T00:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	if err := h.PingConnection(t.Context(), "claude", "claude-haiku-4-5-20251001", "expired-oauth", body); !errors.Is(err, limited) || errors.Is(err, ErrPingNotSent) {
		t.Errorf("oauth refresh failure err = %v, want operational error (not ErrPingNotSent)", err)
	}
}

// ACP subprocess providers bound to an edge relay pool cannot route child
// processes through the relay header protocol and must fail closed instead of
// leaking direct/ambient egress. Auto-ping must also never walk proxy pools.
func TestPingBlocksACPRelayAndSkipsProxyPoolWalk(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	repo := db.NewRepo(database)
	relay, err := repo.InsertProxyPool(db.ProxyPoolData{
		Name:        "edge",
		ProxyURL:    "https://relay-deploy.vercel.app",
		Type:        "http",
		StrictProxy: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	relayID := relay["id"].(string)
	h := NewChatHandler(repo)

	for _, provider := range []string{"agy-acp", "opencode-acp"} {
		connID := provider + "-relay"
		data := `{"accessToken":"tok","providerSpecificData":{"proxyPoolId":"` + relayID + `"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), connID, provider, "oauth", connID, nil, data); err != nil {
			t.Fatal(err)
		}
		err := h.PingConnection(t.Context(), provider, "gemini-2.5-flash", connID, []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`))
		if !errors.Is(err, proxy.ErrStrictProxyRequired) {
			t.Errorf("%s relay ping err = %v, want ErrStrictProxyRequired", provider, err)
		}
		if errors.Is(err, ErrPingNotSent) {
			t.Errorf("%s relay ping must not wrap ErrPingNotSent", provider)
		}
	}

	// Verify walkPoolOnFreeTierRefusalWithExcluded refuses to walk on a ping writer.
	walker, closePool := newWalkRepo(t, "multi", []string{"http://127.0.0.1:1", "http://127.0.0.1:2"})
	defer closePool()
	firstErr := errors.New("connect refused")
	connData := &ConnectionData{ProxyPoolID: "multi", ResolvedProxyURL: "http://127.0.0.1:1"}
	got := walker.walkPoolOnFreeTierRefusalWithExcluded(forwardRequestParams{
		Ctx:      handlerutil.WithProbeContext(t.Context()),
		W:        &pingResponseWriter{},
		Provider: "opencode",
		Model:    "m1",
		ConnData: connData,
	}, "c1", "c1", "", nil, firstErr)
	if !errors.Is(got, firstErr) || connData.Provider != "" || connData.ResolvedProxyURL != "http://127.0.0.1:1" {
		t.Fatalf("ping walked proxy pool: err=%v resolved=%q", got, connData.ResolvedProxyURL)
	}
}
