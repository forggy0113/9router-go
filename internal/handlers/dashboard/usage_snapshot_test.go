package dashboard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlers/chat"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/oauth"
	"9router/proxy/internal/schedule"
)

func snapshotQuotaServers(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	fastQuotaGate(t)
	var direct, proxied atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(origin.Close)
	useAntigravityQuotaServer(t, origin)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		if r.Header.Get("Authorization") != "Bearer latest" {
			t.Error("quota request used stale token")
		}
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			fmt.Fprint(w, `{"cloudaicompanionProject":"proj","paidTier":{"id":"pro"}}`)
			return
		}
		fmt.Fprint(w, antigravityHydrogenModelsBody)
	}))
	t.Cleanup(proxy.Close)
	return proxy, &direct, &proxied
}

// Acquire evaluates Done when it waits for the next quota slot.
type quotaWaitContext struct {
	context.Context
	onWait func()
}

func (ctx quotaWaitContext) Done() <-chan struct{} {
	ctx.onWait()
	return ctx.Context.Done()
}

func TestUsageSnapshotAfterGate(t *testing.T) {
	proxy, direct, proxied := snapshotQuotaServers(t)
	for _, edit := range []string{"proxy", "disabled", "reference"} {
		t.Run(edit, func(t *testing.T) {
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			direct.Store(0)
			proxied.Store(0)
			if err := repo.CreateProviderConnectionFull(t.Context(), "acct", "agy-acp", "oauth", "acct", nil, `{"accessToken":"old"}`); err != nil {
				t.Fatal(err)
			}
			ctx, err := h.BindPingTarget(t.Context(), "agy-acp", "acct")
			if err != nil {
				t.Fatal(err)
			}
			data := `{"accessToken":"latest","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxy.URL + `"}}`
			if edit == "reference" {
				data = `{"sourceConnection":"other"}`
			}
			queued := quotaWaitContext{ctx, sync.OnceFunc(func() {
				if err := repo.UpdateProviderConnection("acct", "acct", nil, edit != "disabled", data); err != nil {
					t.Fatal(err)
				}
			})}
			if err := quotaFetchGate.Acquire(ctx); err != nil {
				t.Fatal(err)
			}
			read := NewDashboardReactiveDeps(h).readAccount(queued, "agy-acp", "acct", time.Now())
			if direct.Load() != 0 || edit == "proxy" && (read.err != nil || proxied.Load() == 0) || edit != "proxy" && proxied.Load() != 0 || edit == "reference" && read.err == nil {
				t.Fatalf("direct=%d proxy=%d err=%v", direct.Load(), proxied.Load(), read.err)
			}
		})
	}
}

func TestUsageSnapshotManualACP(t *testing.T) {
	for _, edit := range []string{"disabled", "reference", "proxy", "during-refresh"} {
		t.Run(edit, func(t *testing.T) {
			proxy, direct, proxied := snapshotQuotaServers(t)
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			data := `{"sourceConnection":"src"}`
			src := `{"accessToken":"old"}`
			if edit == "proxy" {
				data = src
			}
			if edit == "during-refresh" {
				src = `{"accessToken":"old","refreshToken":"manual-src","expiresAt":"2000-01-01T00:00:00Z"}`
			}
			if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, src); err != nil {
				t.Fatal(err)
			}
			if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
				t.Fatal(err)
			}
			dash := NewDashboardHandler(repo)
			dash.ChatH = h
			router := setupTestRouterWith(repo, dash)
			changed := false
			update := sync.OnceFunc(func() {
				if edit == "proxy" {
					data = `{"accessToken":"latest","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxy.URL + `"}}`
				} else if edit != "disabled" {
					data = `{"sourceConnection":"other"}`
				}
				if err := repo.UpdateProviderConnection("acp", "acp", nil, edit != "disabled", data); err != nil {
					t.Fatal(err)
				}
				changed = true
			})
			ctx := t.Context()
			if edit == "during-refresh" {
				registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
					update()
					return &oauth.TokenResult{AccessToken: "rotated", ExpiresIn: 3600}, nil
				})
			} else {
				ctx = quotaWaitContext{ctx, update}
				if err := quotaFetchGate.Acquire(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/usage/acp", nil))
			if !changed || direct.Load() != 0 || (edit == "proxy") != (proxied.Load() > 0 && hasQuotaRow(rec.Body.String(), "gemini-4-hydrogen-high")) {
				t.Fatalf("edited=%v status=%d direct=%d proxy=%d", changed, rec.Code, direct.Load(), proxied.Load())
			}
		})
	}
}

func TestManualAutoClawGrant(t *testing.T) {
	_, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	const data = `{"accessToken":"old","apiKey":"original|device|app|suffix","refreshToken":"original","expiresAt":"2000-01-01T00:00:00Z"}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "auto", "autoclaw", "oauth", "auto", nil, data); err != nil {
		t.Fatal(err)
	}
	conn, err := repo.GetProviderConnectionByID("auto")
	if err != nil || conn == nil {
		t.Fatalf("read connection: %v", err)
	}
	creds, err := latestStoredCredentials(conn)
	if err != nil {
		t.Fatal(err)
	}
	registerStubRefresher(t, "autoclaw", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		return &oauth.TokenResult{AccessToken: "new", RefreshToken: "Bearer next", ExpiresIn: 3600}, nil
	})
	out := NewDashboardHandler(repo).runUsageRefresh(t.Context(), conn, creds)
	if !out.refreshed || creds.raw["apiKey"] != "next|device|app|suffix" || creds.refreshToken() != "next" {
		t.Errorf("manual refresh did not adopt matching grant and pipe: %v", out.err)
	}
	stored, err := repo.GetProviderConnectionByID("auto")
	if err != nil || stored == nil {
		t.Fatalf("read stored connection: %v", err)
	}
	got, err := latestStoredCredentials(stored)
	if err != nil || got.raw["apiKey"] != "next|device|app|suffix" || got.refreshToken() != "next" {
		t.Fatalf("manual refresh did not persist matching grant and pipe: %v", err)
	}
}

func TestScheduledAutoClawSnapshot(t *testing.T) {
	for _, edit := range []string{"disabled", "proxy", "during-refresh", "during-dispatch"} {
		t.Run(edit, func(t *testing.T) {
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			var direct, proxied atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				direct.Add(1)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer origin.Close()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxied.Add(1)
				if r.Header.Get("X-Authorization") != "Bearer latest" {
					t.Error("scheduled chat used stale token")
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer proxy.Close()
			grant := "scheduled-" + edit
			data := `{"baseUrl":"` + origin.URL + `","accessToken":"current","apiKey":"` + grant + `|device|app","refreshToken":"` + grant + `","expiresAt":"2000-01-01T00:00:00Z"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "auto", "autoclaw", "oauth", "auto", nil, data); err != nil {
				t.Fatal(err)
			}
			// Apply the operator edit after persistence but before the refresh slot releases.
			if _, err := repo.RawDB().Exec(`CREATE TEMP TRIGGER post_refresh AFTER UPDATE OF data ON main.providerConnections
				WHEN json_extract(NEW.data,'$.accessToken') = 'rotated' BEGIN
				UPDATE providerConnections SET isActive = ` + fmt.Sprint(edit != "disabled") + `, data = '{"baseUrl":"` + origin.URL + `","apiKey":"next|device|app","accessToken":"latest","refreshToken":"next","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxy.URL + `"}}' WHERE id = NEW.id; END`); err != nil {
				t.Fatal(err)
			}
			oauth.ResetRefreshCache()
			defer oauth.ResetRefreshCache()
			refreshed := false
			registerStubRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				if !refreshed {
					refreshed = true
					if p.AccessToken != "current" || p.RefreshToken != grant {
						t.Error("scheduled refresh mixed bearer and grant")
					}
					if edit == "during-refresh" {
						if err := repo.UpdateConnectionData(t.Context(), "auto", `{"accessToken":"operator"}`); err != nil {
							return nil, err
						}
					}
					return &oauth.TokenResult{AccessToken: "rotated", ExpiresIn: 3600}, nil
				}
				if edit != "proxy" && edit != "during-dispatch" || p.RefreshToken != "next" || p.Client == h.Client {
					t.Error("executor used stale grant or client")
				}
				if edit == "during-dispatch" {
					if err := repo.UpdateConnectionData(t.Context(), "auto", `{"accessToken":"operator"}`); err != nil {
						return nil, err
					}
				}
				return &oauth.TokenResult{AccessToken: "latest", RefreshToken: "final", ExpiresIn: 3600}, nil
			})
			err := schedule.PingConnection(t.Context(), h, "autoclaw", "auto", "zai_auto")
			if edit == "during-refresh" || edit == "during-dispatch" {
				conn, readErr := repo.GetProviderConnectionByID("auto")
				if readErr != nil || conn == nil || conn.Data != `{"accessToken":"operator"}` {
					t.Fatal("scheduled refresh overwrote operator edit")
				}
			}
			if !refreshed || direct.Load() != 0 || edit == "proxy" && (err != nil || proxied.Load() != 1) || edit != "proxy" && (err == nil || proxied.Load() != 0) {
				t.Fatalf("refreshed=%v direct=%d proxy=%d err=%v", refreshed, direct.Load(), proxied.Load(), err)
			}
		})
	}
}

func TestScheduledAutoClawRejectedGrant(t *testing.T) {
	for _, edit := range []string{"unchanged", "replaced"} {
		t.Run(edit, func(t *testing.T) {
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("dispatched after rejection")
				w.WriteHeader(http.StatusForbidden)
			}))
			defer origin.Close()
			data := `{"baseUrl":"` + origin.URL + `","apiKey":"rejected|device|app","accessToken":"current","refreshToken":"rejected","expiresAt":"2000-01-01T00:00:00Z"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "auto", "autoclaw", "oauth", "auto", nil, data); err != nil {
				t.Fatal(err)
			}
			const replacement = `{"accessToken":"operator","refreshToken":"replacement"}`
			calls := 0
			registerStubRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				calls++
				if p.RefreshToken != "rejected" || p.AccessToken != "current" {
					t.Error("wrong rejected credential")
				}
				if edit == "replaced" {
					if err := repo.UpdateConnectionData(t.Context(), "auto", replacement); err != nil {
						return nil, err
					}
				}
				return nil, &providers.OAuthRefreshError{Status: http.StatusUnauthorized}
			})
			if err := schedule.PingConnection(t.Context(), h, "autoclaw", "auto", "zai_auto"); err == nil || calls != 1 {
				t.Fatalf("expected one rejected exchange, calls=%d err=%v", calls, err)
			}
			row, err := repo.GetProviderConnectionByID("auto")
			if err != nil || row == nil {
				t.Fatal("missing AutoClaw row")
			}
			if edit == "replaced" && row.Data != replacement {
				t.Fatal("rejected grant parked replacement")
			}
			if edit == "unchanged" && !db.ConnectionRequiresReauth(row.Data) {
				t.Fatal("unchanged rejected grant not parked")
			}
		})
	}
}

// The slot has no waiter hook. Confirm each caller blocked before changing ownership.
func waitForUsageRefreshers(count int) error {
	buf := make([]byte, 256<<10)
	deadline := time.Now().Add(5 * time.Second)
	for {
		blocked := 0
		for _, stack := range bytes.Split(buf[:runtime.Stack(buf, true)], []byte("\n\n")) {
			if bytes.Contains(stack, []byte("/oauth.RunRefresh(")) && (bytes.Contains(stack, []byte("[sync.Mutex.Lock]")) || bytes.Contains(stack, []byte("[chan receive]"))) {
				blocked++
			}
		}
		if blocked == count {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("queued refreshers=%d, want %d", blocked, count)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestManualACPQueuedSourceGrant(t *testing.T) {
	for _, tc := range []struct {
		name, edit     string
		followers      int
		reject, strict bool
	}{
		{name: "unchanged", edit: "unchanged"},
		{name: "rebound", edit: "rebound"},
		{name: "disabled", edit: "disabled"},
		{name: "rebound-followers", edit: "rebound", followers: 2},
		{name: "disabled-followers", edit: "disabled", followers: 2},
		{name: "rebound-rejected", edit: "rebound", followers: 2, reject: true},
		{name: "strict-rebound", edit: "rebound", followers: 2, strict: true},
		{name: "strict-disabled", edit: "disabled", followers: 2, strict: true},
		{name: "source-disabled", edit: "source-disabled", followers: 2},
		{name: "source-deleted", edit: "source-deleted", followers: 2},
		{name: "source-reauth", edit: "source-reauth", followers: 2},
		{name: "both-disabled", edit: "both-disabled", followers: 2},
		{name: "strict-both-disabled", edit: "both-disabled", followers: 2, strict: true},
		{name: "strict-source-deleted", edit: "source-deleted", followers: 2, strict: true},
		{name: "strict-source-reauth", edit: "source-reauth", followers: 2, strict: true},
		{name: "strict-source-disabled", edit: "source-disabled", followers: 2, strict: true},
		{name: "strict-rejected", edit: "unchanged", followers: 2, reject: true, strict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edit := tc.edit
			sourceInvalid := edit == "source-disabled" || edit == "source-deleted" || edit == "source-reauth" || edit == "both-disabled"
			oauth.ResetRefreshCache()
			t.Cleanup(oauth.ResetRefreshCache)
			proxy, direct, proxied := snapshotQuotaServers(t)
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			dash := NewDashboardHandler(repo)
			dash.ChatH = h
			data := `{"accessToken":"old","refreshToken":"queued","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxy.URL + `"}}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, data); err != nil {
				t.Fatal(err)
			}
			owner := `{"sourceConnection":"src"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, owner); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			rejected := &providers.OAuthRefreshError{Status: http.StatusUnauthorized}
			registerStubRefresher(t, "antigravity", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				calls.Add(1)
				if p.RefreshToken != "queued" || p.Force != (!tc.strict && edit == "unchanged") {
					t.Error("wrong grant or caller spent source token")
				}
				if tc.reject {
					return nil, rejected
				}
				return &oauth.TokenResult{AccessToken: "latest", ExpiresIn: 3600}, nil
			})
			var followers sync.WaitGroup
			router := setupTestRouterWith(repo, dash)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			var leaderErr error
			ctx, err := h.BindPingTarget(t.Context(), "agy-acp", "acp")
			if err != nil {
				t.Fatal(err)
			}
			err = oauth.WithRefreshLock("src", func() error {
				go func() {
					defer close(done)
					if tc.strict {
						_, _, leaderErr = h.RefreshOAuthForClient(chat.WithStrictOAuthEgress(ctx), h.Client, "src", "old")
						return
					}
					router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/acp", nil))
				}()
				if err := waitForUsageRefreshers(1); err != nil {
					return err
				}
				for range tc.followers {
					followers.Add(1)
					go func() {
						defer followers.Done()
						token, _, err := h.RefreshOAuthForClient(t.Context(), h.Client, "src", "old")
						if sourceInvalid {
							<-done
							if err == nil || tc.strict && !errors.Is(err, leaderErr) || errors.Is(err, oauth.ErrRefreshCallerInvalid) || token != "old" {
								t.Errorf("source failure not shared: %v", err)
							}
						} else if tc.reject {
							if !errors.Is(err, rejected) || token != "old" {
								t.Errorf("source follower missed OAuth rejection: %v", err)
							}
						} else if err != nil || token != "latest" {
							t.Errorf("source follower missed refresh: %v", err)
						}
					}()
				}
				if err := waitForUsageRefreshers(1 + tc.followers); err != nil {
					return err
				}
				if edit == "unchanged" {
					return nil
				}
				switch edit {
				case "source-deleted":
					return repo.DeleteProviderConnection("src")
				case "source-reauth":
					return repo.UpdateConnectionData(ctx, "src", `{"testStatus":"reauth_required",`+data[1:])
				case "both-disabled":
					if err := repo.UpdateProviderConnection("acp", "acp", nil, false, owner); err != nil {
						return err
					}
					fallthrough
				case "source-disabled":
					return repo.UpdateProviderConnection("src", "src", nil, false, data)
				}
				if edit == "rebound" {
					owner = `{"sourceConnection":"other"}`
				}
				return repo.UpdateProviderConnection("acp", "acp", nil, edit != "disabled", owner)
			})
			<-done
			followers.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if tc.strict {
				ownerChanged := edit == "disabled" || edit == "rebound"
				if leaderErr == nil || errors.Is(leaderErr, oauth.ErrRefreshCallerInvalid) != ownerChanged || errors.Is(leaderErr, rejected) != tc.reject {
					t.Errorf("wrong strict leader error: %v", leaderErr)
				}
			}
			var want int32
			if edit == "unchanged" || tc.followers > 0 && !sourceInvalid {
				want = 1
			}
			if calls.Load() != want {
				t.Errorf("source exchanges=%d, want %d", calls.Load(), want)
			}
			if !tc.strict && edit == "unchanged" {
				if direct.Load() != 0 || proxied.Load() == 0 || !hasQuotaRow(rec.Body.String(), "gemini-4-hydrogen-high") {
					t.Fatalf("unchanged owner: direct=%d proxied=%d", direct.Load(), proxied.Load())
				}
			} else if direct.Load() != 0 || proxied.Load() != 0 {
				t.Fatalf("former owner: direct=%d proxied=%d", direct.Load(), proxied.Load())
			}
		})
	}
}

func TestUsageSnapshotAfterScopedRefresh(t *testing.T) {
	proxy, direct, proxied := snapshotQuotaServers(t)
	for _, provider := range []string{"antigravity", "agy-acp", "claude", "codex"} {
		for _, edit := range []string{"proxy", "invalid", "reference"} {
			if edit == "reference" && provider != "agy-acp" {
				continue
			}
			t.Run(provider+"/"+edit, func(t *testing.T) {
				h, repo, cleanup := newReactiveAdapterEnv(t)
				defer cleanup()
				direct.Store(0)
				proxied.Store(0)
				data := `{"accessToken":"old","refreshToken":"scope-` + provider + edit + `","expiresAt":"2000-01-01T00:00:00Z"}`
				if err := repo.CreateProviderConnectionFull(t.Context(), "acct", provider, "oauth", "acct", nil, data); err != nil {
					t.Fatal(err)
				}
				binding := `"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxy.URL + `"`
				switch edit {
				case "invalid":
					binding = `"connectionProxyEnabled":true,"connectionProxyUrl":"invalid"`
				case "reference":
					binding = `"sourceConnection":"other"`
				}
				// Simulate an operator edit immediately after persistence, before RunRefresh returns.
				if _, err := repo.RawDB().Exec(`CREATE TEMP TRIGGER rebind AFTER UPDATE OF data ON main.providerConnections
					WHEN json_extract(NEW.data,'$.accessToken') = 'rotated' BEGIN
					UPDATE providerConnections SET data = '{"accessToken":"latest","providerSpecificData":{` + binding + `}}' WHERE id = NEW.id; END`); err != nil {
					t.Fatal(err)
				}
				registerStubRefresher(t, provider, func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
					return &oauth.TokenResult{AccessToken: "rotated", ExpiresIn: 3600}, nil
				})
				d := NewDashboardReactiveDeps(h)
				if provider == "claude" || provider == "codex" {
					token, client, err := d.reactiveCredentials(t.Context(), provider, "acct")
					if edit == "proxy" && (err != nil || token != "latest" || client == nil || client == h.Client) || edit == "invalid" && err == nil {
						t.Fatalf("did not rebind token and client: %v", err)
					}
					return
				}
				read := d.readAccount(t.Context(), provider, "acct", time.Now())
				if direct.Load() != 0 || edit == "proxy" && (read.err != nil || proxied.Load() == 0) || edit != "proxy" && (read.err == nil || proxied.Load() != 0) {
					t.Fatalf("direct=%d proxy=%d err=%v", direct.Load(), proxied.Load(), read.err)
				}
			})
		}
	}
}

func TestUsageSnapshotReboundDuringSourceRefresh(t *testing.T) {
	_, direct, _ := snapshotQuotaServers(t)
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	data := `{"accessToken":"old","refreshToken":"rebound-source","expiresAt":"2000-01-01T00:00:00Z"}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, data); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"src"}`); err != nil {
		t.Fatal(err)
	}
	ctx, err := h.BindPingTarget(t.Context(), "agy-acp", "acp")
	if err != nil {
		t.Fatal(err)
	}
	registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		if err := repo.UpdateConnectionData(ctx, "acp", `{"sourceConnection":"other"}`); err != nil {
			return nil, err
		}
		return &oauth.TokenResult{AccessToken: "rotated", ExpiresIn: 3600}, nil
	})
	read := NewDashboardReactiveDeps(h).readAccount(ctx, "agy-acp", "acp", time.Now())
	if read.err == nil || direct.Load() != 0 {
		t.Fatalf("quota after source change: requests=%d err=%v", direct.Load(), read.err)
	}
}

func TestUsageSnapshotManualRefresh(t *testing.T) {
	fastQuotaGate(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("quota used a stale snapshot after rejected rotation")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer origin.Close()
	useAntigravityQuotaServer(t, origin)
	for _, mode := range []string{"cancelled", "edited"} {
		t.Run(mode, func(t *testing.T) {
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			data := `{"accessToken":"old","refreshToken":"manual-` + mode + `","expiresAt":"2000-01-01T00:00:00Z","oauthLockedUntil":"2099-01-01T00:00:00Z","oauthFailureCount":2,"testStatus":"error"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), mode, "antigravity", "oauth", mode, nil, data); err != nil {
				t.Fatal(err)
			}
			// A rotated grant must not be visible with a transient park, even briefly.
			if _, err := repo.RawDB().Exec(`CREATE TEMP TRIGGER atomic_rotation BEFORE UPDATE OF data ON main.providerConnections
				WHEN json_extract(NEW.data,'$.accessToken') = 'rotated' AND (json_extract(NEW.data,'$.oauthLockedUntil') IS NOT NULL
				OR json_extract(NEW.data,'$.oauthFailureCount') IS NOT 0 OR json_extract(NEW.data,'$.testStatus') IS NOT NULL)
				BEGIN SELECT RAISE(ABORT, 'non-atomic usage rotation'); END`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				if mode == "cancelled" {
					cancel()
				} else if err := repo.UpdateConnectionData(ctx, mode, `{"accessToken":"edited"}`); err != nil {
					return nil, err
				}
				return &oauth.TokenResult{AccessToken: "rotated", RefreshToken: "next", ExpiresIn: 3600}, nil
			})
			dash := NewDashboardHandler(repo)
			dash.ChatH = h
			rec := httptest.NewRecorder()
			setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/usage/"+mode, nil))
			conn, err := repo.GetProviderConnectionByID(mode)
			if err != nil || conn == nil || rec.Code != http.StatusOK {
				t.Fatalf("usage status=%d err=%v", rec.Code, err)
			}
			creds, err := latestStoredCredentials(conn)
			if err != nil || mode == "cancelled" && creds.refreshToken() != "next" || mode == "edited" && creds.accessToken() != "edited" {
				t.Fatalf("rotation or edit lost: %v", err)
			}
		})
	}
}

func TestUsageSnapshotAutoClaw401RetryScopedAndCAS(t *testing.T) {
	fastQuotaGate(t)
	for _, mode := range []string{"rotated", "reconnected"} {
		t.Run(mode, func(t *testing.T) {
			oauth.ResetRefreshCache()
			t.Cleanup(oauth.ResetRefreshCache)
			var directHits, proxyHits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				directHits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer origin.Close()
			proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := proxyHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":41004}`))
					return
				}
				if r.Header.Get("Authorization") != "Bearer rotated" {
					t.Error("retry used stale bearer")
				}
				_, _ = w.Write([]byte(`{"code":0,"data":{"wallets":[]}}`))
			}))
			defer proxySrv.Close()
			prevOrigin := autoclawUsageOrigin
			autoclawUsageOrigin = origin.URL
			t.Cleanup(func() { autoclawUsageOrigin = prevOrigin })

			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			// Non-expired expiresAt skips preRead refresh and triggers the 401 retry path.
			data := `{"accessToken":"Bearer old","apiKey":"rt-old|dev|app","refreshToken":"rt-old","expiresAt":"2099-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev","connectionProxyEnabled":true,"connectionProxyUrl":"` + proxySrv.URL + `"}}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "auto-401", "autoclaw", "oauth", "auto-401", nil, data); err != nil {
				t.Fatal(err)
			}
			var sawProxyRefreshClient bool
			registerStubRefresher(t, "autoclaw", func(ctx context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				if p.Client != nil && p.Client != h.Client && p.Client.Transport != nil {
					sawProxyRefreshClient = true
				}
				if mode == "reconnected" {
					if err := repo.UpdateConnectionData(ctx, "auto-401", `{"accessToken":"Bearer reconnected","apiKey":"rt-reconnected|dev|app","refreshToken":"rt-reconnected","expiresAt":"2099-01-01T00:00:00Z"}`); err != nil {
						return nil, err
					}
				}
				return &oauth.TokenResult{AccessToken: "Bearer rotated", RefreshToken: "rt-rotated", ExpiresIn: 3600}, nil
			})
			dash := NewDashboardHandler(repo)
			dash.ChatH = h
			rec := httptest.NewRecorder()
			setupTestRouterWith(repo, dash).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/auto-401", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d", rec.Code)
			}
			if directHits.Load() != 0 {
				t.Fatalf("usage escaped proxy to direct origin: directHits=%d", directHits.Load())
			}
			want := int32(2)
			if mode == "reconnected" {
				want = 1 // No retry after CAS rejection.
			}
			if proxyHits.Load() != want {
				t.Fatalf("proxied usage reads: want %d, got %d", want, proxyHits.Load())
			}
			if !sawProxyRefreshClient {
				t.Fatalf("expected 401 retry refresh to use scoped proxy client")
			}
			conn, err := repo.GetProviderConnectionByID("auto-401")
			if err != nil || conn == nil || !bytes.Contains([]byte(conn.Data), []byte("rt-"+mode+"|dev|app")) {
				t.Fatalf("401 retry did not preserve the winning credential: %v", err)
			}
		})
	}
}
