package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/autoclawcheckin"
	"9router/proxy/internal/proxy/oauth"
)

func waitForRefreshLockHolder(id string) error {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var buf [64 << 10]byte
		n := runtime.Stack(buf[:], true)
		if strings.Contains(string(buf[:n]), "WithRefreshLock") && strings.Contains(string(buf[:n]), "refreshAutoClawCheckinToken") {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for refreshAutoClawCheckinToken to block on refresh lock %q", id)
}

func writeAutoClawJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func autoClawCardJSON(claimStatus string, claimed, claimable float64) map[string]any {
	return map[string]any{
		"code": 0,
		"data": map[string]any{
			"biz_date":               "2026-12-13",
			"card_visible":           true,
			"claim_status":           claimStatus,
			"total_claimable_amount": claimable,
			"claimed_amount":         claimed,
			"daily":                  map[string]any{"amount": float64(200)},
		},
	}
}

// withAutoClawCheckinUpstream points the identity gateway at a fake and
// restores it after the test.
func withAutoClawCheckinUpstream(t *testing.T, srv *httptest.Server) {
	t.Helper()
	prev := autoclawUsageOrigin
	autoclawUsageOrigin = srv.URL
	t.Cleanup(func() { autoclawUsageOrigin = prev })
}

func autoClawTestAccount() autoclawcheckin.Account {
	return autoclawcheckin.Account{
		Provider: "autoclaw", ID: "c1", Name: "backupheva@gmail.com",
		Token: "Bearer tok-test", DeviceID: "dev-1", AppKey: "key-1",
	}
}

func TestAutoClawCheckinClaimsUnclaimedCard(t *testing.T) {
	var userInfo, cardReads, claims int
	var sawSign, sawDevice string
	mux := http.NewServeMux()
	mux.HandleFunc("/userapi/v1/user-info", func(w http.ResponseWriter, r *http.Request) {
		userInfo++
		sawSign = r.Header.Get("X-Auth-Sign")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawDevice, _ = body["device_id"].(string)
		writeAutoClawJSON(w, map[string]any{"code": 0, "data": map[string]any{}})
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/card", func(w http.ResponseWriter, r *http.Request) {
		cardReads++
		if r.Header.Get("X-Request-ID") == "" {
			t.Error("card read missing X-Request-ID")
		}
		if cardReads == 1 {
			writeAutoClawJSON(w, autoClawCardJSON("unclaimed", 0, 200))
			return
		}
		writeAutoClawJSON(w, autoClawCardJSON("claimed", 200, 0))
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/claim", func(w http.ResponseWriter, r *http.Request) {
		claims++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id, _ := body["client_request_id"].(string); id == "" {
			t.Error("claim missing client_request_id")
		}
		writeAutoClawJSON(w, map[string]any{
			"code": 0,
			"data": map[string]any{"result": "success", "claimed_amount": float64(200), "biz_date": "2026-12-13"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	withAutoClawCheckinUpstream(t, srv)

	h := &DashboardHandler{}
	res := h.CheckAutoClaw(context.Background(), autoClawTestAccount())
	if res.Outcome != autoclawcheckin.OutcomeClaimed || res.Credit != 200 {
		t.Fatalf("got (%q,%v,%q), want (claimed,200)", res.Outcome, res.Credit, res.Message)
	}
	if userInfo != 1 || claims != 1 || cardReads != 2 {
		t.Fatalf("userInfo=%d claims=%d cardReads=%d, want 1/1/2", userInfo, claims, cardReads)
	}
	if sawSign == "" {
		t.Error("user-info carried no X-Auth-Sign")
	}
	if sawDevice != "dev-1" {
		t.Errorf("user-info device_id = %q, want dev-1", sawDevice)
	}
}

func TestAutoClawCheckinAlreadyClaimedSkipsClaim(t *testing.T) {
	var claims int
	mux := http.NewServeMux()
	mux.HandleFunc("/userapi/v1/user-info", func(w http.ResponseWriter, r *http.Request) {
		writeAutoClawJSON(w, map[string]any{"code": 0})
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/card", func(w http.ResponseWriter, r *http.Request) {
		writeAutoClawJSON(w, autoClawCardJSON("claimed", 200, 0))
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/claim", func(w http.ResponseWriter, r *http.Request) {
		claims++
		writeAutoClawJSON(w, map[string]any{"code": 0})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	withAutoClawCheckinUpstream(t, srv)

	res := (&DashboardHandler{}).CheckAutoClaw(context.Background(), autoClawTestAccount())
	if res.Outcome != autoclawcheckin.OutcomeDone || res.Credit != 200 || claims != 0 {
		t.Fatalf("got (%q,%v) claims=%d, want (done,200) claims=0", res.Outcome, res.Credit, claims)
	}
}

func TestAutoClawCheckinHiddenCardIsInactive(t *testing.T) {
	var claims int
	mux := http.NewServeMux()
	mux.HandleFunc("/userapi/v1/user-info", func(w http.ResponseWriter, r *http.Request) {
		writeAutoClawJSON(w, map[string]any{"code": 0})
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/card", func(w http.ResponseWriter, r *http.Request) {
		writeAutoClawJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"biz_date": "2026-12-13", "card_visible": false, "claim_status": "unclaimed",
		}})
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/claim", func(w http.ResponseWriter, r *http.Request) {
		claims++
		writeAutoClawJSON(w, map[string]any{"code": 0})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	withAutoClawCheckinUpstream(t, srv)

	res := (&DashboardHandler{}).CheckAutoClaw(context.Background(), autoClawTestAccount())
	if res.Outcome != autoclawcheckin.OutcomeInactive || claims != 0 {
		t.Fatalf("got %q claims=%d, want (inactive,0)", res.Outcome, claims)
	}
}

func TestEvaluateAutoClawCheckinClaim(t *testing.T) {
	cases := []struct {
		name    string
		body    map[string]any
		status  int
		outcome autoclawcheckin.Outcome
		credit  float64
		wantErr bool
	}{
		{"success", map[string]any{"code": float64(0), "data": map[string]any{"result": "success", "claimed_amount": float64(200)}}, 200, autoclawcheckin.OutcomeClaimed, 200, false},
		{"partial", map[string]any{"code": float64(0), "data": map[string]any{"result": "partial_success", "claimed_amount": float64(50)}}, 200, autoclawcheckin.OutcomeClaimed, 50, false},
		{"already", map[string]any{"code": float64(650304)}, 200, autoclawcheckin.OutcomeDone, 0, false},
		{"not_eligible", map[string]any{"code": float64(650301)}, 200, autoclawcheckin.OutcomeIneligible, 0, false},
		{"identity", map[string]any{"code": float64(650303)}, 200, autoclawcheckin.OutcomeIneligible, 0, false},
		{"processing", map[string]any{"code": float64(650302)}, 200, autoclawcheckin.OutcomeDone, 0, false},
		{"unauth_code", map[string]any{"code": float64(41004)}, 200, "", 0, true},
		{"http401", map[string]any{"code": float64(0)}, 401, "", 0, true},
		{"nil_body", nil, 200, "", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, credit, err := evaluateAutoClawCheckinClaim(tc.body, tc.status)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if outcome != tc.outcome || credit != tc.credit {
				t.Errorf("got (%q,%v), want (%q,%v)", outcome, credit, tc.outcome, tc.credit)
			}
		})
	}
}

func TestParseAutoClawCard(t *testing.T) {
	if parseAutoClawCard(nil) != nil {
		t.Error("nil data should parse to no card")
	}
	hidden := &autoclawCardData{CardVisible: false, ClaimStatus: "unclaimed"}
	if parseAutoClawCard(hidden) != nil {
		t.Error("hidden card should parse to no card")
	}
	visible := &autoclawCardData{CardVisible: true, ClaimStatus: "weird", TotalClaimable: 200}
	c := parseAutoClawCard(visible)
	if c == nil || c.ClaimStatus != "unclaimed" {
		t.Errorf("unknown status should normalise to unclaimed: %+v", c)
	}
}

func TestAutoClawCheckinRefreshesOn401(t *testing.T) {
	repo, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)
	stored := `{"accessToken":"Bearer tok-stale","apiKey":"rt-old|dev-1|key-1","refreshToken":"rt-old","providerSpecificData":{"deviceId":"dev-1"}}`
	if err := repo.CreateProviderConnectionFull(context.Background(), "c1", "autoclaw", "oauth", "backupheva@gmail.com", nil, stored); err != nil {
		t.Fatalf("create connection: %v", err)
	}
	var refreshCalls int
	registerStubRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
		refreshCalls++
		return &oauth.TokenResult{AccessToken: "Bearer tok-new", RefreshToken: "rt-new", ExpiresIn: 72000}, nil
	})

	var cardReads int
	mux := http.NewServeMux()
	mux.HandleFunc("/userapi/v1/user-info", func(w http.ResponseWriter, r *http.Request) {
		writeAutoClawJSON(w, map[string]any{"code": 0})
	})
	mux.HandleFunc("/asset-operation/api/v1/checkin/card", func(w http.ResponseWriter, r *http.Request) {
		cardReads++
		if r.Header.Get("Authorization") == "Bearer tok-test" {
			w.WriteHeader(http.StatusUnauthorized)
			writeAutoClawJSON(w, map[string]any{"code": 41004})
			return
		}
		writeAutoClawJSON(w, autoClawCardJSON("claimed", 200, 0))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	withAutoClawCheckinUpstream(t, srv)

	h := &DashboardHandler{Repo: repo}
	res := h.CheckAutoClaw(context.Background(), autoClawTestAccount())
	if res.Outcome != autoclawcheckin.OutcomeDone {
		t.Fatalf("got (%q,%q), want done after refresh", res.Outcome, res.Message)
	}
	if refreshCalls != 1 {
		t.Fatalf("refresh called %d times, want 1", refreshCalls)
	}
	if cardReads < 2 {
		t.Fatalf("card read %d times, want at least 2 (before and after refresh)", cardReads)
	}
	// The rotated pair must land in the executor's triple format so the next
	// chat turn spends the new refresh token, not the revoked one.
	conn, err := h.Repo.GetProviderConnectionByID("c1")
	if err != nil || conn == nil {
		t.Fatalf("load connection: %v", err)
	}
	if !strings.Contains(conn.Data, `"rt-new|dev-1|key-1"`) {
		t.Errorf("stored credential not rotated in triple format: %s", conn.Data)
	}
	if !strings.Contains(conn.Data, `"Bearer tok-new"`) {
		t.Errorf("stored access token not rotated: %s", conn.Data)
	}
}

func TestAutoClawCheckinRefreshLockProxyAndCAS(t *testing.T) {
	t.Run("adopts already-fresh token under refresh lock", func(t *testing.T) {
		oauth.ResetRefreshCache()
		t.Cleanup(oauth.ResetRefreshCache)
		repo, cleanup := setupTestDB(t)
		t.Cleanup(cleanup)
		stored := `{"accessToken":"Bearer tok-stale","apiKey":"rt-old|dev-1|key-1","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev-1"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "c-lock", "autoclaw", "oauth", "c-lock", nil, stored); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		registerStubRefresher(t, "autoclaw", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			calls.Add(1)
			return &oauth.TokenResult{AccessToken: "Bearer tok-from-refresher", RefreshToken: "rt-new", ExpiresIn: 3600}, nil
		})
		h := &DashboardHandler{Repo: repo}
		done := make(chan struct{})
		var gotToken string
		var gotErr error
		err := oauth.WithRefreshLock("c-lock", func() error {
			go func() {
				defer close(done)
				gotToken, gotErr = h.refreshAutoClawCheckinToken(t.Context(), autoclawcheckin.Account{
					Provider: "autoclaw", ID: "c-lock", Token: "Bearer tok-stale", DeviceID: "dev-1", AppKey: "key-1",
				})
			}()
			if err := waitForRefreshLockHolder("c-lock"); err != nil {
				return err
			}
			// Simulate another caller finishing rotation before releasing the lock.
			return repo.UpdateConnectionData(t.Context(), "c-lock", `{"accessToken":"Bearer tok-fresh","apiKey":"rt-fresh|dev-1|key-1","refreshToken":"rt-fresh","expiresAt":"2099-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev-1"}}`)
		})
		if err != nil {
			t.Fatal(err)
		}
		<-done
		if gotErr != nil || gotToken != "Bearer tok-fresh" || calls.Load() != 0 {
			t.Fatalf("expected adopted fresh token without refresher call: token=%q err=%v calls=%d", gotToken, gotErr, calls.Load())
		}
	})

	t.Run("uses scoped proxy client and fails closed when proxy unavailable or ChatH nil", func(t *testing.T) {
		oauth.ResetRefreshCache()
		t.Cleanup(oauth.ResetRefreshCache)
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer proxySrv.Close()

		// Case 1: valid connection proxy via ChatH.OAuthClient
		chatH, repo, cleanup := newReactiveAdapterEnv(t)
		defer cleanup()
		stored := `{"accessToken":"Bearer tok-stale","apiKey":"rt-old|dev-1|key-1","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev-1","connectionProxyEnabled":true,"connectionProxyUrl":"` + proxySrv.URL + `"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "c-proxy", "autoclaw", "oauth", "c-proxy", nil, stored); err != nil {
			t.Fatal(err)
		}
		var sawProxyClient bool
		registerStubRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			if p.Client != nil && p.Client.Transport != nil {
				sawProxyClient = true
			}
			return &oauth.TokenResult{AccessToken: "Bearer tok-new", RefreshToken: "rt-new", ExpiresIn: 3600}, nil
		})
		dash := NewDashboardHandler(repo)
		dash.ChatH = chatH
		tok, err := dash.refreshAutoClawCheckinToken(t.Context(), autoclawcheckin.Account{
			Provider: "autoclaw", ID: "c-proxy", Token: "Bearer tok-stale", DeviceID: "dev-1", AppKey: "key-1",
		})
		if err != nil || tok != "Bearer tok-new" || !sawProxyClient {
			t.Fatalf("expected scoped proxy client refresh: tok=%q sawProxy=%v err=%v", tok, sawProxyClient, err)
		}

		// Case 2: proxyPoolId set with ChatH == nil fails closed without calling refresher.
		pooled := `{"accessToken":"Bearer tok-stale","apiKey":"rt-old|dev-1|key-1","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev-1","proxyPoolId":"pool-1"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "c-nil-chat", "autoclaw", "oauth", "c-nil-chat", nil, pooled); err != nil {
			t.Fatal(err)
		}
		var nilChatCalls atomic.Int32
		registerStubRefresher(t, "autoclaw", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			nilChatCalls.Add(1)
			return &oauth.TokenResult{AccessToken: "Bearer leak", RefreshToken: "rt-leak", ExpiresIn: 3600}, nil
		})
		dashNoChat := NewDashboardHandler(repo)
		if tok, err := dashNoChat.refreshAutoClawCheckinToken(t.Context(), autoclawcheckin.Account{
			Provider: "autoclaw", ID: "c-nil-chat", Token: "Bearer tok-stale", DeviceID: "dev-1", AppKey: "key-1",
		}); err == nil || tok != "" || nilChatCalls.Load() != 0 {
			t.Fatalf("expected fail-closed with proxyPoolId and nil ChatH: tok=%q err=%v calls=%d", tok, err, nilChatCalls.Load())
		}

		// Case 3: broken proxy with ChatH present fails closed without calling refresher.
		broken := `{"accessToken":"Bearer tok-stale","apiKey":"rt-old|dev-1|key-1","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev-1","connectionProxyEnabled":true,"connectionProxyUrl":"invalid"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "c-bad-proxy", "autoclaw", "oauth", "c-bad-proxy", nil, broken); err != nil {
			t.Fatal(err)
		}
		if tok, err := dash.refreshAutoClawCheckinToken(t.Context(), autoclawcheckin.Account{
			Provider: "autoclaw", ID: "c-bad-proxy", Token: "Bearer tok-stale", DeviceID: "dev-1", AppKey: "key-1",
		}); err == nil || tok != "" || nilChatCalls.Load() != 0 {
			t.Fatalf("expected fail-closed with invalid proxy: tok=%q err=%v calls=%d", tok, err, nilChatCalls.Load())
		}
		// An unbound connection can still inherit a provider-level pool.
		if err := repo.UpdateSettingsRaw(map[string]any{
			"providerStrategies": map[string]any{"autoclaw": map[string]any{"proxyPoolId": "pool-2"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := repo.UpdateConnectionData(t.Context(), "c-nil-chat", `{"accessToken":"stale","refreshToken":"grant"}`); err != nil {
			t.Fatal(err)
		}
		if tok, err := dashNoChat.refreshAutoClawCheckinToken(t.Context(), autoclawcheckin.Account{
			Provider: "autoclaw", ID: "c-nil-chat", Token: "stale",
		}); err == nil || tok != "" || nilChatCalls.Load() != 0 {
			t.Fatalf("expected fail-closed with provider pool and nil ChatH: err=%v calls=%d", err, nilChatCalls.Load())
		}
	})

	t.Run("rejects CAS write on concurrent reconnect", func(t *testing.T) {
		oauth.ResetRefreshCache()
		t.Cleanup(oauth.ResetRefreshCache)
		repo, cleanup := setupTestDB(t)
		t.Cleanup(cleanup)
		stored := `{"accessToken":"Bearer tok-stale","apiKey":"rt-old|dev-1|key-1","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"deviceId":"dev-1"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "c-cas", "autoclaw", "oauth", "c-cas", nil, stored); err != nil {
			t.Fatal(err)
		}
		registerStubRefresher(t, "autoclaw", func(ctx context.Context, _ *oauth.Params) (*oauth.TokenResult, error) {
			if err := repo.UpdateConnectionData(ctx, "c-cas", `{"accessToken":"Bearer reconnected","apiKey":"rt-reconnected|dev-1|key-1","refreshToken":"rt-reconnected"}`); err != nil {
				return nil, err
			}
			return &oauth.TokenResult{AccessToken: "Bearer stale-rot", RefreshToken: "rt-stale-rot", ExpiresIn: 3600}, nil
		})
		dash := NewDashboardHandler(repo)
		if tok, err := dash.refreshAutoClawCheckinToken(t.Context(), autoclawcheckin.Account{
			Provider: "autoclaw", ID: "c-cas", Token: "Bearer tok-stale", DeviceID: "dev-1", AppKey: "key-1",
		}); err == nil || tok != "" {
			t.Fatalf("expected CAS error on concurrent reconnect: tok=%q err=%v", tok, err)
		}
		row, err := repo.GetProviderConnectionByID("c-cas")
		if err != nil || row == nil || !strings.Contains(row.Data, "rt-reconnected") {
			t.Fatalf("concurrent reconnect overwritten: err=%v data=%q", err, row.Data)
		}
	})
}
