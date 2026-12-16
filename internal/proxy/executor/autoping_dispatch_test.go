package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"

	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy"
)

func TestPingDirectModelRedirect(t *testing.T) {
	for _, tt := range []struct {
		provider string
		forward  func(http.ResponseWriter, *Request) error
	}{
		{"commandcode", ForwardCommandcode},
		{"commandcode-goat", ForwardCommandcodeGoat},
		{"azure", ForwardAzure},
		{"vertex", ForwardVertex},
		{"perplexity-web", ForwardPerplexityWeb},
		{"trae", ForwardTrae},
		{"windsurf", ForwardWindsurf},
		{"grok-web", ForwardGrokWeb},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			var calls atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Location", "/next")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusForbidden)
			})
			var srv *httptest.Server
			if tt.provider == "grok-web" {
				srv = grokTestEnv(t, handler)
			} else {
				srv = httptest.NewServer(handler)
				defer srv.Close()
			}
			client := &http.Client{Transport: rewriteTo(srv.URL)}
			req := &Request{
				Ctx: proxy.WithoutReplay(t.Context()), Client: client,
				Config: &providers.ProviderConfig{BaseURL: srv.URL}, Endpoint: srv.URL,
				Provider: tt.provider, ModelName: "m", APIKey: "fake",
				Body: []byte(`{"model":"m","messages":[{"role":"user","content":"ping"}]}`),
			}
			rec := httptest.NewRecorder()
			err := tt.forward(rec, req)
			if calls.Load() != 1 || (err == nil && rec.Code != http.StatusTemporaryRedirect) {
				t.Fatalf("calls=%d err=%v HTTP %d, want one refused dispatch", calls.Load(), err, rec.Code)
			}
		})
	}
}

func TestPingGeminiWebFailsClosed(t *testing.T) {
	upstream := newGeminiWebFakeUpstream(t)
	upstream.streamBody = geminiWebStreamFixture("answer")
	server := withGeminiWebUpstream(t, upstream)
	err := ForwardGeminiWeb(httptest.NewRecorder(), &Request{
		Ctx: proxy.WithoutReplay(t.Context()), Config: geminiWebTestConfig(server),
		Body: geminiWebTestBody(t, "gemini-3.1-flash-lite", "ping", nil),
	})
	if paths := upstream.callPaths(); err == nil || len(paths) != 0 {
		t.Fatalf("requests=%v err=%v; unsupported transport must not send a ping", paths, err)
	}
}

func TestPingDeepSeekAttestationIsSetup(t *testing.T) {
	stubDeepSeekAttestation(t)
	ctx := proxy.WithoutReplay(t.Context())
	turn := deepSeekTurn{stealth: deepSeekStealth{enabled: true}}
	if headers := turn.attestationHeaders(ctx); len(headers) != 2 || proxy.ModelDispatched(ctx) {
		t.Fatalf("got %d headers, dispatched=%t; want both setup calls and no model dispatch", len(headers), proxy.ModelDispatched(ctx))
	}
}

func TestPingDeepSeekNoSessionRetry(t *testing.T) {
	t.Cleanup(deepSeekSessions.reset)
	upstream := newDeepSeekFakeUpstream(t, deepSeekTurnFrames(88, "answer"))
	srv := httptest.NewServer(upstream)
	defer srv.Close()
	user := map[string]any{"role": "user", "content": "first"}
	first := deepSeekTestBody(t, "deepseek-chat", user)
	if err := forwardTurn(t, deepSeekTurnRequest(srv, "test-token", "conversation", first)); err != nil {
		t.Fatal(err)
	}
	upstream.mu.Lock()
	upstream.failCompletions = 1
	upstream.mu.Unlock()
	second := deepSeekTestBody(t, "deepseek-chat", user, map[string]any{"role": "assistant", "content": "answer"}, map[string]any{"role": "user", "content": "ping"})
	ping := deepSeekTurnRequest(srv, "test-token", "conversation", second)
	ping.Ctx = proxy.WithoutReplay(t.Context())
	err := forwardTurn(t, ping)
	if got := upstream.countCalls(deepSeekCompletionPath); got != 2 || err == nil {
		t.Fatalf("calls=%d err=%v, want first turn and one failed ping", got, err)
	}
}

func TestPingDeepSeekNoToolRepair(t *testing.T) {
	var tool deepSeekToolSpec
	tool.Function.Name = "get_weather"
	env := deepSeekRequestEnvelope{Model: "deepseek-chat", Tools: []deepSeekToolSpec{tool}}
	req := &Request{Ctx: proxy.WithoutReplay(t.Context())}
	malformed := newSignedOffTurn(t, `<tool_call>{"name":"get_weather","arguments":{"city":"Jak`)
	repairs := 0
	_, err := deepSeekToolTurnToClient(httptest.NewRecorder(), req, malformed, env,
		newDeepSeekStreamAccumulator(env.Model), deepSeekToolNonce(env.Tools), func(string) (*deepSeekStreamAccumulator, error) {
			repairs++
			return nil, errors.New("unexpected repair")
		})
	if repairs != 0 || err == nil {
		t.Fatalf("repairs=%d err=%v, want no replay and invalid tool call error", repairs, err)
	}
}

type pingDialProbe struct {
	tls_client.HttpClient
	calls, rewinds int
}

func (p *pingDialProbe) Do(r *fhttp.Request) (*fhttp.Response, error) {
	p.calls++
	if r.GetBody != nil {
		p.rewinds++
	}
	return nil, errors.New("mock dispatch failed")
}

func TestPingBrowserDispatchShared(t *testing.T) {
	ctx := proxy.WithoutReplay(t.Context())
	probe := &pingDialProbe{}
	var direct atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
	}))
	defer srv.Close()
	body := []byte(`{"model":"m"}`)
	_, _ = (&opencodeStealthClient{client: probe}).forward(ctx, srv.URL, nil, body)
	_, _ = (&grokTLSDoer{client: probe}).do(ctx, http.MethodPost, srv.URL, nil, body)
	_, _ = (&deepSeekTransport{client: probe}).send(ctx, http.MethodPost, srv.URL, body, nil)
	resp, err := proxy.DoRequest(ctx, srv.Client(), http.MethodPost, srv.URL, nil, body)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || probe.calls != 1 || direct.Load() != 0 {
		t.Fatalf("browser=%d direct=%d err=%v; want only first failed browser attempt", probe.calls, direct.Load(), err)
	}
}

func TestPingBrowserModelNonRewindable(t *testing.T) {
	for _, marked := range []bool{true, false} {
		ctx, want := t.Context, 3
		if marked {
			ctx, want = func() context.Context { return proxy.WithoutReplay(t.Context()) }, 0
		}
		probe := &pingDialProbe{}
		const target = "http://127.0.0.1/model"
		body := []byte(`{"model":"m"}`)
		_, _ = (&opencodeStealthClient{client: probe}).forward(ctx(), target, nil, body)
		_, _ = (&grokTLSDoer{client: probe}).do(ctx(), http.MethodPost, target, nil, body)
		_, _ = (&deepSeekTransport{client: probe}).send(ctx(), http.MethodPost, target, body, nil)
		if probe.calls != 3 || probe.rewinds != want {
			t.Errorf("marked=%v calls=%d rewindable=%d; want 3/%d", marked, probe.calls, probe.rewinds, want)
		}
	}
}
