package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/codexquota"
	"9router/proxy/internal/headerquota"
	"9router/proxy/internal/proxy/oauth"
	"9router/proxy/internal/schedule"
)

func TestAutoPingHeaderEvidence(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	const provider = "unlisted-provider"
	const id = "custom-header"
	if err := repo.CreateProviderConnectionFull(t.Context(), id, provider, "apikey", id, nil, `{"apiKey":"k","providerSpecificData":{"quotaHeaders":{"limit":"limit","remaining":"left","reset":"until"}}}`); err != nil {
		t.Fatal(err)
	}
	defer headerquota.Clear(id)
	cfg := schedule.Config{Current: schedule.Rule{ID: "r", WindowKey: "daily"}}
	names := headerquota.HeaderQuotaNames{Limit: "Limit", Remaining: "Left", Reset: "Until", Used: "Used"}
	count := 0
	defer PruneReactiveObservations(nil)
	for _, tc := range []struct {
		header http.Header
		want   int
	}{
		{http.Header{"Limit": {"10"}, "Left": {"10"}, "Until": {time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}}, 0},
		{http.Header{"Left": {"10"}}, 0},
		{http.Header{"Limit": {"10"}, "Left": {"11"}}, 0},
		{http.Header{"Limit": {"10"}, "Left": {"10"}, "Used": {"1"}}, 0},
		{http.Header{"Limit": {"10"}, "Left": {"10"}, "Until": {"garbage"}}, 0},
		{http.Header{"Limit": {"10"}, "Left": {"10"}}, 0},
		{http.Header{"Limit": {"10"}, "Left": {"10"}, "Until": {time.Now().UTC().Add(4 * time.Second).Format(time.RFC3339)}}, 1},
	} {
		d := NewDashboardReactiveDeps(h)
		headerquota.Update(id, tc.header, names)
		_, _, err := d.ReactiveTick(t.Context(), provider, id, cfg, schedule.ReactiveState{}, func(_ context.Context, p, c string) error {
			if p != provider || c != id {
				t.Fatal("not pinned")
			}
			count++
			return nil
		})
		if err != nil || count != tc.want {
			t.Fatalf("%v: pings=%d want %d err=%v", tc.header, count, tc.want, err)
		}
	}
}

func TestAutoPingHeaderRollover(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	defer PruneReactiveObservations(nil)
	const provider = "unlisted-provider"
	reset := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	names := headerquota.HeaderQuotaNames{Limit: "Limit", Remaining: "Left", Reset: "Until"}
	cfg := schedule.Config{Current: schedule.Rule{ID: "r", WindowKey: "daily"}}
	for _, tc := range []struct {
		id, left string
		offsets  []int
		want     int
	}{
		{"observed", "5", []int{-20, 20, 40, 90}, 1}, {"spent", "0", []int{-20, 20, 40}, 1},
		{"already-expired", "5", []int{20}, 0}, {"too-late", "5", []int{-20, 90}, 0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if err := repo.CreateProviderConnectionFull(t.Context(), tc.id, provider, "apikey", tc.id, nil, `{"apiKey":"k"}`); err != nil {
				t.Fatal(err)
			}
			defer headerquota.Clear(tc.id)
			headerquota.Update(tc.id, http.Header{"Limit": {"10"}, "Left": {tc.left}, "Until": {reset.Format(time.RFC3339)}}, names)
			d := NewDashboardReactiveDeps(h)
			calls := 0
			var state schedule.ReactiveState
			for _, offset := range tc.offsets {
				d.now = func() time.Time { return reset.Add(time.Duration(offset) * time.Second) }
				next, _, err := d.ReactiveTick(t.Context(), provider, tc.id, cfg, state, func(context.Context, string, string) error { calls++; return nil })
				if err != nil || offset < 0 && calls != 0 || offset == 20 && calls != tc.want {
					t.Fatalf("offset=%d calls=%d err=%v", offset, calls, err)
				}
				state = next
			}
			if calls != tc.want || calls > 0 && state.LastResetAt != reset.Format(time.RFC3339) {
				t.Fatalf("calls=%d state=%+v", calls, state)
			}
		})
	}
}

func TestAutoPingSharedTickReads(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	var hits atomic.Int32
	now := time.Now().UTC().Truncate(time.Second)
	first, second := now.Add(time.Minute).Format(time.RFC3339), now.Add(2*time.Minute).Format(time.RFC3339)
	for _, tc := range []struct{ provider, one, two, body string }{
		{"claude", "session (5h)", "weekly (7d)", `{"five_hour":{"utilization":5,"resets_at":%q},"seven_day":{"utilization":15,"resets_at":%q}}`},
		{"codex", "session", "weekly", `{"rate_limit":{"primary_window":{"used_percent":5,"reset_at":%q},"secondary_window":{"used_percent":15,"reset_at":%q}}}`},
		{"opencode-zen", "Rolling", "Weekly", `{"usage":{"rolling":{"percent":5,"resetsAt":%q},"weekly":{"percent":15,"resetsAt":%q}}}`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			hits.Store(0)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); fmt.Fprintf(w, tc.body, first, second) }))
			defer srv.Close()
			oldClaude, oldCodex := claudeUsageURL, codexquota.UsageURL
			claudeUsageURL, codexquota.UsageURL = srv.URL, srv.URL
			defer func() { claudeUsageURL, codexquota.UsageURL = oldClaude, oldCodex }()
			if err := repo.CreateProviderConnectionFull(t.Context(), tc.provider, tc.provider, "oauth", tc.provider, nil, `{"accessToken":"tok","apiKey":"k","baseUrl":"`+srv.URL+`/chat/completions"}`); err != nil {
				t.Fatal(err)
			}
			d := NewDashboardReactiveDeps(h)
			for i := int32(1); i <= 2; i++ {
				ctx := d.ScopeReactiveTick(t.Context())
				for key, want := range map[string]string{tc.one: first, tc.two: second} {
					obs, err := d.observe(ctx, tc.provider, tc.provider, key, now)
					if err != nil || obs.resetAt != want {
						t.Fatalf("%s: got %+v err=%v want=%s", key, obs, err, want)
					}
				}
				if hits.Load() != i {
					t.Fatalf("tick %d: %d reads", i, hits.Load())
				}
			}
		})
	}
}

func TestAutoPingScopedRefreshSharesFlight(t *testing.T) {
	oauth.ResetRefreshCache()
	t.Cleanup(oauth.ResetRefreshCache)
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	h := &DashboardHandler{Repo: repo, ChatH: chatH}
	var calls atomic.Int32
	registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		calls.Add(1)
		return &oauth.TokenResult{AccessToken: "fresh", ExpiresIn: 3600}, nil
	})
	if err := repo.CreateProviderConnectionFull(t.Context(), "flight", "antigravity", "oauth", "flight", nil, `{"accessToken":"old","refreshToken":"rt","expiresAt":"2000-01-01T00:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	conn, err := repo.GetProviderConnectionByID("flight")
	if err != nil || conn == nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := map[string]any{"accessToken": "old", "refreshToken": "rt"}
			if err := h.refreshScopedUsageCredentials(t.Context(), conn, data, chatH.Client); err != nil || data["accessToken"] != "fresh" {
				t.Errorf("stale refresh result; err=%v", err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh attempts = %d, want 1", calls.Load())
	}
}

func TestAutoPingSourceRefreshCooldown(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	defer PruneReactiveObservations(nil)
	var calls atomic.Int32
	failed := errors.New("refresh failed")
	registerStubRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) { calls.Add(1); return nil, failed })
	if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, `{"accessToken":"old","refreshToken":"rt","expiresAt":"2000-01-01T00:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"src"}`); err != nil {
		t.Fatal(err)
	}
	d := NewDashboardReactiveDeps(h)
	cfg := schedule.Config{Current: schedule.Rule{ID: "r", WindowKey: "daily"}}
	tick := func(state schedule.ReactiveState) (schedule.ReactiveState, bool, error) {
		return d.ReactiveTick(t.Context(), "agy-acp", "acp", cfg, state, func(context.Context, string, string) error { t.Fatal("unexpected dispatch"); return nil })
	}
	state, did, err := tick(schedule.ReactiveState{})
	if !errors.Is(err, failed) || did || state.FailedAt == "" {
		t.Fatalf("state=%+v ping=%v err=%v", state, did, err)
	}
	if _, did, err := tick(state); err != nil || did || calls.Load() != 1 {
		t.Fatalf("cooldown: calls=%d ping=%v err=%v", calls.Load(), did, err)
	}
}
