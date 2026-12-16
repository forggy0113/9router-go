package dashboard

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"9router/proxy/internal/models"

	"9router/proxy/internal/schedule"
)

// mergeAutoPingSchedules replaces each auto-ping payload in `updates` with the
// merged, normalized value to persist.
//
// It reads the stored configuration first because a write must not delete what
// the payload did not mention: the connections switch and the schedule for one
// account are independent (upstream quotaAutoPing.js:294-299), and the dashboard
// saves them from two different controls.
//
// The merged value is written through UpdateSettingsRaw like any other key, so
// GET /api/settings returns it unchanged — no extra read path, no shape that
// only the scheduler understands.
//
// The stored value is read even when the payload already carries both halves,
// because the stored half is what carries a schedule the payload does not
// mention: a client that knows only the connections map must not wipe the
// schedules on its way through.
func (h *DashboardHandler) mergeAutoPingSchedules(updates map[string]any) error {
	var stored map[string]any
	for key, payload := range updates {
		provider, present := strings.CutSuffix(key, "AutoPing")
		if !present {
			continue
		}
		if provider == "" {
			return fmt.Errorf("%s: auto-ping key names no provider", key)
		}
		if stored == nil {
			var err error
			if stored, err = h.Repo.GetSettingsRaw(); err != nil {
				return fmt.Errorf("load auto-ping settings: %w", err)
			}
		}
		merged, err := schedule.MergeConfig(stored[key], payload)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		if err := h.validatePingRules(provider, payload, schedule.ParseConfig(merged), schedule.ParseConfig(stored[key])); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		updates[key] = merged
	}
	return nil
}

// Validate only the accounts this payload touches. Switching an account off
// stays possible when its connection, window or model has disappeared; turning
// one on needs an effective model the provider publishes.
func (h *DashboardHandler) validatePingRules(provider string, payload any, cfg, prevCfg schedule.Config) error {
	if !reactiveUsageScoped(provider) && payloadEnablesAutoPing(payload, cfg) {
		return fmt.Errorf("%s cannot guarantee proxy isolation for auto-ping", provider)
	}
	obj, _ := payload.(map[string]any)
	rows, _ := obj["rules"].(map[string]any)
	var touched []string
	for id := range rows {
		if len(cfg.Rules[id]) > 0 {
			touched = append(touched, id)
		}
	}
	// Preserve legacy schedule provisioning before an account is connected.
	if len(touched) == 0 {
		return nil
	}
	accounts, err := h.Repo.GetProviderConnections(provider, false)
	if err != nil {
		return fmt.Errorf("read auto-ping accounts: %w", err)
	}
	known := map[string]*models.ProviderConnection{}
	for _, c := range accounts {
		if c.Provider == provider && c.IsActive == 1 && isUsageEligibleConnection(c) {
			known[c.ID] = c
		}
	}
	inventory, err := h.ChatH.PingInventory()
	if err != nil {
		return err
	}
	for _, id := range touched {
		if known[id] == nil {
			return fmt.Errorf("rules[%q]: unknown quota connection", id)
		}
		enabled := inventory.Models(known[id])
		allowedWindows := h.allowedPingWindows(provider, id, prevCfg)
		for _, r := range cfg.Rules[id] {
			if !slices.Contains(enabled, r.Model) {
				return fmt.Errorf("rules[%q]: choose an enabled %s ping model", id, provider)
			}
			if r.WindowKey != "" && !slices.Contains(allowedWindows, r.WindowKey) {
				return fmt.Errorf("rules[%q]: refresh usage and choose a valid quota window", id)
			}
		}
	}
	return nil
}

// payloadEnablesAutoPing reports whether a settings patch turns on or keeps an
// enabled auto-ping target for any account it touches (rules or legacy halves).
func payloadEnablesAutoPing(payload any, cfg schedule.Config) bool {
	obj, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	if rows, ok := obj["rules"].(map[string]any); ok {
		for id := range rows {
			if len(cfg.Rules[id]) > 0 {
				return true
			}
		}
	}
	if conns, ok := obj["connections"].(map[string]any); ok {
		for id := range conns {
			if cfg.Connections[id] {
				return true
			}
		}
	}
	if scheds, ok := obj["schedules"].(map[string]any); ok {
		for id := range scheds {
			if cfg.Schedules[id] != nil {
				return true
			}
		}
	}
	for id, val := range obj {
		if id == "connections" || id == "schedules" || id == "rules" {
			continue
		}
		if on, ok := val.(bool); ok && on && cfg.Connections[id] {
			return true
		}
	}
	return false
}

// allowedPingWindows returns observed resettable windows plus any window keys
// already persisted on the account (or the legacy default window when migrating
// an active legacy switch), so editing existing rules works across restarts.
func (h *DashboardHandler) allowedPingWindows(provider, id string, stored schedule.Config) []string {
	out := slices.Clone(h.pingWindows.visible(id))
	add := func(key string) {
		if key == "" || slices.Contains(out, key) {
			return
		}
		if provider == "codex" && key != "session" && key != "weekly" {
			return
		}
		out = append(out, key)
	}
	for _, r := range stored.Rules[id] {
		add(r.WindowKey)
	}
	if stored.Connections[id] {
		add(schedule.DefaultReactiveWindow(provider))
	}
	return out
}

// Gemini Web cannot guarantee scoped egress, even for a scheduled ping.
func reactiveUsageScoped(provider string) bool { return provider != "gemini-web" }

// Remember only the resettable keys returned by the tracker, not credentials
// or usage data. Saving settings must not issue a second provider request.
type pingWindowIndex struct {
	mu   sync.Mutex
	keys map[string][]string
}

func (w *pingWindowIndex) remember(provider, id string, response map[string]any) {
	quotas, _ := response["quotas"].(map[string]any)
	var keys []string
	for key := range quotas {
		if provider == "codex" && key != "session" && key != "weekly" {
			continue
		}
		if genericObservation(quotas, key).resetAt != "" {
			keys = append(keys, key)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keys == nil {
		w.keys = make(map[string][]string)
	}
	if len(w.keys) >= 4096 {
		clear(w.keys)
	}
	w.keys[id] = keys
}
func (w *pingWindowIndex) visible(id string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.keys[id]
}
