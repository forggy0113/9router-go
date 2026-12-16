package executor

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy"
)

func TestCommandcodePingNeverReplays(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
			}))
			defer srv.Close()
			err := ForwardCommandcode(httptest.NewRecorder(), &Request{
				Ctx: proxy.WithoutReplay(t.Context()), Client: srv.Client(),
				Config: &providers.ProviderConfig{BaseURL: srv.URL},
				Body:   []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
			})
			var ue *proxy.UpstreamError
			if !errors.As(err, &ue) || ue.StatusCode != status || calls.Load() != 1 {
				t.Fatalf("chat calls=%d err=%v, want one call and HTTP %d", calls.Load(), err, status)
			}
		})
	}
}

func TestZedPingNeverReplays(t *testing.T) {
	for _, header := range []string{"", zedHeaderExpiredToken, zedHeaderOutdatedToken} {
		name, status := "401", http.StatusUnauthorized
		if header != "" {
			name, status = header, http.StatusForbidden
		}
		t.Run(name, func(t *testing.T) {
			probe := newZedProbe(t, func(w http.ResponseWriter, _ int) {
				if header != "" {
					w.Header().Set(header, "true")
				}
				w.WriteHeader(status)
			})
			blob, data := zedTestCreds(t.Name())
			err := ForwardZed(httptest.NewRecorder(), &Request{
				Ctx: proxy.WithoutReplay(t.Context()), Client: probe.srv.Client(), Config: probe.config(),
				APIKey: blob, ConnData: data, Body: []byte(zedChatBody),
			})
			var ue *proxy.UpstreamError
			if !errors.As(err, &ue) || ue.StatusCode != status || probe.tokenCalls != 1 || probe.completionCalls != 1 {
				t.Fatalf("mint calls=%d chat calls=%d err=%v, want one each and HTTP %d", probe.tokenCalls, probe.completionCalls, err, status)
			}
		})
	}
}
