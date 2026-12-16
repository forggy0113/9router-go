package dashboard

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestManualUsageGateSnapshot(t *testing.T) {
	for _, provider := range []string{"autoclaw", "antigravity"} {
		for _, edit := range []string{"proxy", "disabled"} {
			t.Run(provider+"/"+edit, func(t *testing.T) {
				proxy, direct, proxied := snapshotQuotaServers(t)
				prev := autoclawUsageOrigin
				autoclawUsageOrigin = antigravityDashboardBaseURL
				t.Cleanup(func() { autoclawUsageOrigin = prev })
				h, repo, cleanup := newReactiveAdapterEnv(t)
				defer cleanup()
				const data = `{"accessToken":"old","expiresAt":"2099-01-01T00:00:00Z"}`
				if err := repo.CreateProviderConnectionFull(t.Context(), "acct", provider, "oauth", "acct", nil, data); err != nil {
					t.Fatal(err)
				}
				dash := NewDashboardHandler(repo)
				dash.ChatH = h
				router := setupTestRouterWith(repo, dash)
				changed := false
				ctx := quotaWaitContext{t.Context(), sync.OnceFunc(func() {
					updated := `{"accessToken":"latest","expiresAt":"2099-01-01T00:00:00Z","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxy.URL + `"}}`
					if err := repo.UpdateProviderConnection("acct", "acct", nil, edit != "disabled", updated); err != nil {
						t.Fatal(err)
					}
					changed = true
				})}
				if err := quotaFetchGate.Acquire(t.Context()); err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/usage/acct", nil))
				want := http.StatusOK
				if edit == "disabled" {
					want = http.StatusBadRequest
				}
				if !changed || rec.Code != want || direct.Load() != 0 || (edit == "proxy") != (proxied.Load() > 0) {
					t.Fatalf("edited=%v status=%d direct=%d proxy=%d", changed, rec.Code, direct.Load(), proxied.Load())
				}
			})
		}
	}
}
