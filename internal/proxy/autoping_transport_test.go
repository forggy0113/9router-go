package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"9router/proxy/internal/providers"
)

func TestGeminiPingNoRedirectOrRepair(t *testing.T) {
	const body = `{"model":"gemini-3-flash","messages":[{"role":"system","content":"brief"},{"role":"user","content":"ping"},{"role":"assistant","tool_calls":[{"id":"call_1__ts__test_signature","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1__ts__test_signature","content":"ok"}]}`
	for _, tt := range []struct {
		name, message string
		status        int
	}{
		{"redirect", "redirect", http.StatusTemporaryRedirect},
		{"bare429", antigravityBare429Body, http.StatusTooManyRequests},
		{"signature", "invalid thought signature", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(func() { antigravityResetGuard(t) })
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Location", "/next")
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.message)
				}
			}))
			defer srv.Close()
			cfg := &providers.ProviderConfig{BaseURL: srv.URL}
			resp, err := ForwardGemini(WithoutReplay(t.Context()), srv.Client(), cfg, "ya29.fake", body, false, "proj-1", "gemini-3-flash", "")
			if resp != nil {
				_ = resp.Body.Close()
			}
			var ue *UpstreamError
			if calls.Load() != 1 || !errors.As(err, &ue) || ue.StatusCode != tt.status || string(ue.Body) != tt.message {
				t.Fatalf("calls=%d err=%v, want one call and original HTTP %d", calls.Load(), err, tt.status)
			}
		})
	}
}

func TestPingGzipRefusal(t *testing.T) {
	ResetGzipLatchForTest()
	t.Cleanup(ResetGzipLatchForTest)
	srv := newGzipTestServer(t, http.StatusUnsupportedMediaType, nil, "gzip refused")
	withGzipTargetHost(t, srv.URL)
	body := bigBody(t)
	_, err := DoRequestWithGzip(WithoutReplay(t.Context()), nil, http.MethodPost, srv.URL, nil, body)
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.StatusCode != 415 || string(ue.Body) != "gzip refused" || srv.calls != 1 || srv.gotEncoding != "gzip" {
		t.Fatalf("calls=%d encoding=%q err=%v; want one gzip call and original 415", srv.calls, srv.gotEncoding, err)
	}
	if _, eligible := shouldGzipRequest(nil, srv.URL, nil, body); !eligible {
		t.Error("ping disabled compression for later traffic")
	}
}

func TestPingDispatchOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()
	client := srv.Client()
	send := func(ctx context.Context) error {
		resp, err := SendOnce(ctx, client, http.MethodPost, srv.URL, nil, []byte(`{}`))
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	for trigger := range int32(2) {
		ctx := WithoutReplay(t.Context())
		start, results := make(chan struct{}), make(chan error, 8)
		for range cap(results) {
			go func() {
				<-start
				results <- send(WithoutReplay(ctx))
			}()
		}
		close(start)
		success := 0
		for range cap(results) {
			if <-results == nil {
				success++
			}
		}
		if success != 1 || send(ctx) == nil || calls.Load() != trigger+1 {
			t.Fatalf("trigger=%d success=%d total calls=%d; want one per trigger", trigger, success, calls.Load())
		}
	}
}

func TestPingTransportRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls, redirects atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == "/model" {
					w.Header().Set("Location", "/next")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "redirect refused")
				}
			}))
			defer srv.Close()
			transport := NewFallbackTransport(srv.Client().Transport)
			client := &http.Client{
				Transport: WithConnectBudget(transport, time.Second),
				CheckRedirect: func(*http.Request, []*http.Request) error {
					redirects.Add(1)
					return nil
				},
			}
			body := []byte(`{"model":"test"}`)
			ctx := WithoutReplay(context.Background())
			resp, err := DoRequest(ctx, client, http.MethodPost, srv.URL+"/model", nil, body)
			if resp != nil {
				_ = resp.Body.Close()
			}
			var ue *UpstreamError
			if !errors.As(err, &ue) || ue.StatusCode != status || ue.Header.Get("Location") != "/next" || string(ue.Body) != "redirect refused" || calls.Load() != 1 {
				t.Errorf("DoRequest calls=%d err=%v; want one typed HTTP %d", calls.Load(), err, status)
			}
			// Without the budget wrapper, fallback sees the original request.
			client.Transport = transport
			resp, err = SendOnce(WithoutReplay(t.Context()), client, http.MethodPost, srv.URL+"/model", nil, body)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != status || calls.Load() != 2 || redirects.Load() != 0 {
				t.Errorf("SendOnce status=%d total calls=%d callbacks=%d; want %d/2/0", resp.StatusCode, calls.Load(), redirects.Load(), status)
			}
			calls.Store(0)
			redirects.Store(0)
			resp, err = DoRequest(context.Background(), client, http.MethodPost, srv.URL+"/model", nil, body)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if calls.Load() != 2 || redirects.Load() != 1 {
				t.Errorf("shared client lost normal redirect: calls=%d callbacks=%d", calls.Load(), redirects.Load())
			}
		})
	}
}

func TestPingTransportRefusal(t *testing.T) {
	var direct atomic.Int32
	client := &http.Client{Transport: &FallbackTransport{
		Base: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if ReplayDisabled(req.Context()) && req.GetBody != nil {
				t.Error("transport restored GetBody for marked POST")
			}
			_ = req.Body.Close()
			return &http.Response{StatusCode: 403, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("refused"))}, nil
		}),
		Direct: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			direct.Add(1)
			_ = req.Body.Close()
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}),
	}}
	post := func(ctx context.Context) error {
		resp, err := DoRequest(ctx, client, http.MethodPost, "http://127.0.0.1/model", nil, []byte(`{}`))
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err
	}
	var ue *UpstreamError
	if err := post(WithoutReplay(context.Background())); !errors.As(err, &ue) || ue.StatusCode != 403 || string(ue.Body) != "refused" || direct.Load() != 0 {
		t.Errorf("marked direct=%d err=%v; want original HTTP 403", direct.Load(), err)
	}
	direct.Store(0)
	if err := post(context.Background()); err != nil || direct.Load() != 1 {
		t.Errorf("normal direct=%d err=%v; want direct recovery", direct.Load(), err)
	}
}

func TestPingTransportDeadSocket(t *testing.T) {
	srv, served := blackholeEdge(t, 1)
	client := ForbidDirectReplay(&http.Client{Transport: NewFallbackTransport(srv.Client().Transport)})
	resp, err := SendOnce(WithoutReplay(context.Background()), client, http.MethodPost, srv.URL, map[string]string{"Idempotency-Key": "ping"}, []byte(`{}`))
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || served.Load() != 1 {
		t.Errorf("requests=%d err=%v; want one failed dispatch", served.Load(), err)
	}
}
