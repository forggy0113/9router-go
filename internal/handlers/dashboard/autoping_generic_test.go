package dashboard

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/models"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/schedule"
)

func TestAutoPingResettableWindows(t *testing.T) {
	reset := time.Now().UTC().Format(time.RFC3339)
	quotas := map[string]any{
		"count":     map[string]any{"remaining": 4, "resetAt": reset},
		"color":     map[string]any{"colorPercentage": 5.5, "resetAt": reset},
		"exhausted": map[string]any{"remainingPercentage": 0, "resetAt": reset},
		"balance":   map[string]any{"remaining": 1},
		"invalid":   map[string]any{"remainingPercentage": 150, "resetAt": reset},
		"unlimited": map[string]any{"unlimited": true, "remaining": 10, "resetAt": reset},
	}
	var index pingWindowIndex
	index.remember("deepseek", "id", map[string]any{"quotas": quotas})
	for key, want := range map[string]float64{"count": 4, "color": 5.5, "exhausted": 0, "invalid": -1, "balance": -1, "unlimited": -1} {
		got := genericObservation(quotas, key)
		ok := got.resetAt != ""
		if ok != (want >= 0) || ok != slices.Contains(index.visible("id"), key) || (ok && got.remaining != want) {
			t.Errorf("%s: observation %+v ok=%v want=%v", key, got, ok, want)
		}
	}
}

func TestProviderServesModel(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	h := &DashboardHandler{Repo: repo, ChatH: chatH}
	deepseek := providers.GetProviderModels("deepseek")
	if len(deepseek) < 2 {
		t.Fatal("deepseek catalog too small")
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "d1", "deepseek", "apikey", "d1", nil, `{"apiKey":"k"}`); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetKV("disabledModels", "deepseek", `["`+deepseek[1]+`"]`); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		provider string
		model    string
		want     bool
	}{
		{"own enabled model", "deepseek", deepseek[0], true},
		{"disabled model refused", "deepseek", deepseek[1], false},
		{"unconnected provider has no inventory", "claude", schedule.ClaudePingModel, false},
		{"sibling provider model refused", "deepseek", schedule.ClaudePingModel, false},
		{"unknown model refused", "deepseek", "no-such-model", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updates := map[string]any{tt.provider + "AutoPing": map[string]any{"rules": map[string]any{"d1": []schedule.Rule{{ID: "r", Model: tt.model, Schedule: &schedule.Schedule{Enabled: true, Anchor: "12:00", Timezone: "UTC", WindowHours: 5, SlotsPerDay: 3}}}}}}
			if got := h.mergeAutoPingSchedules(updates) == nil; got != tt.want {
				t.Errorf("allow model (%q,%q) = %v, want %v", tt.provider, tt.model, got, tt.want)
			}
		})
	}
}

func TestGenericReactiveSkipsInactiveConnection(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	if err := repo.CreateProviderConnectionFull(context.Background(), "g1", "deepseek", "apikey", "g1", nil, `{"apiKey":"k"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RawDB().ExecContext(context.Background(),
		`UPDATE providerConnections SET isActive = 0 WHERE id = ?`, "g1"); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	defer PruneReactiveObservations(nil)
	d := NewDashboardReactiveDeps(chatH)
	cfg := schedule.Config{Current: schedule.Rule{ID: "a", WindowKey: "Weekly"}}
	pinged := false
	_, did, err := d.ReactiveTick(context.Background(), "deepseek", "g1", cfg, schedule.ReactiveState{},
		func(context.Context, string, string) error { pinged = true; return nil })
	if err != nil || did || pinged {
		t.Fatalf("inactive generic conn: did=%v pinged=%v err=%v", did, pinged, err)
	}
}

func TestReactiveProductionRollover(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()

	var status int
	now := time.Now().UTC()
	reset := now.Add(-time.Second)
	used := 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != 0 {
			w.Header().Set("Retry-After", "1800")
			w.WriteHeader(status)
			return
		}
		fmt.Fprintf(w, `{"usage":{"weekly":{"percent":%d,"resetsAt":%q},"rolling":{"percent":1,"resetsAt":%q}}}`, used, reset.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	}))
	defer server.Close()
	const provider = "opencode-zen"
	if err := repo.CreateProviderConnectionFull(t.Context(), "zen", provider, "apikey", "zen", nil, `{"apiKey":"k","baseUrl":"`+server.URL+`/chat/completions"}`); err != nil {
		t.Fatal(err)
	}
	defer PruneReactiveObservations(nil)
	d := NewDashboardReactiveDeps(chatH)
	cfg := schedule.Config{Current: schedule.Rule{ID: "a", WindowKey: "Weekly"}}
	count := 0
	tick := func(last schedule.ReactiveState) (schedule.ReactiveState, error) {
		next, _, err := d.ReactiveTick(t.Context(), provider, "zen", cfg, last, func(context.Context, string, string) error { count++; return nil })
		return next, err
	}
	last, err := tick(schedule.ReactiveState{})
	if err != nil || count != 0 {
		t.Fatalf("baseline %v count=%d", err, count)
	}
	for _, code := range []int{429, 503} {
		status = code
		failed, err := tick(last)
		if err == nil || failed.FailedAt == "" || count != 0 {
			t.Errorf("status %d: %v %+v count=%d", status, err, failed, count)
		}
		if code == 429 && parseReactiveTime(failed.FailedAt).Before(now.Add(29*time.Minute)) {
			t.Error("Retry-After not honored")
		}
	}
	status = 0
	reset = now.Add(time.Hour)
	used = 1
	cfg.Current.WindowKey = "Rolling"
	if _, err := tick(last); err != nil || count != 0 {
		t.Errorf("wrong window fired: %v count=%d", err, count)
	}
	cfg.Current.WindowKey = "Weekly"
	for range 2 {
		last, err = tick(last)
		if err != nil || count != 1 {
			t.Fatalf("active rollover %v count=%d", err, count)
		}
	}
	if _, ok := any(d).(schedule.ReactiveObservationPruner); !ok {
		t.Error("production observation pruner not wired")
	}
}

// A pool bound only under providerSpecificData.proxyPoolId (the dashboard's
// assignment writer) must carry the reactive usage read, not go direct.
func TestGenericReactiveHonoursNestedProxyPool(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()

	var direct int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct++ }))
	defer server.Close()
	if _, err := repo.RawDB().Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	pool, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "p", ProxyURL: "http://127.0.0.1:1", Type: "http", StrictProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	data := `{"apiKey":"k","baseUrl":"` + server.URL + `/chat/completions","providerSpecificData":{"proxyPoolId":"` + pool["id"].(string) + `"}}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "zen", "opencode-zen", "apikey", "zen", nil, data); err != nil {
		t.Fatal(err)
	}
	defer PruneReactiveObservations(nil)
	d := NewDashboardReactiveDeps(chatH)
	cfg := schedule.Config{Current: schedule.Rule{ID: "a", WindowKey: "Weekly"}}
	_, _, _ = d.ReactiveTick(t.Context(), "opencode-zen", "zen", cfg, schedule.ReactiveState{}, func(context.Context, string, string) error { return nil })
	if direct != 0 {
		t.Fatalf("usage read bypassed the nested proxy pool (%d direct hits)", direct)
	}
}

// A watched window that disappears drops its cached deadline, so it cannot be
// caught up when it returns; a far deadline skips the usage read entirely.
func TestGenericReactiveForgetsVanishedWindowAndSkipsFarDeadline(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()

	now := time.Now().UTC()
	hits, body := 0, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; fmt.Fprint(w, body) }))
	defer server.Close()
	if err := repo.CreateProviderConnectionFull(t.Context(), "zen", "opencode-zen", "apikey", "zen", nil, `{"apiKey":"k","baseUrl":"`+server.URL+`/chat/completions"}`); err != nil {
		t.Fatal(err)
	}
	defer PruneReactiveObservations(nil)
	d := NewDashboardReactiveDeps(chatH)
	cfg := schedule.Config{Current: schedule.Rule{ID: "a", WindowKey: "Weekly"}}
	pings := 0
	tick := func() {
		_, _, _ = d.ReactiveTick(t.Context(), "opencode-zen", "zen", cfg, schedule.ReactiveState{}, func(context.Context, string, string) error { pings++; return nil })
	}
	usage := func(weekly bool, reset time.Time) {
		w := ""
		if weekly {
			w = fmt.Sprintf(`"weekly":{"percent":10,"resetsAt":%q},`, reset.Format(time.RFC3339))
		}
		body = fmt.Sprintf(`{"usage":{%s"rolling":{"percent":1,"resetsAt":%q}}}`, w, now.Add(time.Hour).Format(time.RFC3339))
	}
	usage(true, now.Add(2*time.Minute))
	tick()
	usage(false, time.Time{})
	tick()
	if _, ok := reactiveObs["opencode-zen:"+cfg.ReactiveID("zen")]; ok {
		t.Fatal("vanished window kept its cached deadline")
	}
	usage(true, now.Add(48*time.Hour))
	tick()
	if pings != 0 {
		t.Fatalf("stale deadline caught up after window returned: %d pings", pings)
	}
	before := hits
	tick()
	if hits != before {
		t.Fatalf("far deadline still read usage (%d extra hits)", hits-before)
	}
}

func TestMergeAutoPingPayloadEdges(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	h := &DashboardHandler{Repo: repo, ChatH: chatH}
	if err := repo.CreateProviderConnectionFull(t.Context(), "f1", "zed", "oauth", "f1", nil, `{"accessToken":"t"}`); err != nil {
		t.Fatal(err)
	}
	ds := providers.GetProviderModels("deepseek")
	if err := repo.CreateProviderConnectionFull(t.Context(), "d1", "deepseek", "apikey", "d1", nil, `{"apiKey":"k"}`); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "g1", "gemini-web", "apikey", "g1", nil, `{"apiKey":"c"}`); err != nil {
		t.Fatal(err)
	}
	update := func(provider, id string, rules ...schedule.Rule) map[string]any {
		return map[string]any{provider + "AutoPing": map[string]any{"rules": map[string]any{id: rules}}}
	}
	row := schedule.Rule{ID: "r", Model: ds[0], WindowKey: "weekly"}
	h.pingWindows.remember("deepseek", "d1", map[string]any{"quotas": map[string]any{"weekly": map[string]any{"remaining": 5, "resetAt": time.Now().UTC().Format(time.RFC3339)}}})
	tests := []struct {
		name    string
		updates map[string]any
		ok      bool
	}{
		{"off for unknown account", update("zed", "gone", []schedule.Rule{}...), true},
		{"unknown account rejected", update("deepseek", "gone", row), false},
		{"valid observed window", update("deepseek", "d1", row), true},
		{"gemini-web unsafe egress", update("gemini-web", "g1", row), false},
		{"new unseen window refused", update("deepseek", "d1", row, schedule.Rule{ID: "other", Model: ds[1], WindowKey: "daily"}), false},
		{"bare provider rejected", update("", "d1", row), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := h.mergeAutoPingSchedules(tt.updates); (err == nil) != tt.ok {
				t.Errorf("merge err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
	for _, patch := range []map[string]any{
		{"g1": true}, {"connections": map[string]any{"g1": true}}, {"schedules": map[string]any{"g1": map[string]any{"enabled": true, "anchor": "12:00", "timezone": "UTC"}}},
	} {
		if err := h.mergeAutoPingSchedules(map[string]any{"gemini-webAutoPing": patch}); err == nil {
			t.Errorf("accepted legacy gemini-web enable: %v", patch)
		}
	}
	stored := update("deepseek", "d1", row)
	if err := h.mergeAutoPingSchedules(stored); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateSettingsRaw(stored); err != nil {
		t.Fatal(err)
	}
	restarted := &DashboardHandler{Repo: repo, ChatH: chatH}
	row.Model = ds[1]
	if err := restarted.mergeAutoPingSchedules(update("deepseek", "d1", row)); err != nil {
		t.Fatalf("edit persisted window after restart: %v", err)
	}
	row.WindowKey = "unseen"
	if err := restarted.mergeAutoPingSchedules(update("deepseek", "d1", row)); err == nil {
		t.Error("accepted unseen window after restart")
	}
	// A bare key would persist an unreachable setting even with an empty body.
	if err := h.mergeAutoPingSchedules(map[string]any{"AutoPing": map[string]any{"connections": map[string]any{}}}); err == nil {
		t.Error("bare AutoPing key accepted")
	}
}

// A referenced source account always resolves its own strict egress for both
// reactive and manual dashboard reads; a broken source pool must fail closed.
func TestSourceRefreshScopeUsesSourceEgress(t *testing.T) {
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	h := &DashboardHandler{Repo: repo, ChatH: chatH}
	src := &models.ProviderConnection{ID: "src", Provider: "antigravity", AuthType: "oauth", IsActive: 1,
		Data: `{"accessToken":"t","providerSpecificData":{"proxyPoolId":"missing-pool"}}`}
	if _, ok := h.sourceRefreshScope(t.Context(), src); ok {
		t.Fatal("manual dashboard read bypassed broken source pool")
	}
	scoped := context.WithValue(t.Context(), usageScopeKey{}, &usageScope{client: http.DefaultClient})
	if _, ok := h.sourceRefreshScope(scoped, src); ok {
		t.Fatal("source refresh reused the referencing account's client despite its own broken pool")
	}
	src.Data = `{"accessToken":"t"}`
	if ctx, ok := h.sourceRefreshScope(t.Context(), src); !ok || scopedUsageClient(ctx, nil) == nil {
		t.Fatalf("manual source scope not bound: ok=%v", ok)
	}
	ctx, ok := h.sourceRefreshScope(scoped, src)
	if !ok || scopedUsageClient(ctx, nil) == http.DefaultClient {
		t.Fatalf("source scope not rebound: ok=%v", ok)
	}
	if token, _ := h.antigravityUsageToken(scoped, "agy-acp", map[string]any{"sourceConnection": "missing", "accessToken": "inline"}); token != "" {
		t.Fatal("used inline instead of missing source")
	}
}
