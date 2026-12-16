package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy"
)

func checkPingFailure(t *testing.T, err error, status, calls int) {
	t.Helper()
	var ue *proxy.UpstreamError
	if !errors.As(err, &ue) || ue.StatusCode != status || calls != 1 {
		t.Fatalf("chat calls=%d err=%v, want one call and HTTP %d", calls, err, status)
	}
}

func TestMistralPingNeverSnaps(t *testing.T) {
	for _, status := range []int{400, 422} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"message":"reasoning_effort 'medium' is not supported. Supported: 'none', 'high'"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"retry"}}]}`))
			}))
			defer srv.Close()
			err := ForwardMistral(httptest.NewRecorder(), &Request{
				Ctx: proxy.WithoutReplay(t.Context()), Client: srv.Client(),
				Config:   &providers.ProviderConfig{BaseURL: srv.URL},
				Provider: "mistral", ModelName: "mistral-large", APIKey: "test",
				ConnData: map[string]any{"usageLane": "vibe"},
				Body:     []byte(`{"model":"mistral-large","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`),
			})
			checkPingFailure(t, err, status, int(calls.Load()))
		})
	}
}

func TestOpenCodePingNeverReplays(t *testing.T) {
	const chat = "deepseek-v4-flash-free"
	for _, tc := range []struct {
		provider, model, name string
		status, want          int
		body                  string
	}{
		{"opencode-go", chat, "direct", 403, 403, gateRefusalBody},
		{"opencode-zen", chat, "overload", 429, 429, string(overloadErr().Body)},
		{"opencode-go", chat, "spent", 429, 429, string(usageLimitErr().Body)},
		{"opencode-zen", chat, "inline", 200, 403, "data: " + gateRefusalBody + "\n\n"},
		{"opencode-go", chat, "web turn", 200, 502, chatWebSearchStream()},
		{"opencode-zen", "muse-spark-1.3-contributor-free", "responses web turn", 200, 502, responsesWebSearchStream()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetOpenCodeCooldown(t)
			srv, calls := gateStub(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != http.StatusOK {
					refuse(w, tc.status, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.body))
			}, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(chatTextStream("ok")))
			})
			req := &Request{
				Ctx: proxy.WithoutReplay(t.Context()), Client: srv.Client(), ConnectionID: t.Name(),
				Config: &providers.ProviderConfig{BaseURL: srv.URL + "/zen/v1/chat/completions"}, APIKey: "test",
				Body: []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`),
				WebSearch: func(context.Context, string) (string, error) {
					t.Error("ping executed a hosted tool")
					return "", nil
				},
			}
			err := Get(tc.provider)(httptest.NewRecorder(), req)
			checkPingFailure(t, err, tc.want, int(atomic.LoadInt32(calls)))
		})
	}
}

func TestKiroPingNeverReplays(t *testing.T) {
	for _, mode := range []string{"always", "auto", "off"} {
		t.Run(mode, func(t *testing.T) {
			env := newKiroCRTestEnv(t)
			setupKiroCR(t, env)
			t.Setenv("NINEROUTER_KIRO_CREATE_RESPONSE", mode)
			env.legacyStatus, env.createStatus = 429, 429
			env.legacyBody = `{"message":"USER_REQUEST_RATE_EXCEEDED"}`
			req := env.req(false)
			if mode == "off" {
				// Exercise the three regional gateways, all intercepted by this server.
				req.Config.BaseURL = ""
				req.Client.Transport = rewriteTo(env.srv.URL)
			}
			req.Ctx = proxy.WithoutReplay(req.Ctx)
			err := ForwardKiro(httptest.NewRecorder(), req)
			checkPingFailure(t, err, 429, env.legacyCalls+env.createCalls)
		})
	}
	t.Run("network failure after dispatch", func(t *testing.T) {
		env := newKiroCRTestEnv(t)
		setupKiroCR(t, env)
		t.Setenv("NINEROUTER_KIRO_CREATE_RESPONSE", "always")
		var calls atomic.Int32
		broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		}))
		defer broken.Close()
		kiroCreateResponseURL = broken.URL
		req := env.req(false)
		req.Ctx = proxy.WithoutReplay(req.Ctx)
		err := ForwardKiro(httptest.NewRecorder(), req)
		if err == nil || calls.Load() != 1 || env.legacyCalls != 0 {
			t.Fatalf("create=%d legacy=%d err=%v, want one failed create", calls.Load(), env.legacyCalls, err)
		}
	})
}

func TestQoderPingNeverReplays(t *testing.T) {
	for _, provider := range []string{"qoder", "qoder-cn", "qoder-team"} {
		t.Run(provider, func(t *testing.T) {
			var calls, polls, finishes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "ask/finish"):
					finishes.Add(1)
				case r.Method == http.MethodGet:
					polls.Add(1)
					_, _ = w.Write([]byte(`{"isQueued":false,"queueCount":0,"retryAfterSeconds":2}`))
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					if calls.Add(1) == 1 {
						inner := `{"code":"10605","message":"{\"isQueued\":true,\"queueType\":\"p3\",\"retryAfterSeconds\":30,\"subCode\":\"RESOURCE_LIMIT\"}","subCode":"RESOURCE_LIMIT"}`
						_, _ = w.Write([]byte(qoderEnvelopeError(http.StatusInternalServerError, inner)))
						return
					}
					_, _ = w.Write([]byte(qoderSSE(qoderChunk(`{"content":"ok"}`, "null"), qoderChunk("{}", "stop"))))
				}
			}))
			defer srv.Close()
			req := qoderRequest(t, srv)
			req.Ctx = proxy.WithoutReplay(req.Ctx)
			send := Get(provider)
			err := send(httptest.NewRecorder(), req)
			checkPingFailure(t, err, http.StatusServiceUnavailable, int(calls.Load()))
			if polls.Load() != 0 || finishes.Load() != 1 {
				t.Fatalf("polls=%d finishes=%d, want cleanup only", polls.Load(), finishes.Load())
			}
		})
	}
}

func TestSessionPingNeverReplays(t *testing.T) {
	for _, tc := range []struct {
		name             string
		send             Executor
		status           int
		refusal, success string
	}{
		{"freebuff", ForwardFreebuff, 428, `{"error":"waiting_room_required"}`, freePiJSONCompletion},
		{"freebuff transient", ForwardFreebuff, 503, `{"error":"busy"}`, freePiJSONCompletion},
		{"zcode transient", ForwardZcode, 503, `{"error":"busy"}`, `{"id":"msg_1","type":"message","content":[{"type":"text","text":"ok"}]}`},
		{"zcode", ForwardZcode, 429, `{"code":3009,"msg":"model concurrency limit exceeded"}`, `{"id":"msg_1","type":"message","content":[{"type":"text","text":"ok"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, ping := range []bool{true, false} {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case freebuffAdmissionPath:
						_, _ = w.Write([]byte(`{"status":"active","instanceId":"fb-test","expiresAt":"2099-01-01T00:00:00Z"}`))
					case freebuffRunPath:
						_, _ = w.Write([]byte(`{"runId":"test"}`))
					case "/chat/completions":
						if calls.Add(1) == 1 {
							w.WriteHeader(tc.status)
							_, _ = w.Write([]byte(tc.refusal))
							return
						}
						_, _ = w.Write([]byte(tc.success))
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(srv.Close)
				req := &Request{Ctx: t.Context(), Client: srv.Client(), Config: &providers.ProviderConfig{BaseURL: srv.URL + "/chat/completions"}, APIKey: "ping-test", Body: []byte(`{"model":"test","messages":[{"role":"user","content":"Hi"}]}`)}
				if ping {
					req.Ctx = proxy.WithoutReplay(req.Ctx)
				}
				err := tc.send(httptest.NewRecorder(), req)
				clearFreebuffSession(req.APIKey, "test")
				// DoRequest converts non-200 to an error before either executor's status branch.
				if ping || tc.status != http.StatusServiceUnavailable {
					checkPingFailure(t, err, tc.status, int(calls.Load()))
				} else if err != nil || calls.Load() != 2 {
					t.Fatalf("normal calls=%d err=%v, want successful replay", calls.Load(), err)
				}
			}
		})
	}
}

func TestFreePiPingNeverReplays(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"conflict", 409, `{"code":"concurrent_session"}`, 409},
		{"refusal in completion", 200, freePiOwnershipRefusalBody, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, ping := range []bool{true, false} {
				resetFreePiCooldownsForTest()
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/session/reset" {
						_, _ = w.Write([]byte(`{"released":true}`))
						return
					}
					if calls.Add(1) == 1 {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					_, _ = w.Write([]byte(freePiJSONCompletion))
				}))
				t.Cleanup(srv.Close)
				req := freePiTestRequest(t, srv, freePiTestToken("ping"), nil, false)
				req.Config.StaticHeaders = map[string]string{"x-client-version": "1.0.0"}
				if ping {
					req.Ctx = proxy.WithoutReplay(req.Ctx)
				}
				err := ForwardFreePi(httptest.NewRecorder(), req)
				if ping {
					checkPingFailure(t, err, tc.want, int(calls.Load()))
				} else if err != nil || calls.Load() != 2 {
					t.Fatalf("normal chat calls=%d err=%v, want successful replay", calls.Load(), err)
				}
			}
		})
	}
}
