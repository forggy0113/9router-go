package dashboard

import (
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"9router/proxy/internal/proxy/executor/mcodelease"
)

func mockMiniMaxPlan(t *testing.T, wantLookup bool) *http.Client {
	t.Helper()
	withMiniMaxTestSite(t, "https://minimax.invalid")
	lookedUp := false
	t.Cleanup(func() {
		if lookedUp != wantLookup {
			t.Errorf("identity lookup = %t, want %t", lookedUp, wantLookup)
		}
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing or incorrect MiniMax authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/api/user/info":
			lookedUp = true
			_, _ = io.WriteString(w, `{"data":{"userInfo":{"realUserID":"42"}}}`)
		case "/matrix/api/v1/user/get_user_extra_info":
			if r.URL.Query().Get("user_id") != "42" {
				t.Error("workspace request missing the resolved user ID")
			}
			_, _ = io.WriteString(w, `{"workspaces":[]}`)
		case "/matrix/api/v1/commerce/get_membership_info":
			_, _ = io.WriteString(w, `{"data":{"has_token_plan":true,"op_group_id":"group","op_credit_summary":{"total_remaining_amount":"123"}}}`)
		case "/v1/api/openplatform/coding_plan/remains":
			_, _ = io.WriteString(w, `{"model_remains":[
				{"model_name":"general","current_interval_remaining_percent":75,"start_time":1893456000,"end_time":1893474000,
				 "current_weekly_status":2,"weekly_end_time":1894060800000},
				{"model_name":"other","current_interval_remaining_percent":50,"current_weekly_status":3,"weekly_end_time":1894060800}
			]}`)
		default:
			t.Errorf("unexpected MiniMax path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}
}

func checkMiniMaxPicker(t *testing.T, response map[string]any) {
	t.Helper()
	var index pingWindowIndex
	index.remember("minimax-code", "account", response)
	keys := index.visible("account")
	if len(keys) != 2 || !slices.Contains(keys, "5 hours") || !slices.Contains(keys, "7 days") {
		t.Fatalf("reset picker = %q, want only interval and weekly windows", keys)
	}
}

func TestMiniMaxPlanResetPicker(t *testing.T) {
	ctx := context.WithValue(t.Context(), usageScopeKey{}, &usageScope{client: mockMiniMaxPlan(t, false)})
	res := fetchMiniMaxCodeUsage(ctx, "minimax-code", "test-token", "42")
	checkMiniMaxPicker(t, res.toResponse())
	for key, want := range map[string]reactiveObservation{
		"5 hours": {remaining: 75, resetAt: "2030-01-01T05:00:00Z"},
		"7 days":  {remaining: 0, resetAt: "2030-01-08T00:00:00Z"},
	} {
		if got := genericObservation(res.quotas, key); got != want {
			t.Errorf("%s observation = %+v, want %+v", key, got, want)
		}
	}
	row, _ := res.quotas["5 hours"].(map[string]any)
	if row["name"] != "5 hours" || row["used"] != 25.0 || row["total"] != 100.0 || row["remaining"] != 75.0 || row["remainingPercentage"] != 75.0 {
		t.Error("interval must expose the dashboard percentage row")
	}
	if row, ok := res.quotas["Other · Allowance"].(map[string]any); !ok || row["resetAt"] != nil {
		t.Error("an allowance without an end time should display without a reset")
	}
}

func TestMiniMaxReactiveLease(t *testing.T) {
	dir := t.TempDir()
	lease, err := json.Marshal(map[string]any{"mcodeDataDir": dir})
	if err != nil {
		t.Fatal(err)
	}
	chatH, repo, cleanup := newReactiveAdapterEnv(t)
	defer cleanup()
	prev := borrowMiniMaxLease
	t.Cleanup(func() { borrowMiniMaxLease = prev })
	d := NewDashboardReactiveDeps(chatH)
	for _, tc := range []struct {
		id, data       string
		borrow, lookup bool
	}{
		{"directory-only", string(lease), true, true},
		{"tokenless", `{"providerSpecificData":{"realUserID":"42"}}`, true, false},
		{"stored", `{"accessToken":"test-token","providerSpecificData":{"realUserID":"42"}}`, false, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			chatH.Client = mockMiniMaxPlan(t, tc.lookup)
			borrowed := false
			borrowMiniMaxLease = func(_ context.Context, data map[string]any) (string, bool) {
				if tc.lookup {
					if got, err := mcodelease.ResolveDataDir(data); err != nil || got != filepath.Clean(dir) {
						t.Fatal("broker did not select the connection's desktop directory")
					}
				}
				borrowed = true
				return "test-token", true
			}
			if err := repo.CreateProviderConnectionFull(t.Context(), tc.id, "minimax-code", "mcode-lease", tc.id, nil, tc.data); err != nil {
				t.Fatal(err)
			}
			ctx := d.ScopeReactiveTick(t.Context())
			now := time.Unix(1893456000, 0)
			got, err := d.observe(ctx, "minimax-code", tc.id, "5 hours", now)
			if err != nil {
				t.Fatal(err)
			}
			if got.remaining != 75 || got.resetAt != "2030-01-01T05:00:00Z" || borrowed != tc.borrow {
				t.Errorf("observation = %+v, borrowed = %t, want real interval and borrowed = %t", got, borrowed, tc.borrow)
			}
			read := d.readAccount(ctx, "minimax-code", tc.id, now)
			checkMiniMaxPicker(t, map[string]any{"quotas": read.quotas})
			conn, err := repo.GetProviderConnectionByID(tc.id)
			if err != nil || conn == nil || conn.Data != tc.data {
				t.Fatal("reactive usage must preserve the stored connection")
			}
		})
	}
}
