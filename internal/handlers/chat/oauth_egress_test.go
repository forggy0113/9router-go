package chat

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/db"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/oauth"
)

func TestOAuthExchangeEgress(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		force, broken, unproxied bool
		wantDirect, wantProxy    int32
	}{
		{"lazy-pool", false, false, false, 0, 1},
		{"forced-pool-fallback", true, false, false, 0, 2},
		{"lazy-invalid", false, true, false, 0, 0},
		{"forced-unproxied-fallback", true, false, true, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var direct, proxied atomic.Int32
			endpoint := func(count *atomic.Int32) *httptest.Server {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.FormValue("refresh_token") != "grant" {
						t.Error("missing refresh grant")
					}
					if count.Add(1) == 1 && tc.force {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, `{"access_token":"rotated","expires_in":3600}`)
				}))
				t.Cleanup(s.Close)
				return s
			}
			origin, relay := endpoint(&direct), endpoint(&proxied)
			const provider = "antigravity"
			prev := providers.KnownOAuthConfigs[provider]
			providers.KnownOAuthConfigs[provider] = providers.OAuthClientConfig{TokenURL: origin.URL, ClientID: "test"}
			t.Cleanup(func() { providers.KnownOAuthConfigs[provider] = prev })
			registerMockOAuthRefresher(t, provider, oauth.NewStandardRefresher(origin.URL, "test", ""))
			repo := setupProxyPools(t)
			h := NewChatHandler(repo)
			data := `{"accessToken":"old","refreshToken":"grant","expiresAt":"2000-01-01T00:00:00Z"`
			if tc.broken {
				data += `,"providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"invalid"}`
			} else if !tc.unproxied {
				pool, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "relay", ProxyURL: relay.URL})
				if err != nil {
					t.Fatal(err)
				}
				if err := repo.UpdateSettingsRaw(map[string]any{"providerStrategies": map[string]any{provider: map[string]any{"proxyPoolId": pool["id"]}}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.CreateProviderConnectionFull(t.Context(), "acct", provider, "oauth", "acct", nil, data+`}`); err != nil {
				t.Fatal(err)
			}
			var token string
			var err error
			if tc.force {
				token, _, err = h.ForceRefreshOAuthToken("acct")
			} else {
				token, _, err = h.RefreshOAuthTokenIfExpired("acct", "old")
			}
			if direct.Load() != tc.wantDirect || proxied.Load() != tc.wantProxy || (err != nil) != tc.broken || !tc.broken && token != "rotated" {
				t.Fatalf("direct=%d proxy=%d err=%v", direct.Load(), proxied.Load(), err)
			}
		})
	}
}
