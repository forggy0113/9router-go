package dashboard

import (
	"context"

	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"9router/proxy/internal/codexquota"
	"9router/proxy/internal/db"
	"9router/proxy/internal/proxy/oauth"
	"9router/proxy/internal/schedule"
)

func TestAutoPingScopedRefresh(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			h, repo, cleanup := newReactiveAdapterEnv(t)
			defer cleanup()
			if _, err := repo.RawDB().Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			pool, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "p", ProxyURL: "http://127.0.0.1:1", Type: "http", StrictProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			old := oauth.Get(provider)
			defer oauth.Register(provider, old)
			var used *http.Client
			type marker struct{}
			ctx := context.WithValue(t.Context(), marker{}, true)
			oauth.Register(provider, func(c context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				if c.Value(marker{}) != true || p.Client == h.Client {
					t.Error("unscoped OAuth refresh")
				}
				used = p.Client
				return &oauth.TokenResult{AccessToken: "new", ExpiresIn: 3600}, nil
			})
			for _, id := range []string{"missing", "malformed", pool["id"].(string)} {
				data := `{"accessToken":"old","refreshToken":"refresh-` + provider + id + `","expiresAt":"2020-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + id + `"}}`
				if id == "malformed" {
					data = `{"accessToken":"old","refreshToken":"bad-` + provider + `","expiresAt":"2020-01-01T00:00:00Z","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"invalid"}}`
				}
				if err := repo.CreateProviderConnectionFull(ctx, provider+id, provider, "oauth", id, nil, data); err != nil {
					t.Fatal(err)
				}
				token, client, err := NewDashboardReactiveDeps(h).reactiveCredentials(ctx, provider, provider+id)
				if id == "missing" || id == "malformed" {
					if err == nil || used != nil {
						t.Errorf("broken pool reached refresh: %v", err)
					}
				} else if err != nil || token != "new" || client == nil || client != used {
					t.Errorf("refresh client mismatch: %v", err)
				}
			}
		})
	}
}

func TestAutoPingCodexConflictAndIncompatibleWindows(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Minute).Truncate(time.Second)
	left := int64(300)
	q := &codexquota.Usage{Session: &codexquota.Window{UsageKnown: true, ResetAt: &past, ResetAfter: &left}}
	if codexObservation(q, "session", now).resetAt != "" {
		t.Error("positive countdown ignored")
	}
	if codexObservation(q, "session", past.Add(-time.Minute)).resetAt == "" {
		t.Error("future deadline rejected against wall clock instead of tick time")
	}
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	addOAuthConn(t, repo, "c", "codex", "tok")
	h := &DashboardHandler{Repo: repo, ChatH: chatH}
	conn, err := repo.GetProviderConnectionByID("c")
	if err != nil {
		t.Fatal(err)
	}
	got := chatH.PingModels(conn)
	if !slices.Contains(got, schedule.CodexPingModel) {
		t.Error("lost ordinary chat model")
	}
	for _, model := range []string{"gpt-5.6-sol-review", "codex-auto-review", "transcribe", "gpt-reserve"} {
		if slices.Contains(got, model) {
			t.Errorf("unsupported chat model %q", model)
		}
	}
	w := &codexquota.Window{UsageKnown: true, ResetAt: &past}
	q = &codexquota.Usage{ReviewSession: w, ReviewWeekly: w, SparkSession: w, SparkWeekly: w}
	for _, key := range []string{"review_session", "review_weekly", "spark_session", "spark_weekly"} {
		if codexObservation(q, key, now).resetAt != "" {
			t.Errorf("ordinary chat attempted for %s", key)
		}
		h.pingWindows.remember("codex", "c", map[string]any{"quotas": map[string]any{key: map[string]any{"remaining": 1, "resetAt": past.Format(time.RFC3339)}}})
		if err := h.mergeAutoPingSchedules(map[string]any{"codexAutoPing": map[string]any{"rules": map[string]any{"c": []schedule.Rule{{ID: "r", Model: schedule.CodexPingModel, WindowKey: key}}}}}); err == nil {
			t.Errorf("saved %s", key)
		}
	}
}

func TestAutoPingPreflightDoesNotClaim(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"five_hour":{"utilization":0,"resets_at":%q}}`, time.Now().UTC().Format(time.RFC3339))
	}))
	defer srv.Close()
	old := claudeUsageURL
	claudeUsageURL = srv.URL
	defer func() { claudeUsageURL = old }()
	for id, reject := range map[string]schedule.PingFunc{
		"changed": func(context.Context, string, string) error { return schedule.ErrPingTargetChanged },
		"disabled": func(ctx context.Context, p, id string) error {
			return schedule.PingConnection(ctx, h, p, id, "not-enabled")
		},
	} {
		addOAuthConn(t, repo, id, "claude", "tok")
		cfg := schedule.Config{Connections: map[string]bool{id: true}}
		if _, did, err := NewDashboardReactiveDeps(h).ReactiveTick(t.Context(), "claude", id, cfg, schedule.ReactiveState{}, reject); err == nil || did {
			t.Fatalf("preflight %s: %v", id, err)
		}
		if _, did, err := NewDashboardReactiveDeps(h).ReactiveTick(t.Context(), "claude", id, cfg, schedule.ReactiveState{}, func(context.Context, string, string) error { return nil }); err != nil || !did {
			t.Errorf("%s lost deadline: %v", id, err)
		}
	}
}

func TestAutoPingUnreadableDisabledIndex(t *testing.T) {
	h, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	addOAuthConn(t, repo, "id", "claude", "tok")
	conn, err := repo.GetProviderConnectionByID("id")
	if err != nil || len(h.PingModels(conn)) == 0 {
		t.Fatal("missing control inventory")
	}
	if err := repo.RawDB().Close(); err != nil {
		t.Fatal(err)
	}
	if len(h.PingModels(conn)) != 0 {
		t.Error("unreadable disabled index treated as enabled")
	}
}

func TestAutoPingCommandCodeMaxRetryAfter(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			ready, done := make(chan struct{}), make(chan struct{})
			scope := &usageScope{client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				code, delay := http.StatusTooManyRequests, "7200"
				if r.URL.Path == "/credits" {
					<-ready
				} else {
					close(ready)
					<-done
					if status == 0 {
						return nil, context.DeadlineExceeded
					}
					code, delay = status, "60"
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Retry-After": {delay}}, Body: http.NoBody}, nil
			})}}
			ctx := context.WithValue(t.Context(), usageScopeKey{}, scope)
			go func() { defer close(done); _, _, _, _ = usageGet(ctx, "https://test.invalid/credits", nil) }()
			_, _, _, _ = usageGet(ctx, "https://test.invalid/subscriptions", nil)
			var rate *reactiveRateLimited
			if err := scope.failure(); !errors.As(err, &rate) || rate.retryAfter != 2*time.Hour {
				t.Errorf("lost maximum Retry-After: %+v", err)
			}
		})
	}
}
