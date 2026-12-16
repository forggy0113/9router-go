package chat

import (
	"9router/proxy/internal/acp/agy"
	"9router/proxy/internal/proxy/executor"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/handlerutil"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy"
	"9router/proxy/internal/proxy/oauth"
	"9router/proxy/internal/vault"
)

func TestResolveACPCredentialsCopyMode(t *testing.T) {
	h := &ChatHandler{}
	connData := map[string]any{
		"accessToken":  "copied-access",
		"refreshToken": "copied-refresh",
		"expiresAt":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	access, refresh, expiry, err := h.resolveACPCredentials(context.Background(), connData, "conn-self")
	if err != nil {
		t.Fatal(err)
	}
	if access != "copied-access" || refresh != "copied-refresh" || expiry.IsZero() {
		t.Fatalf("copy mode returned %q/%q/%v", access, refresh, expiry)
	}
}

// Regression: the request path marshals ConnectionData, which has no
// refreshToken field. A Google-login agy-acp connection stores its tokens in
// the DB row; copy mode must read them from there instead of failing with
// errNoACPCredentials (HTTP 502 on every turn after dashboard login).
func TestResolveACPCredentialsFromStoredRow(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	repo := db.NewRepo(database)
	h := &ChatHandler{Repo: repo}

	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	data, _ := json.Marshal(map[string]any{
		"accessToken":  "stored-access",
		"refreshToken": "stored-refresh",
		"expiresAt":    expiry,
		"apiKey":       "stored-access",
	})
	if err := repo.CreateProviderConnectionFull(context.Background(), "agcpy-own", "agy-acp", "oauth", "own", nil, string(data)); err != nil {
		t.Fatal(err)
	}
	// Exactly what fallback.go hands down: ConnectionData minus refreshToken.
	requestPath := map[string]any{"apiKey": "stored-access", "accessToken": "stored-access"}
	access, refresh, gotExpiry, err := h.resolveACPCredentials(context.Background(), requestPath, "agcpy-own")
	if err != nil {
		t.Fatalf("stored-row copy mode failed: %v", err)
	}
	if access != "stored-access" || refresh != "stored-refresh" || gotExpiry.IsZero() {
		t.Fatalf("stored-row copy mode returned %q/%q/%v", access, refresh, gotExpiry)
	}
}

func TestResolveACPCredentialsNoTokensAnywhere(t *testing.T) {
	h := &ChatHandler{}
	_, _, _, err := h.resolveACPCredentials(context.Background(), map[string]any{"accessToken": "only-access"}, "conn-x")
	if err == nil {
		t.Fatal("expected error when no refresh token exists anywhere")
	}
}

func TestResolveACPCredentialsReferenceMode(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	repo := db.NewRepo(database)
	h := &ChatHandler{Repo: repo}

	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	data, _ := json.Marshal(map[string]any{
		"accessToken":  "source-access",
		"refreshToken": "source-refresh",
		"expiresAt":    expiry,
		"apiKey":       "source-access",
	})
	if err := repo.CreateProviderConnectionFull(context.Background(), "ag-source", "antigravity", "oauth", "source", nil, string(data)); err != nil {
		t.Fatal(err)
	}
	// Source has a non-expired token so no network refresh is attempted.
	connData := map[string]any{"sourceConnection": "ag-source"}
	access, refresh, gotExpiry, err := h.resolveACPCredentials(context.Background(), connData, "agcpy-1")
	if err != nil {
		t.Fatal(err)
	}
	if access != "source-access" || refresh != "source-refresh" {
		t.Fatalf("reference mode returned %q/%q", access, refresh)
	}
	if gotExpiry.IsZero() {
		t.Fatal("reference mode returned zero expiry")
	}
}

func TestResolveACPCredentialsWrongProvider(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	repo := db.NewRepo(database)
	h := &ChatHandler{Repo: repo}
	data, _ := json.Marshal(map[string]any{"accessToken": "a", "refreshToken": "r"})
	if err := repo.CreateProviderConnectionFull(context.Background(), "other", "openai", "oauth", "other", nil, string(data)); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := h.resolveACPCredentials(context.Background(), map[string]any{"sourceConnection": "other"}, "agcpy-2")
	if err == nil {
		t.Fatal("expected error for non-antigravity source")
	}
}

func registerMockOAuthRefresher(t *testing.T, provider string, fn oauth.Refresher) {
	t.Helper()
	oauth.ResetRefreshCache()
	oauth.ResetRefreshSlots()
	prev := oauth.Get(provider)
	oauth.Register(provider, fn)
	t.Cleanup(func() {
		oauth.ResetRefreshCache()
		oauth.ResetRefreshSlots()
		if prev != nil {
			oauth.Register(provider, prev)
			return
		}
		oauth.Unregister(provider)
	})
}

func TestResolveACPCredentialsReferenceModeRefreshesAndReturnsRotatedGrant(t *testing.T) {
	registerMockOAuthRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		return &oauth.TokenResult{
			AccessToken:  "rotated-src-at",
			RefreshToken: "rotated-src-rt",
			ExpiresIn:    3600,
		}, nil
	})

	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	v, err := vault.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatalf("build vault: %v", err)
	}
	repo := db.NewRepo(database)
	repo.SetVault(v)
	h := NewChatHandler(repo)

	pastExpiry := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	data, _ := json.Marshal(map[string]any{
		"accessToken":  "expired-src-at",
		"refreshToken": "initial-src-rt",
		"expiresAt":    pastExpiry,
		"apiKey":       "expired-src-at",
	})
	if err := repo.CreateProviderConnectionFull(context.Background(), "ag-source", "antigravity", "oauth", "source", nil, string(data)); err != nil {
		t.Fatal(err)
	}

	access, refresh, gotExpiry, err := h.resolveACPCredentials(context.Background(), map[string]any{"sourceConnection": "ag-source"}, "agcpy-ref")
	if err != nil {
		t.Fatalf("resolveACPCredentials reference refresh failed: %v", err)
	}
	if access != "rotated-src-at" {
		t.Fatalf("expected rotated access token (len=%d)", len(access))
	}
	if refresh != "rotated-src-rt" {
		t.Fatalf("expected rotated refresh token instead of stale single-use grant (len=%d)", len(refresh))
	}
	if !gotExpiry.After(time.Now().Add(30 * time.Minute)) {
		t.Fatalf("expected refreshed future expiry, got %v", gotExpiry)
	}
}

func TestResolveACPCredentialsOwnRowRefreshesWhenExpired(t *testing.T) {
	registerMockOAuthRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		return &oauth.TokenResult{
			AccessToken:  "rotated-own-at",
			RefreshToken: "rotated-own-rt",
			ExpiresIn:    3600,
		}, nil
	})

	database, cleanup := setupChatTestDB(t)
	t.Cleanup(cleanup)
	v, err := vault.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatalf("build vault: %v", err)
	}
	repo := db.NewRepo(database)
	repo.SetVault(v)
	h := NewChatHandler(repo)

	pastExpiry := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	data, _ := json.Marshal(map[string]any{
		"accessToken":  "expired-own-at",
		"refreshToken": "initial-own-rt",
		"expiresAt":    pastExpiry,
		"apiKey":       "expired-own-at",
	})
	if err := repo.CreateProviderConnectionFull(context.Background(), "agcpy-exp", "agy-acp", "oauth", "own-expired", nil, string(data)); err != nil {
		t.Fatal(err)
	}

	requestPath := map[string]any{"apiKey": "expired-own-at", "accessToken": "expired-own-at"}
	access, refresh, gotExpiry, err := h.resolveACPCredentials(context.Background(), requestPath, "agcpy-exp")
	if err != nil {
		t.Fatalf("resolveACPCredentials own-row refresh failed: %v", err)
	}
	if access != "rotated-own-at" {
		t.Fatalf("expected rotated own access token (len=%d)", len(access))
	}
	if refresh != "rotated-own-rt" {
		t.Fatalf("expected rotated own refresh token (len=%d)", len(refresh))
	}
	if !gotExpiry.After(time.Now().Add(30 * time.Minute)) {
		t.Fatalf("expected refreshed own future expiry, got %v", gotExpiry)
	}
}

func TestPingRejectsMalformedACPSourceWithoutLeakingCredentials(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	data := `{"sourceConnection":123,"accessToken":"inline-secret"}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
		t.Fatal(err)
	}
	_, _, err := NewChatHandler(repo).GetBestConnectionWithContext(handlerutil.WithProbeContext(t.Context()), "agy-acp", "acp", nil, "gemini-2.5-flash")
	if err == nil || strings.Contains(err.Error(), "inline-secret") {
		t.Fatal("malformed source must fail without returning credentials")
	}
}

func TestACPMalformedReferenceNeverUsesInline(t *testing.T) {
	h := &ChatHandler{}
	for _, bad := range []any{123, true, nil, "", "   ", []any{"src"}} {
		for _, nested := range []bool{true, false} {
			data := map[string]any{"accessToken": "inline", "refreshToken": "grant"}
			if nested {
				data["providerSpecificData"] = map[string]any{"sourceConnection": bad}
			} else {
				data["sourceConnection"] = bad
			}
			if access, _, _, err := h.resolveACPCredentials(t.Context(), data, "acp"); err == nil || access != "" {
				t.Errorf("accepted malformed reference %v, nested=%t", bad, nested)
			}
		}
	}
}

func TestPingForwardsACPSource(t *testing.T) {
	for _, tc := range []struct{ name, references, want string }{
		{"top level", `"sourceConnection":"top"`, "top"},
		{"nested", `"providerSpecificData":{"sourceConnection":"nested"}`, "nested"},
		{"top level wins", `"sourceConnection":"top","providerSpecificData":{"sourceConnection":"nested"}`, "top"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			repo := db.NewRepo(database)
			for _, id := range []string{"top", "nested"} {
				data := `{"accessToken":"old","refreshToken":"` + id + `","expiresAt":"2000-01-01T00:00:00Z"}`
				if err := repo.CreateProviderConnectionFull(t.Context(), id, "antigravity", "oauth", id, nil, data); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"accessToken":"inline","refreshToken":"inline-grant","expiresAt":"2000-01-01T00:00:00Z",`+tc.references+`}`); err != nil {
				t.Fatal(err)
			}
			registerMockOAuthRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				t.Error("refreshed expired inline credentials on a referenced connection")
				return nil, errors.New("wrong account")
			})
			// Stop at the executor's source refresh, before it can launch the CLI.
			var grant string
			registerMockOAuthRefresher(t, "antigravity", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				grant = p.RefreshToken
				return nil, errors.New("stop before CLI")
			})
			body := []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`)
			err := NewChatHandler(repo).PingConnection(t.Context(), "agy-acp", "gemini-2.5-flash", "acp", body)
			if err == nil || grant != tc.want {
				t.Fatalf("refreshed %q, want %q; ping error: %v", grant, tc.want, err)
			}
		})
	}
}

func TestACPSourceChangeDuringOAuthDropsCredentials(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	ctx := handlerutil.WithProbeContext(t.Context())
	if err := repo.CreateProviderConnectionFull(ctx, "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"A"}`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B"} {
		if err := repo.CreateProviderConnectionFull(ctx, id, "antigravity", "oauth", id, nil, `{"accessToken":"old","refreshToken":"`+id+`","expiresAt":"2000-01-01T00:00:00Z"}`); err != nil {
			t.Fatal(err)
		}
	}
	h := NewChatHandler(repo)
	ctx, err := h.BindPingTarget(ctx, "agy-acp", "acp")
	if err != nil {
		t.Fatal(err)
	}
	var grant string
	registerMockOAuthRefresher(t, "antigravity", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
		grant = p.RefreshToken
		if err := repo.UpdateProviderConnection("acp", "acp", nil, true, `{"sourceConnection":"B"}`); err != nil {
			t.Fatal(err)
		}
		return &oauth.TokenResult{AccessToken: "new", RefreshToken: "rotated", ExpiresIn: 3600}, nil
	})
	access, refresh, _, err := h.acpTurnCredentials(ctx, nil, "acp")
	if !errors.Is(err, ErrPingNotSent) || access != "" || refresh != "" || grant != "A" {
		t.Fatalf("source change during refresh: rejected=%t, grant=%q, err=%v", access == "" && refresh == "", grant, err)
	}
}

func TestACPRefreshRejectsNewReference(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	data := `{"sourceConnection":"src","accessToken":"old","refreshToken":"inline","expiresAt":"2000-01-01T00:00:00Z"}`
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
		t.Fatal(err)
	}
	registerMockOAuthRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		t.Error("exchanged stale inline grant after source changed")
		return nil, errors.New("wrong account")
	})
	h := NewChatHandler(repo)
	if _, _, err := h.RefreshOAuthForClient(t.Context(), h.Client, "acp", "old"); err == nil {
		t.Error("accepted stale inline refresh")
	}
	if _, _, err := h.ForceRefreshOAuthToken("acp"); err == nil {
		t.Error("accepted stale forced refresh")
	}
}

func TestResolveACPCredentialsPingScopedSource(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	repo := db.NewRepo(database)
	pool, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "src", ProxyURL: "http://127.0.0.1:1", Type: "http", StrictProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	h := NewChatHandler(repo)
	calls := 0
	registerMockOAuthRefresher(t, "antigravity", func(ctx context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
		calls++
		if !handlerutil.IsProbeContext(ctx) || p.Client == h.Client || !proxy.ForbidsDirectReplay(p.Client) {
			t.Error("source refresh lost probe context or strict egress")
		}
		return &oauth.TokenResult{AccessToken: "new", RefreshToken: "rotated", ExpiresIn: 3600}, nil
	})
	ctx := handlerutil.WithProbeContext(t.Context())
	for _, id := range []string{"missing", pool["id"].(string)} {
		data := `{"accessToken":"old","refreshToken":"grant-` + id + `","expiresAt":"2020-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + id + `"}}`
		if err := repo.CreateProviderConnectionFull(ctx, id, "antigravity", "oauth", id, nil, data); err != nil {
			t.Fatal(err)
		}
		access, grant, _, err := h.resolveACPCredentials(ctx, map[string]any{"sourceConnection": id}, "acp")
		if id == "missing" {
			if err == nil || calls != 0 {
				t.Error("missing source proxy reached OAuth")
			}
		} else if err != nil || calls != 1 || access != "new" || grant != "rotated" {
			t.Errorf("scoped source refresh: calls=%d err=%v", calls, err)
		}
	}
	id := pool["id"].(string)
	if _, err := database.Exec(`UPDATE providerConnections SET isActive = 0 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := h.resolveACPCredentials(ctx, map[string]any{"sourceConnection": id}, "acp"); err == nil {
		t.Error("ping accepted a disabled source")
	}
}

func TestACPInlineRefreshCannotOverwriteNewReference(t *testing.T) {
	for _, mode := range []string{"lazy", "forced"} {
		t.Run(mode, func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			repo := db.NewRepo(database)
			h := NewChatHandler(repo)
			data := `{"accessToken":"old","refreshToken":"inline-` + mode + `","expiresAt":"2000-01-01T00:00:00Z"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
				t.Fatal(err)
			}
			const edit = `{"providerSpecificData":{"sourceConnection":"B"}}`
			registerMockOAuthRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				if err := repo.UpdateProviderConnection("acp", "acp", nil, true, edit); err != nil {
					t.Fatal(err)
				}
				return &oauth.TokenResult{AccessToken: "new", RefreshToken: "rotated", ExpiresIn: 3600}, nil
			})
			var err error
			if mode == "lazy" {
				_, _, err = h.RefreshOAuthForClient(t.Context(), h.Client, "acp", "old")
			} else {
				_, _, err = h.ForceRefreshOAuthToken("acp")
			}
			conn, readErr := repo.GetProviderConnectionByID("acp")
			if err == nil || readErr != nil || conn == nil || conn.Data != edit {
				t.Errorf("stale refresh accepted or operator edit lost: refresh=%v read=%v", err, readErr)
			}
		})
	}
}

// The worker manager evaluates Done when it enters its queue select.
type acpQueueContext struct {
	context.Context
	onQueue func()
}

func (c *acpQueueContext) Done() <-chan struct{} {
	if f := c.onQueue; f != nil {
		c.onQueue = nil
		f()
	}
	return c.Context.Done()
}

func TestACPRechecksSourceAfterWorkerQueue(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	repo := db.NewRepo(database)
	h := NewChatHandler(repo)
	if err := repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"A"}`); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderConnectionFull(t.Context(), "A", "antigravity", "oauth", "A", nil, `{"accessToken":"old","refreshToken":"old"}`); err != nil {
		t.Fatal(err)
	}
	ctx, err := h.BindPingTarget(t.Context(), "agy-acp", "acp")
	if err != nil {
		t.Fatal(err)
	}
	var unblock func()
	for i := range 4 {
		release, err := agy.DefaultManager().Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			unblock = sync.OnceFunc(release)
			defer unblock()
		} else {
			defer release()
		}
	}
	queued := &acpQueueContext{Context: proxy.WithoutReplay(ctx), onQueue: func() {
		if err := repo.UpdateProviderConnection("acp", "acp", nil, true, `{"sourceConnection":"B"}`); err != nil {
			t.Fatal(err)
		}
		unblock()
	}}
	var stale bool
	err = executor.ForwardAGYACP(httptest.NewRecorder(), &executor.Request{Ctx: queued, ConnectionID: "acp", Body: []byte(`{"model":"gemini-2.5-flash"}`), ACPCredentials: func(ctx context.Context, data map[string]any, id string) (string, string, time.Time, error) {
		access, refresh, expires, err := h.acpTurnCredentials(ctx, data, id)
		stale = access != "" || refresh != ""
		if stale {
			err = errors.New("stop stale turn before CLI")
		}
		return access, refresh, expires, err
	}, ConnData: map[string]any{"agyPath": t.TempDir() + "/no-such-binary"}})
	if queued.onQueue != nil || stale || !errors.Is(err, ErrPingNotSent) {
		t.Fatalf("stale=%t, source change at queue lost: %v", stale, err)
	}
}

func TestACPSourceRefreshCASAndParkingInChat(t *testing.T) {
	t.Cleanup(oauth.ResetRefreshCache)
	deadErr := &providers.OAuthRefreshError{Status: http.StatusBadRequest, Body: `{"error":"invalid_grant"}`}

	for _, mode := range []string{"lazy", "forced"} {
		t.Run("source edit during "+mode+" refresh is preserved", func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			repo := db.NewRepo(database)
			h := NewChatHandler(repo)
			data := `{"accessToken":"old","refreshToken":"rt-` + mode + `","expiresAt":"2000-01-01T00:00:00Z"}`
			const edit = `{"accessToken":"edited","refreshToken":"rt-new","expiresAt":"2099-01-01T00:00:00Z","note":"keep"}`
			if err := repo.CreateProviderConnectionFull(t.Context(), "src", "antigravity", "oauth", "src", nil, data); err != nil {
				t.Fatal(err)
			}
			registerMockOAuthRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				if err := repo.UpdateProviderConnection("src", "src", nil, true, edit); err != nil {
					t.Fatal(err)
				}
				return &oauth.TokenResult{AccessToken: "rotated", RefreshToken: "rt-rot", ExpiresIn: 3600}, nil
			})
			var err error
			if mode == "lazy" {
				_, _, err = h.RefreshOAuthForClient(t.Context(), h.Client, "src", "old")
			} else {
				_, _, err = h.ForceRefreshOAuthToken("src")
			}
			conn, readErr := repo.GetProviderConnectionByID("src")
			if readErr != nil || conn == nil {
				t.Fatalf("read edited source after refresh: err=%v readErr=%v missing=%t", err, readErr, conn == nil)
			}
			if err == nil || conn.Data != edit {
				t.Fatalf("stale source refresh accepted or edit lost: err=%v data=%q", err, conn.Data)
			}
		})

		for _, tc := range []struct {
			name     string
			provider string
			edit     string
		}{
			{"source", "antigravity", `{"accessToken":"good","refreshToken":"rt-good","expiresAt":"2099-01-01T00:00:00Z"}`},
			{"inline", "agy-acp", `{"providerSpecificData":{"sourceConnection":"B"}}`},
		} {
			t.Run("invalid_grant does not park rebound "+tc.name+" in "+mode, func(t *testing.T) {
				database, cleanup := setupChatTestDB(t)
				defer cleanup()
				repo := db.NewRepo(database)
				h := NewChatHandler(repo)
				id := tc.name + "-" + mode
				initial := `{"accessToken":"old","refreshToken":"rt-dead","expiresAt":"2000-01-01T00:00:00Z"}`
				if err := repo.CreateProviderConnectionFull(t.Context(), id, tc.provider, "oauth", id, nil, initial); err != nil {
					t.Fatal(err)
				}
				registerMockOAuthRefresher(t, tc.provider, func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
					if err := repo.UpdateProviderConnection(id, id, nil, true, tc.edit); err != nil {
						t.Fatal(err)
					}
					return nil, deadErr
				})
				var err error
				if mode == "lazy" {
					_, _, err = h.RefreshOAuthForClient(t.Context(), h.Client, id, "old")
				} else {
					_, _, err = h.ForceRefreshOAuthToken(id)
				}
				if err == nil {
					t.Fatalf("expected invalid_grant error")
				}
				conn, readErr := repo.GetProviderConnectionByID(id)
				if readErr != nil || conn == nil {
					t.Fatal(readErr)
				}
				if conn.Data != tc.edit || db.ConnectionRequiresReauth(conn.Data) {
					t.Fatalf("rebound %s account was parked or overwritten: %s", tc.name, conn.Data)
				}
			})
		}
	}

	t.Run("unchanged source row is parked on invalid_grant", func(t *testing.T) {
		database, cleanup := setupChatTestDB(t)
		defer cleanup()
		repo := db.NewRepo(database)
		h := NewChatHandler(repo)
		initial := `{"accessToken":"old","refreshToken":"rt-dead","expiresAt":"2000-01-01T00:00:00Z"}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src-dead", "antigravity", "oauth", "src", nil, initial); err != nil {
			t.Fatal(err)
		}
		registerMockOAuthRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			return nil, deadErr
		})
		if _, _, err := h.RefreshOAuthForClient(t.Context(), h.Client, "src-dead", "old"); err == nil {
			t.Fatal("expected error")
		}
		conn, err := repo.GetProviderConnectionByID("src-dead")
		if err != nil || conn == nil {
			t.Fatalf("read unchanged dead source: err=%v missing=%t", err, conn == nil)
		}
		if !db.ConnectionRequiresReauth(conn.Data) {
			t.Fatalf("unchanged dead source was not parked: data=%q", conn.Data)
		}
	})

	t.Run("probe RefreshOAuthForClient uses fresh source proxy after lock wait", func(t *testing.T) {
		database, cleanup := setupChatTestDB(t)
		defer cleanup()
		if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS proxyPools (id TEXT PRIMARY KEY, isActive INTEGER DEFAULT 1, testStatus TEXT, data TEXT NOT NULL, createdAt TEXT NOT NULL, updatedAt TEXT NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		repo := db.NewRepo(database)
		var oldProxyHits, newProxyHits atomic.Int32
		oldProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			oldProxyHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer oldProxy.Close()
		newProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			newProxyHits.Add(1)
			fmt.Fprint(w, `{"ok":true}`)
		}))
		defer newProxy.Close()
		poolOld, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "old", ProxyURL: oldProxy.URL, Type: "http", StrictProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		poolNew, err := repo.InsertProxyPool(db.ProxyPoolData{Name: "new", ProxyURL: newProxy.URL, Type: "http", StrictProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		oldData := `{"accessToken":"old","refreshToken":"rt-old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolOld["id"].(string) + `"}}`
		newData := `{"accessToken":"old2","refreshToken":"rt-new","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"proxyPoolId":"` + poolNew["id"].(string) + `"}}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "src-proxy", "antigravity", "oauth", "src", nil, oldData); err != nil {
			t.Fatal(err)
		}
		h := NewChatHandler(repo)
		var spent string
		registerMockOAuthRefresher(t, "antigravity", func(ctx context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			spent = p.RefreshToken
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://oauth.example.test/token", nil)
			if err != nil {
				return nil, err
			}
			resp, err := p.Client.Do(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("proxy status %d", resp.StatusCode)
			}
			return &oauth.TokenResult{AccessToken: "fresh", RefreshToken: "rt-fresh", ExpiresIn: 3600}, nil
		})
		conn, err := repo.GetProviderConnectionByID("src-proxy")
		if err != nil || conn == nil {
			t.Fatal(err)
		}
		ctx := handlerutil.WithProbeContext(t.Context())
		cd, err := h.EffectiveConnectionData(ctx, conn.Provider, conn)
		if err != nil {
			t.Fatal(err)
		}
		staleClient, err := h.PingClient(cd)
		if err != nil {
			t.Fatal(err)
		}
		locked := make(chan struct{})
		release := make(chan struct{})
		lockDone := make(chan struct{})
		go func() {
			defer close(lockDone)
			_ = oauth.WithRefreshLock("src-proxy", func() error {
				close(locked)
				<-release
				return repo.UpdateConnectionData(t.Context(), "src-proxy", newData)
			})
		}()
		<-locked
		errCh := make(chan error, 1)
		go func() {
			_, _, rerr := h.RefreshOAuthForClient(ctx, staleClient, "src-proxy", "old")
			errCh <- rerr
		}()
		time.Sleep(25 * time.Millisecond)
		close(release)
		<-lockDone
		if rerr := <-errCh; rerr != nil {
			t.Fatalf("RefreshOAuthForClient failed: %v", rerr)
		}
		if oldProxyHits.Load() != 0 || newProxyHits.Load() != 1 || spent != "rt-new" {
			t.Fatalf("stale proxy used for new credentials: old=%d new=%d spent=%q", oldProxyHits.Load(), newProxyHits.Load(), spent)
		}
	})
}
