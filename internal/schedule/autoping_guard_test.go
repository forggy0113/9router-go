package schedule

import (
	"context"
	"sync"
	"testing"
	"time"

	"9router/proxy/internal/handlers/chat"
)

func TestAutoPingConcurrentClaimsAndCooldown(t *testing.T) {
	s := &Scheduler{}
	now := time.Now()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.setCooldown("account", now.Add(time.Duration(i+1)*time.Minute))
			s.setReactiveState("provider", "account", ReactiveState{LastPingAt: "marked"})
			if !s.inCooldown("account", now) || s.reactiveState("provider", "account").LastPingAt != "marked" {
				t.Error("lost account state")
			}
			if !s.claim("slot", now) {
				s.unclaim("slot")
			}
		}()
	}
	wg.Wait()
	if s.claim("slot", now) || !s.inCooldown("account", now.Add(7*time.Minute)) {
		t.Error("slot stayed claimed or a shorter cooldown replaced the longest one")
	}
}

// Cooldown is per account: switching the watched window does not reset it.
func TestReactiveCooldownSurvivesWindowSwitch(t *testing.T) {
	obs := map[string]reactiveObservation{"claude:claude-1": {remaining: 100, resetAt: "2026-01-01T12:00:00Z", cachedReset: "2026-01-01T12:00:00Z"}}
	f := newReactiveFixture(t, obs, map[string]error{"claude:claude-1": context.DeadlineExceeded})
	cfg := claudeOnly()
	f.sched.Source = func(string) Config { return cfg }
	_ = f.tick()
	f.assertProbes(reactiveProbe{"claude", "claude-1"})
	cfg = Config{Rules: map[string][]Rule{"claude-1": {{ID: "a", WindowKey: "weekly (7d)"}}}}
	f.advance(time.Minute)
	obs["claude:claude-1"] = reactiveObservation{remaining: 100, resetAt: "2026-01-01T12:01:00Z", cachedReset: "2026-01-01T12:01:00Z"}
	_ = f.tick()
	f.assertProbes(reactiveProbe{"claude", "claude-1"})
}

func TestPingRejectsUnsafeProxyBeforeReadingCredentials(t *testing.T) {
	if err := PingConnection(t.Context(), &chat.ChatHandler{}, "gemini-web", "a", "m"); err == nil {
		t.Fatal("gemini-web must not bypass account egress")
	}
}
