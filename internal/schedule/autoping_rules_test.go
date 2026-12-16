package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"9router/proxy/internal/handlers/chat"
)

func TestAutoPingRuleMirrors(t *testing.T) {
	stored, err := MergeConfig(nil, map[string]any{"rules": map[string]any{
		"reset": []Rule{{ID: "r", Model: "m", WindowKey: "daily"}},
		"timed": []Rule{
			{ID: "a", Model: "m", Schedule: &Schedule{true, "12:00", "UTC", 5, 3}},
			{ID: "b", Model: "n", Schedule: &Schedule{true, "14:00", "UTC", 4, 2}},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	var echo map[string]any
	if err := json.Unmarshal(wire, &echo); err != nil {
		t.Fatal(err)
	}
	got, err := MergeConfig(stored, echo)
	if err != nil || !reflect.DeepEqual(got, stored) {
		t.Errorf("canonical GET to PUT changed settings: %v, %v", got, err)
	}
	schedule := echo["schedules"].(map[string]any)["timed"].(map[string]any)
	schedule["anchor"] = "14:00"
	for _, conflict := range []map[string]any{
		{"connections": map[string]any{"reset": false}}, // A legacy-only disable cannot stop a rule.
		{"rules": echo["rules"], "connections": map[string]any{"reset": true}},
		{"rules": echo["rules"], "schedules": map[string]any{"timed": schedule}},
		{"rules": echo["rules"], "schedules": map[string]any{"reset": schedule}},
	} {
		if _, err := MergeConfig(stored, conflict); err == nil {
			t.Errorf("accepted contradictory legacy edit: %v", conflict)
		}
	}
}

func TestAutoPingRulesIndependent(t *testing.T) {
	for _, reactive := range []bool{false, true} {
		a, b := Rule{ID: "a", Model: "m1", WindowKey: "daily"}, Rule{ID: "b", Model: "m2", WindowKey: "weekly"}
		if !reactive {
			a.WindowKey, b.WindowKey = "", ""
			a.Schedule = &Schedule{true, "12:00", "UTC", 5, 3}
			b.Schedule = a.Schedule
		}
		patch := func(rows ...Rule) map[string]any { return map[string]any{"rules": map[string]any{"c": rows}} }
		raw, err := MergeConfig(map[string]any{"c": true}, patch(a, b))
		if err != nil {
			t.Fatal(err)
		}
		cfg := ParseConfig(raw)
		if cfg.Connections["c"] || len(cfg.Rules["c"]) != 2 {
			t.Fatalf("reload %+v", cfg)
		}
		calls := map[string]int{}
		s := NewScheduler(func(string) Config { return cfg }, func(ctx context.Context, p, id string) error {
			if id != "c" {
				t.Fatal(id)
			}
			calls[ctx.Value(pingModelKey{}).(string)]++
			return nil
		})
		s.load = func() ([]string, error) { return []string{"claude"}, nil }
		s.Now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
		s.fresh = func(string) (Config, error) { return cfg, nil }
		s.Reactive = ruleObserver{}
		for i := 0; i < 2; i++ {
			if errs := s.Tick(t.Context()); len(errs) != 0 {
				t.Fatal(errs)
			}
			cfg.Rules["c"] = []Rule{b, a}
		}
		if calls["m1"] != 1 || calls["m2"] != 1 {
			t.Fatal(calls)
		}
		raw, err = MergeConfig(raw, patch(b))
		cfg = ParseConfig(raw)
		if err != nil || len(cfg.Rules["c"]) != 1 || cfg.Rules["c"][0].ID != "b" {
			t.Fatal(raw, err)
		}
		if !errors.Is(s.guardedPing(a)(t.Context(), "claude", "c"), ErrPingTargetChanged) {
			t.Fatal("removed row dispatched")
		}
		dup := b
		dup.ID = "x"
		for _, rows := range [][]Rule{{b, b}, {b, dup}, {b, {ID: "x"}}} {
			if _, err := MergeConfig(raw, patch(rows...)); err == nil {
				t.Fatalf("accepted %+v", rows)
			}
		}
	}
}

type ruleObserver struct{}

func (ruleObserver) ReactiveTick(ctx context.Context, p, id string, cfg Config, last ReactiveState, ping PingFunc) (ReactiveState, bool, error) {
	if last.LastResetAt != "" {
		return last, false, nil
	}
	return ReactiveState{LastResetAt: "2026-01-01T12:00:00Z"}, true, ping(ctx, p, id)
}

func TestPingModelDefaults(t *testing.T) {
	if PingModel("codex") != CodexPingModel || PingModel("claude") != ClaudePingModel {
		t.Fatal("claude/codex defaults changed")
	}
	if m := PingModel("deepseek"); m == "" || m == ClaudePingModel {
		t.Errorf("deepseek default = %q, want its own catalog model", m)
	}
}

func TestAutoPingTickReadsOneSettingsSnapshot(t *testing.T) {
	reads := 0
	s := NewSettingsScheduler(func() (map[string]any, error) {
		reads++
		return map[string]any{"header-onlyAutoPing": map[string]any{"rules": map[string]any{"one": []Rule{{ID: "a", Model: "chosen", WindowKey: "daily"}}}}, "codexAutoPing": map[string]any{}}, nil
	}, nil)
	s.Reactive = snapshotObserver{t}
	for i := 1; i <= 2; i++ {
		if errs := s.Tick(t.Context()); len(errs) != 0 || reads != i {
			t.Fatalf("tick %d reads %d errors %v", i, reads, errs)
		}
	}
	if s.Source("header-only").Rules["one"][0].Model != "chosen" {
		t.Fatal("header provider omitted")
	}
}

type snapshotObserver struct{ t *testing.T }

func (o snapshotObserver) ReactiveTick(_ context.Context, provider, id string, cfg Config, last ReactiveState, _ PingFunc) (ReactiveState, bool, error) {
	if provider != "header-only" || cfg.Current.Model != "chosen" {
		o.t.Errorf("wrong snapshot %s %s", provider, id)
	}
	return last, false, nil
}

// Editing a Schedule rule's timing or model produces a fresh dedupe key so the
// updated rule fires the same day, while unchanged saves never double-fire.
func TestScheduleEditDedupeKey(t *testing.T) {
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	rule := Rule{ID: "r1", Model: "m1", Schedule: &Schedule{Enabled: true, Anchor: "09:00", Timezone: "UTC", WindowHours: 5, SlotsPerDay: 3}}
	cfg := Config{Rules: map[string][]Rule{"c": {rule}}}
	var fired []string
	s := NewScheduler(func(string) Config { return cfg }, func(ctx context.Context, _, _ string) error {
		fired = append(fired, ctx.Value(pingModelKey{}).(string))
		return nil
	})
	s.load = func() ([]string, error) { return []string{"claude"}, nil }
	s.Now = func() time.Time { return now }

	for i, tc := range []struct {
		minute        int
		anchor, model string
		want          int
	}{
		{0, "09:00", "m1", 1}, {5, "09:00", "m1", 1}, {10, "09:10", "m1", 2}, {15, "09:10", "m2", 3}, {20, "09:10", "m2", 3},
	} {
		now = time.Date(2026, 1, 1, 9, tc.minute, 0, 0, time.UTC)
		rule.Schedule.Anchor, rule.Model = tc.anchor, tc.model
		cfg.Rules["c"] = []Rule{rule}
		if errs := s.Tick(t.Context()); len(errs) > 0 || len(fired) != tc.want || fired[len(fired)-1] != tc.model {
			t.Fatalf("step %d fired=%v errors=%v", i, fired, errs)
		}
	}
}

// Operational failures (OAuth refresh, strict proxy) engage account cooldown so
// the next tick does not hammer, whereas local skips unclaim cleanly.
func TestScheduleOperationalFailureAppliesCooldown(t *testing.T) {
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	r1 := Rule{ID: "r1", Model: "m1", Schedule: &Schedule{Enabled: true, Anchor: "09:00", Timezone: "UTC", WindowHours: 5, SlotsPerDay: 3}}
	r2 := Rule{ID: "r2", Model: "m2", Schedule: &Schedule{Enabled: true, Anchor: "09:01", Timezone: "UTC", WindowHours: 5, SlotsPerDay: 3}}
	cfg := Config{Rules: map[string][]Rule{"c": {r1, r2}}}
	var pingErr error
	attempts := 0
	s := NewScheduler(func(string) Config { return cfg }, func(context.Context, string, string) error {
		attempts++
		return pingErr
	})
	s.load = func() ([]string, error) { return []string{"claude"}, nil }
	s.Now = func() time.Time { return now }

	// Local skip unclaims the slot and does not cool down the account.
	pingErr = chat.ErrPingNotSent
	_ = s.Tick(t.Context())
	if attempts != 1 {
		t.Fatalf("attempts=%d, want 1", attempts)
	}
	// Operational failure (e.g. OAuth 429 or strict proxy) cools down the account
	// so r2 at 09:01 is suppressed during cooldown instead of hammering.
	pingErr = errors.New("oauth refresh 429")
	_ = s.Tick(t.Context())
	if attempts != 2 {
		t.Fatalf("local skip failed to unclaim slot: attempts=%d, want 2", attempts)
	}
	now = now.Add(time.Minute)
	_ = s.Tick(t.Context())
	if attempts != 2 {
		t.Fatalf("operational failure did not engage account cooldown: attempts=%d, want 2", attempts)
	}
}
