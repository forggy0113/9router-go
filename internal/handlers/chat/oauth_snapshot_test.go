package chat

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/db"
	"9router/proxy/internal/proxy/oauth"
)

func TestOAuthSnapshotRejectsReferencedPassthrough(t *testing.T) {
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	h := NewChatHandler(db.NewRepo(database))
	// The operator switched to a reference while we waited. No exchange is needed.
	data := `{"accessToken":"still-inline","providerSpecificData":{"sourceConnection":"other"}}`
	if err := h.Repo.CreateProviderConnectionFull(t.Context(), "acp", "agy-acp", "oauth", "acp", nil, data); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.RefreshOAuthForClient(WithStrictOAuthEgress(t.Context()), h.Client, "acp", "old"); err == nil {
		t.Fatal("adopted credentials from a rebound row")
	}
}

func TestOAuthSnapshotRefreshBearer(t *testing.T) {
	for _, mode := range []string{"strict", "ordinary", "forced"} {
		t.Run(mode, func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			h := NewChatHandler(db.NewRepo(database))
			ctx, want := t.Context(), "caller"
			if mode == "strict" {
				ctx, want = WithStrictOAuthEgress(ctx), "latest"
			}
			if mode == "forced" {
				want = "latest"
			}
			data := `{"accessToken":"latest","apiKey":"latest-grant|device|app","refreshToken":"latest-grant","expiresAt":"2000-01-01T00:00:00Z"}`
			if err := h.Repo.CreateProviderConnectionFull(ctx, mode, "autoclaw", "oauth", mode, nil, data); err != nil {
				t.Fatal(err)
			}
			registerMockOAuthRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				if p.AccessToken != want || p.RefreshToken != "latest-grant" {
					t.Error("refresh sent mismatched bearer and grant")
				}
				return &oauth.TokenResult{AccessToken: "rotated", RefreshToken: "next", ExpiresIn: 3600}, nil
			})
			var token string
			var err error
			if mode == "forced" {
				token, _, err = h.forceRefreshOAuthToken(mode)
			} else {
				token, _, err = h.RefreshOAuthForClient(ctx, h.Client, mode, "caller")
			}
			if err != nil || token != "rotated" {
				t.Fatalf("refresh failed: %v", err)
			}
			{
				conn, err := h.Repo.GetProviderConnectionByID(mode)
				if err != nil || conn == nil {
					t.Fatal("missing refreshed connection")
				}
				if p, ok := probeOAuthConnection(conn.Data); !ok || p.APIKey == nil || *p.APIKey != "next|device|app" || p.RefreshToken != "next" {
					t.Fatal("rotated grant not reflected in executor credential")
				}
			}
		})
	}
}

func TestOAuthSnapshotStrictRejectsUnavailableGrant(t *testing.T) {
	for _, mode := range []string{"parked", "rebound"} {
		t.Run(mode, func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			h := NewChatHandler(db.NewRepo(database))
			ctx := WithStrictOAuthEgress(t.Context())
			data := `{"accessToken":"old","refreshToken":"rejected","expiresAt":"2000-01-01T00:00:00Z","testStatus":"reauth_required"}`
			if mode == "rebound" {
				data = `{"accessToken":"old","refreshToken":"rebound","expiresAt":"2000-01-01T00:00:00Z"}`
				if err := h.Repo.CreateProviderConnectionFull(ctx, "acp", "agy-acp", "oauth", "acp", nil, `{"sourceConnection":"src"}`); err != nil {
					t.Fatal(err)
				}
				var err error
				ctx, err = h.BindPingTarget(ctx, "agy-acp", "acp")
				if err != nil {
					t.Fatal(err)
				}
				if err := h.Repo.UpdateConnectionData(ctx, "acp", `{"sourceConnection":"other"}`); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.Repo.CreateProviderConnectionFull(ctx, "src", "antigravity", "oauth", "src", nil, data); err != nil {
				t.Fatal(err)
			}
			registerMockOAuthRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				t.Error("spent unavailable grant")
				return nil, nil
			})
			if _, _, err := h.RefreshOAuthForClient(ctx, h.Client, "src", "old"); err == nil {
				t.Fatal("refresh accepted an unavailable grant")
			}
		})
	}
}

func TestOAuthSnapshotCommit(t *testing.T) {
	for _, mode := range []string{"cancelled", "lazy", "forced"} {
		t.Run(mode, func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			h := NewChatHandler(db.NewRepo(database))
			data := `{"accessToken":"old","refreshToken":"commit-` + mode + `","expiresAt":"2000-01-01T00:00:00Z","oauthLockedUntil":"2099-01-01T00:00:00Z","oauthFailureCount":2,"testStatus":"reauth_required"}`
			if err := h.Repo.CreateProviderConnectionFull(t.Context(), mode, "antigravity", "oauth", mode, nil, data); err != nil {
				t.Fatal(err)
			}
			// Reject any intermediate parked grant or second unguarded write.
			if _, err := database.Exec(`CREATE TEMP TRIGGER atomic_rotation BEFORE UPDATE OF data ON main.providerConnections
				WHEN json_extract(NEW.data,'$.oauthLockedUntil') IS NOT NULL OR json_extract(NEW.data,'$.oauthFailureCount') IS NOT 0
				OR json_extract(NEW.data,'$.testStatus') IS NOT NULL OR json_extract(OLD.data,'$.accessToken') = 'fresh'
				BEGIN SELECT RAISE(ABORT, 'non-atomic rotation'); END`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			registerMockOAuthRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				if mode == "cancelled" {
					cancel()
				}
				return &oauth.TokenResult{AccessToken: "fresh", RefreshToken: "next", ExpiresIn: 3600}, nil
			})
			var err error
			if mode == "forced" {
				_, _, err = h.ForceRefreshOAuthToken(mode)
			} else {
				_, _, err = h.RefreshOAuthForClient(ctx, h.Client, mode, "old")
			}
			if err != nil {
				t.Fatal(err)
			}
			conn, err := h.Repo.GetProviderConnectionByID(mode)
			if err != nil || conn == nil {
				t.Fatal(err)
			}
			if probe, ok := probeOAuthConnection(conn.Data); !ok || probe.RefreshToken != "next" || probe.AccessToken != "fresh" {
				t.Fatal("rotated grant lost")
			}
		})
	}
}

func TestAutoClawChatRotations(t *testing.T) {
	for _, mode := range []string{"success", "access-only", "reconnect-first", "reconnect-retry"} {
		t.Run(mode, func(t *testing.T) {
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			h := NewChatHandler(db.NewRepo(database))
			var chats atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if chats.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("X-Authorization") != "Bearer second" {
					t.Error("retry used stale bearer")
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer origin.Close()
			data := `{"baseUrl":"` + origin.URL + `","apiKey":"initial|device|custom","refreshToken":"initial","accessToken":"current","expiresAt":"2099-01-01T00:00:00Z"}`
			ctx := t.Context()
			if err := h.Repo.CreateProviderConnectionFull(ctx, mode, "autoclaw", "oauth", mode, nil, data); err != nil {
				t.Fatal(err)
			}
			_, cd, err := h.getBestConnectionWithContext(ctx, "autoclaw", mode, nil, "zai_auto")
			if err != nil {
				t.Fatal(err)
			}
			check := func(grant string) {
				row, err := h.Repo.GetProviderConnectionByID(mode)
				if err != nil || row == nil {
					t.Fatal("missing row")
				}
				if grant == "operator" {
					if row.Data != `{"accessToken":"operator"}` {
						t.Fatal("overwrote reconnect")
					}
					return
				}
				p, ok := probeOAuthConnection(row.Data)
				if mode == "access-only" {
					if !ok || p.APIKey == nil || *p.APIKey != "initial|device|custom" || p.RefreshToken != "initial" || p.AccessToken != grant {
						t.Error("access-only rotation not committed or grant changed")
					}
					return
				}
				if !ok || p.APIKey == nil || *p.APIKey != grant+"|device|custom" || p.RefreshToken != grant || p.AccessToken != grant {
					t.Error("rotation not committed")
				}
				if p.ExpiresAt == "2099-01-01T00:00:00Z" || p.ExpiresAt == "" {
					t.Errorf("expiresAt not updated on rotation: %q", p.ExpiresAt)
				}
			}
			calls := 0
			registerMockOAuthRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
				calls++
				token := "first"
				if calls == 1 && p.RefreshToken != "initial" {
					t.Error("initial grant mismatch")
				}
				if calls == 2 {
					check("first")
					token = "second"
					wantGrant := "first"
					if mode == "access-only" {
						wantGrant = "initial"
					}
					if p.RefreshToken != wantGrant || p.AccessToken != "first" || !p.Force {
						t.Error("retry used stale credential")
					}
				}
				if mode == "access-only" {
					return &oauth.TokenResult{AccessToken: token}, nil
				}
				if mode == "reconnect-first" || mode == "reconnect-retry" && calls == 2 {
					if err := h.Repo.UpdateConnectionData(ctx, mode, `{"accessToken":"operator"}`); err != nil {
						return nil, err
					}
				}
				return &oauth.TokenResult{AccessToken: token, RefreshToken: "Bearer " + token, ExpiresIn: 3600}, nil
			})
			err = h.tryForwardWithConnection(forwardRequestParams{Ctx: ctx, W: httptest.NewRecorder(), Provider: "autoclaw", ConnectionID: mode, ConnData: cd, Model: "zai_auto", Body: []byte(`{"model":"zai_auto","stream":true}`), IsStream: true, StartedAt: time.Now()})
			if mode == "success" || mode == "access-only" {
				if err != nil || calls != 2 || chats.Load() != 2 {
					t.Fatalf("calls=%d chats=%d err=%v", calls, chats.Load(), err)
				}
				check("second")
				return
			}
			want := 1
			if mode == "reconnect-retry" {
				want = 2
			}
			if err == nil || calls != want || int(chats.Load()) != want-1 {
				t.Errorf("expected stopped dispatch calls=%d chats=%d err=%v", calls, chats.Load(), err)
			}
			check("operator")
		})
	}
}

// Confirm the turn actually reached the refresh slot before releasing its owner.
func waitForOAuthSlot(fn, state string) error {
	buf := make([]byte, 256<<10)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n := runtime.Stack(buf, true)
		// A full dump may omit the waiter when other goroutines fill the buffer.
		if n == len(buf) {
			if len(buf) >= 8<<20 {
				return fmt.Errorf("goroutine dump reached 8 MiB limit waiting for oauth.%s to block on %s", fn, state)
			}
			buf = make([]byte, 2*len(buf))
			continue
		}
		for _, stack := range bytes.Split(buf[:n], []byte("\n\n")) {
			if bytes.Contains(stack, []byte("/oauth."+fn+"(")) && bytes.Contains(stack, []byte("["+state+"]")) {
				return nil
			}
		}
		time.Sleep(time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for oauth.%s to block on %s", fn, state)
}

func TestAutoClawConcurrentChatRotationsSerialized(t *testing.T) {
	oauth.ResetRefreshCache()
	t.Cleanup(oauth.ResetRefreshCache)
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	h := NewChatHandler(db.NewRepo(database))
	var chats atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chats.Add(1)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer origin.Close()
	data := `{"baseUrl":"` + origin.URL + `","apiKey":"initial|device|custom","refreshToken":"initial","accessToken":"old","expiresAt":"2000-01-01T00:00:00Z"}`
	ctx := t.Context()
	if err := h.Repo.CreateProviderConnectionFull(ctx, "auto-conc", "autoclaw", "oauth", "auto-conc", nil, data); err != nil {
		t.Fatal(err)
	}
	_, cd1, err := h.getBestConnectionWithContext(ctx, "autoclaw", "auto-conc", nil, "zai_auto")
	if err != nil {
		t.Fatal(err)
	}
	_, cd2, err := h.getBestConnectionWithContext(ctx, "autoclaw", "auto-conc", nil, "zai_auto")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var refreshCalls atomic.Int32
	registerMockOAuthRefresher(t, "autoclaw", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
		n := refreshCalls.Add(1)
		if n == 1 {
			close(started)
			<-release
			return &oauth.TokenResult{AccessToken: "Bearer first", RefreshToken: "Bearer grant-1", ExpiresIn: 3600}, nil
		}
		if p.RefreshToken != "grant-1" {
			t.Errorf("second concurrent rotation used stale grant %q", p.RefreshToken)
		}
		return &oauth.TokenResult{AccessToken: "Bearer second", RefreshToken: "Bearer grant-2", ExpiresIn: 3600}, nil
	})
	var err1, err2 error
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		err1 = h.tryForwardWithConnection(forwardRequestParams{Ctx: ctx, W: httptest.NewRecorder(), Provider: "autoclaw", ConnectionID: "auto-conc", ConnData: cd1, Model: "zai_auto", Body: []byte(`{"model":"zai_auto","stream":true}`), IsStream: true, StartedAt: time.Now()})
	}()
	<-started
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		err2 = h.tryForwardWithConnection(forwardRequestParams{Ctx: ctx, W: httptest.NewRecorder(), Provider: "autoclaw", ConnectionID: "auto-conc", ConnData: cd2, Model: "zai_auto", Body: []byte(`{"model":"zai_auto","stream":true}`), IsStream: true, StartedAt: time.Now()})
	}()
	waitErr := waitForOAuthSlot("WithRefreshLock", "sync.Mutex.Lock")
	close(release)
	<-done1
	<-done2
	if waitErr != nil {
		t.Fatal(waitErr)
	}
	if err1 != nil || err2 != nil {
		t.Fatalf("concurrent AutoClaw turns failed: err1=%v err2=%v", err1, err2)
	}
	if chats.Load() != 2 {
		t.Fatalf("expected 2 chat dispatches, got %d", chats.Load())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 serialized rotation (second turn adopts fresh snapshot), got %d", refreshCalls.Load())
	}
	row, err := h.Repo.GetProviderConnectionByID("auto-conc")
	if err != nil || row == nil {
		t.Fatalf("read row: %v", err)
	}
	p, ok := probeOAuthConnection(row.Data)
	if !ok || p.RefreshToken != "grant-1" || p.APIKey == nil || *p.APIKey != "grant-1|device|custom" || p.ExpiresAt == "2000-01-01T00:00:00Z" {
		t.Fatalf("unexpected final row state: %s", row.Data)
	}
}

func TestAutoClawPreflightFailsClosedOnConcurrentReconnectOrProxyEdit(t *testing.T) {
	for _, edit := range []string{"proxy", "baseUrl", "email", "deviceId", "appKey", "nested-identity", "suffix", "access-only"} {
		t.Run(edit, func(t *testing.T) {
			oauth.ResetRefreshCache()
			t.Cleanup(oauth.ResetRefreshCache)
			database, cleanup := setupChatTestDB(t)
			defer cleanup()
			h := NewChatHandler(db.NewRepo(database))
			var chats atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				chats.Add(1)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer origin.Close()
			proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer proxySrv.Close()
			id := "auto-reconf-" + edit
			initial := `{"baseUrl":"` + origin.URL + `","email":"a@example.com","apiKey":"initial|device|custom","refreshToken":"initial","accessToken":"old","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"deviceId":"device"}}`
			ctx := t.Context()
			if err := h.Repo.CreateProviderConnectionFull(ctx, id, "autoclaw", "oauth", id, nil, initial); err != nil {
				t.Fatal(err)
			}
			_, cd, err := h.getBestConnectionWithContext(ctx, "autoclaw", id, nil, "zai_auto")
			if err != nil {
				t.Fatal(err)
			}
			replacement := strings.NewReplacer("initial", "fresh-grant", "old", "fresh-tok", "2000-", "2099-").Replace(initial)
			switch edit {
			case "proxy":
				replacement = strings.Replace(replacement, `"deviceId":`, `"connectionProxyEnabled":true,"connectionProxyUrl":"`+proxySrv.URL+`","deviceId":`, 1)
			case "baseUrl":
				replacement = strings.Replace(replacement, origin.URL, proxySrv.URL, 1)
			case "email":
				replacement = strings.Replace(replacement, "a@example.com", "other@example.com", 1)
			case "deviceId", "appKey":
				replacement = `{"` + edit + `":"changed",` + replacement[1:]
			case "nested-identity":
				replacement = strings.Replace(replacement, `"deviceId":`, `"email":"other@example.com","deviceId":`, 1)
			case "suffix":
				replacement = strings.Replace(replacement, "|device|custom", "|new|custom", 1)
			case "access-only":
				replacement = strings.ReplaceAll(replacement, "fresh-grant", "initial")
			}
			var refreshCalls atomic.Int32
			registerMockOAuthRefresher(t, "autoclaw", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
				refreshCalls.Add(1)
				return &oauth.TokenResult{AccessToken: "bad", RefreshToken: "bad", ExpiresIn: 3600}, nil
			})
			var fwdErr error
			done := make(chan struct{})
			err = oauth.WithRefreshLock(id, func() error {
				go func() {
					defer close(done)
					fwdErr = h.tryForwardWithConnection(forwardRequestParams{Ctx: ctx, W: httptest.NewRecorder(), Provider: "autoclaw", ConnectionID: id, ConnData: cd, Model: "zai_auto", Body: []byte(`{"model":"zai_auto","stream":true}`), IsStream: true, StartedAt: time.Now()})
				}()
				if err := waitForOAuthSlot("WithRefreshLock", "sync.Mutex.Lock"); err != nil {
					return err
				}
				return h.Repo.UpdateConnectionData(ctx, id, replacement)
			})
			if err != nil {
				t.Fatal(err)
			}
			<-done
			if edit == "access-only" {
				if fwdErr != nil || chats.Load() != 1 || refreshCalls.Load() != 0 {
					t.Fatalf("fresh access-only rotation not adopted: err=%v chats=%d refreshCalls=%d", fwdErr, chats.Load(), refreshCalls.Load())
				}
				return
			}
			if fwdErr == nil || chats.Load() != 0 || refreshCalls.Load() != 0 {
				t.Fatalf("expected fail-closed on concurrent %s edit: err=%v chats=%d refreshCalls=%d", edit, fwdErr, chats.Load(), refreshCalls.Load())
			}
		})
	}
}

func TestStrictDeletedBetweenNeedsAndRefreshFailsNonStrictFollower(t *testing.T) {
	oauth.ResetRefreshCache()
	t.Cleanup(oauth.ResetRefreshCache)
	database, cleanup := setupChatTestDB(t)
	defer cleanup()
	h := NewChatHandler(db.NewRepo(database))
	ctx := t.Context()
	data := `{"accessToken":"old","refreshToken":"rt-del","expiresAt":"2000-01-01T00:00:00Z"}`
	if err := h.Repo.CreateProviderConnectionFull(ctx, "src-del", "antigravity", "oauth", "src-del", nil, data); err != nil {
		t.Fatal(err)
	}
	if err := h.Repo.CreateProviderConnectionFull(ctx, "acp-del", "agy-acp", "oauth", "acp-del", nil, `{"sourceConnection":"src-del"}`); err != nil {
		t.Fatal(err)
	}
	strictCtx, err := h.BindPingTarget(WithStrictOAuthEgress(ctx), "agy-acp", "acp-del")
	if err != nil {
		t.Fatal(err)
	}
	// Delete the source connection right after needsFn reads it by deleting on the
	// second GetProviderConnectionByID call? Easier: delete via sqlite trigger or
	// direct test of refreshOAuthLocked + singleflight follower by using a row that
	// needs refresh during needsFn, then deleting it before refreshOAuthLocked reads it.
	// Since needsFn and refreshOAuthLocked run back-to-back under slot.Mu, we can test
	// both: (a) direct refreshOAuthLocked under strict ctx when connection is missing,
	// and (b) RunRefresh leader/follower where needsFn sees expired row and deletes it
	// before refreshOAuthLocked runs.
	registerMockOAuthRefresher(t, "antigravity", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
		t.Error("refresher must not run for deleted connection")
		return &oauth.TokenResult{AccessToken: "bad"}, nil
	})
	// Delete src-del right now and test refreshOAuthLocked directly under strict context:
	if err := h.Repo.DeleteProviderConnection("src-del"); err != nil {
		t.Fatal(err)
	}
	res, lockErr := h.refreshOAuthLocked(strictCtx, h.Client, "src-del", "old")
	if lockErr == nil || res.passthrough {
		t.Fatalf("strict refreshOAuthLocked on deleted row returned passthrough=%v err=%v, want hard error", res.passthrough, lockErr)
	}
	// Verify RefreshOAuthForClient with a non-strict follower sharing the flight when
	// the strict leader's needsFn fails / row disappears.
	if err := h.Repo.CreateProviderConnectionFull(ctx, "src-del2", "antigravity", "oauth", "src-del2", nil, data); err != nil {
		t.Fatal(err)
	}
	if err := h.Repo.CreateProviderConnectionFull(ctx, "acp-del2", "agy-acp", "oauth", "acp-del2", nil, `{"sourceConnection":"src-del2"}`); err != nil {
		t.Fatal(err)
	}
	strictCtx2, err := h.BindPingTarget(WithStrictOAuthEgress(ctx), "agy-acp", "acp-del2")
	if err != nil {
		t.Fatal(err)
	}
	var leaderErr, followerErr error
	var followerTok string
	doneLeader := make(chan struct{})
	doneFollower := make(chan struct{})
	err = oauth.WithRefreshLock("src-del2", func() error {
		go func() {
			defer close(doneLeader)
			_, _, leaderErr = h.RefreshOAuthForClient(strictCtx2, h.Client, "src-del2", "old")
		}()
		if err := waitForOAuthSlot("RunRefresh", "sync.Mutex.Lock"); err != nil {
			return err
		}
		go func() {
			defer close(doneFollower)
			followerTok, _, followerErr = h.RefreshOAuthForClient(ctx, h.Client, "src-del2", "old")
		}()
		if err := waitForOAuthSlot("RunRefresh", "chan receive"); err != nil {
			return err
		}
		return h.Repo.DeleteProviderConnection("src-del2")
	})
	if err != nil {
		t.Fatal(err)
	}
	<-doneLeader
	<-doneFollower
	if leaderErr == nil {
		t.Fatalf("expected strict leader error on deleted row, got nil")
	}
	if followerErr == nil || followerTok != "old" {
		t.Fatalf("expected non-strict follower to receive shared error on deleted row, got tok=%q err=%v", followerTok, followerErr)
	}
	// Verify that when a row is deleted between needsFn and refreshOAuthLocked,
	// a strict leader returns a hard error (never passthrough nil) so a queued
	// non-strict follower sharing the flight also receives the error.
	if err := h.Repo.CreateProviderConnectionFull(ctx, "src-del3", "antigravity", "oauth", "src-del3", nil, data); err != nil {
		t.Fatal(err)
	}
	if err := h.Repo.CreateProviderConnectionFull(ctx, "acp-del3", "agy-acp", "oauth", "acp-del3", nil, `{"sourceConnection":"src-del3"}`); err != nil {
		t.Fatal(err)
	}
	strictCtx3, err := h.BindPingTarget(WithStrictOAuthEgress(ctx), "agy-acp", "acp-del3")
	if err != nil {
		t.Fatal(err)
	}
	var leaderErr3, followerErr3 error
	var followerTok3 string
	doneLeader3 := make(chan struct{})
	doneFollower3 := make(chan struct{})
	err = oauth.WithRefreshLock("src-del3", func() error {
		go func() {
			defer close(doneLeader3)
			out := oauth.RunRefresh("src-del3",
				func() (bool, error) {
					needs, _, nerr := h.oauthRefreshNeeded("src-del3")
					// Simulate deletion landing in the narrow window after needsFn saw the expired row.
					_ = h.Repo.DeleteProviderConnection("src-del3")
					return needs, nerr
				},
				func() (string, error) {
					r, rerr := h.refreshOAuthLocked(strictCtx3, h.Client, "src-del3", "old")
					if rerr != nil {
						return "", rerr
					}
					if r.passthrough {
						return "", nil
					}
					return r.token, nil
				},
			)
			leaderErr3 = out.Err
		}()
		if err := waitForOAuthSlot("RunRefresh", "sync.Mutex.Lock"); err != nil {
			return err
		}
		go func() {
			defer close(doneFollower3)
			followerTok3, _, followerErr3 = h.RefreshOAuthForClient(ctx, h.Client, "src-del3", "old")
		}()
		if err := waitForOAuthSlot("RunRefresh", "chan receive"); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-doneLeader3
	<-doneFollower3
	if leaderErr3 == nil {
		t.Fatalf("expected strict leader hard error when row deleted between needsFn and refreshOAuthLocked, got nil")
	}
	if followerErr3 == nil || followerTok3 != "old" {
		t.Fatalf("expected non-strict follower to receive shared error, got tok=%q err=%v", followerTok3, followerErr3)
	}
}

func TestForceRefreshOAuthTokenUsesScopedProxyClient(t *testing.T) {
	oauth.ResetRefreshCache()
	t.Cleanup(oauth.ResetRefreshCache)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()

	t.Run("uses scoped proxy client when connection has proxy", func(t *testing.T) {
		database, cleanup := setupChatTestDB(t)
		defer cleanup()
		h := NewChatHandler(db.NewRepo(database))
		data := `{"accessToken":"old","refreshToken":"rt-proxy","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"` + proxySrv.URL + `"}}`
		if err := h.Repo.CreateProviderConnectionFull(t.Context(), "acp-proxy", "agy-acp", "oauth", "acp-proxy", nil, data); err != nil {
			t.Fatal(err)
		}
		var sawClient *http.Client
		registerMockOAuthRefresher(t, "agy-acp", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			sawClient = p.Client
			return &oauth.TokenResult{AccessToken: "fresh", RefreshToken: "rt-next", ExpiresIn: 3600}, nil
		})
		tok, _, err := h.ForceRefreshOAuthToken("acp-proxy")
		if err != nil || tok != "fresh" {
			t.Fatalf("ForceRefreshOAuthToken failed: tok=%q err=%v", tok, err)
		}
		if sawClient == nil || sawClient == h.Client {
			t.Fatalf("expected scoped proxy client, got default h.Client (%v)", sawClient)
		}
	})

	t.Run("fails closed when proxy is invalid", func(t *testing.T) {
		database, cleanup := setupChatTestDB(t)
		defer cleanup()
		h := NewChatHandler(db.NewRepo(database))
		data := `{"accessToken":"old","refreshToken":"rt-bad-proxy","expiresAt":"2000-01-01T00:00:00Z","providerSpecificData":{"connectionProxyEnabled":true,"connectionProxyUrl":"invalid"}}`
		if err := h.Repo.CreateProviderConnectionFull(t.Context(), "acp-bad-proxy", "agy-acp", "oauth", "acp-bad-proxy", nil, data); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		registerMockOAuthRefresher(t, "agy-acp", func(context.Context, *oauth.Params) (*oauth.TokenResult, error) {
			calls.Add(1)
			return &oauth.TokenResult{AccessToken: "leak", RefreshToken: "rt-leak", ExpiresIn: 3600}, nil
		})
		if _, _, err := h.ForceRefreshOAuthToken("acp-bad-proxy"); err == nil || calls.Load() != 0 {
			t.Fatalf("expected fail-closed on invalid proxy: err=%v calls=%d", err, calls.Load())
		}
	})

	t.Run("uses provider-level proxy pool for non-acp connection", func(t *testing.T) {
		repo := setupProxyPools(t)
		h := NewChatHandler(repo)
		now := time.Now().UTC().Format(time.RFC3339)
		poolData := `{"proxyUrl":"` + proxySrv.URL + `","name":"prov-pool"}`
		if _, err := repo.RawDB().Exec(
			`INSERT INTO proxyPools (id, isActive, data, createdAt, updatedAt) VALUES (?, 1, ?, ?, ?)`,
			"pool-prov", poolData, now, now,
		); err != nil {
			t.Fatalf("insert proxy pool: %v", err)
		}
		if err := repo.UpdateSettingsRaw(map[string]any{
			"providerStrategies": map[string]any{
				"antigravity": map[string]any{"proxyPoolId": "pool-prov"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		data := `{"accessToken":"old","refreshToken":"rt-prov-pool","expiresAt":"2000-01-01T00:00:00Z"}`
		if err := repo.CreateProviderConnectionFull(t.Context(), "ag-prov-pool", "antigravity", "oauth", "ag-prov-pool", nil, data); err != nil {
			t.Fatal(err)
		}
		var sawClient *http.Client
		registerMockOAuthRefresher(t, "antigravity", func(_ context.Context, p *oauth.Params) (*oauth.TokenResult, error) {
			sawClient = p.Client
			return &oauth.TokenResult{AccessToken: "fresh-pool", RefreshToken: "rt-next-pool", ExpiresIn: 3600}, nil
		})
		tok, _, err := h.ForceRefreshOAuthToken("ag-prov-pool")
		if err != nil || tok != "fresh-pool" {
			t.Fatalf("ForceRefreshOAuthToken failed: tok=%q err=%v", tok, err)
		}
		if sawClient == nil || sawClient == h.Client {
			t.Fatalf("expected provider-level proxy pool client, got default h.Client (%v)", sawClient)
		}
	})
}
