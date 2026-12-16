package schedule

import (
	json "encoding/json/v2"
	"fmt"
	"strings"
)

// A rule watches one quota window or follows one schedule, never both.
// IDs survive edits and reorder. Empty IDs are reserved for legacy settings.
type Rule struct {
	ID        string    `json:"id"`
	Model     string    `json:"model"`
	WindowKey string    `json:"windowKey,omitempty"`
	Schedule  *Schedule `json:"schedule,omitempty"`
}

func (r Rule) sameTarget(other Rule) bool {
	if r.Model != other.Model || r.WindowKey != other.WindowKey {
		return false
	}
	if r.Schedule == nil || other.Schedule == nil {
		return r.Schedule == other.Schedule
	}
	return *r.Schedule == *other.Schedule
}

func (r Rule) valid() bool {
	if r.ID == "" || len(r.ID) > 128 || strings.ContainsRune(r.ID, 0) || strings.TrimSpace(r.ID) != r.ID || r.Model == "" || strings.TrimSpace(r.Model) != r.Model {
		return false
	}
	s := r.Schedule
	if s == nil {
		return r.WindowKey != "" && strings.TrimSpace(r.WindowKey) == r.WindowKey
	}
	if r.WindowKey != "" || !s.Enabled {
		return false
	}
	normalized := Normalize(&Input{Enabled: &s.Enabled, Anchor: s.Anchor, Timezone: s.Timezone, WindowHours: s.WindowHours, SlotsPerDay: s.SlotsPerDay})
	return normalized != nil && *normalized == *s
}

func decodeRules(raw any) ([]Rule, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encode rules: %w", err)
	}
	var rows []Rule
	if err := json.Unmarshal(data, &rows, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("decode rules: %w", err)
	}
	if rows == nil || len(rows) > 32 {
		return nil, fmt.Errorf("expected an array of up to 32 rules")
	}
	for i, r := range rows {
		if !r.valid() || (r.Schedule == nil) != (rows[0].Schedule == nil) {
			return nil, fmt.Errorf("invalid or mixed auto-ping rule %d", i+1)
		}
		for _, prev := range rows[:i] {
			if r.ID == prev.ID || r.sameTarget(prev) {
				return nil, fmt.Errorf("duplicate auto-ping rule %d", i+1)
			}
		}
	}
	return rows, nil
}

// A per-account replacement supersedes both legacy halves atomically. Other
// accounts, including ones still using a single legacy schedule, are untouched.
func (c *Config) replaceRules(id string, raw any) error {
	if strings.TrimSpace(id) == "" || strings.ContainsRune(id, 0) {
		return fmt.Errorf("invalid account id")
	}
	rows, err := decodeRules(raw)
	if err != nil {
		return fmt.Errorf("rules[%q]: %w", id, err)
	}
	delete(c.Connections, id)
	delete(c.Schedules, id)
	delete(c.Rules, id)
	if len(rows) > 0 {
		c.Rules[id] = rows
	} else {
		c.Connections[id] = false
	}
	return nil
}

func (c Config) each(reactive bool, visit func(string, Rule)) {
	if reactive {
		for id, on := range c.Connections {
			if on {
				visit(id, Rule{})
			}
		}
	} else {
		for id, s := range c.Schedules {
			if s != nil {
				visit(id, Rule{Schedule: s})
			}
		}
	}
	for id, rows := range c.Rules {
		for _, r := range rows {
			if (r.Schedule == nil) == reactive {
				visit(id, r)
			}
		}
	}
}

func (c Config) contains(id string, r Rule) bool {
	if r.ID == "" {
		if r.Schedule == nil {
			return c.Connections[id]
		}
		return c.Schedules[id] != nil && *c.Schedules[id] == *r.Schedule
	}
	for _, row := range c.Rules[id] {
		if row.ID == r.ID {
			return row.sameTarget(r)
		}
	}
	return false
}

func (r Rule) key(id string) string {
	if r.ID == "" {
		return id
	}
	return id + "\x00" + r.ID
}

// scheduleDedupeKey includes the rule's timing and model signature so editing a
// schedule to a new time or model takes effect the same day without colliding
// with an earlier fired slot, while unchanged saves keep deduping.
func (r Rule) scheduleDedupeKey(connID, slotKey string) string {
	if r.Schedule == nil {
		return r.key(connID) + ":" + slotKey
	}
	return fmt.Sprintf("%s:%s:%s:%s:%g:%d:%s",
		r.key(connID), r.Model, r.Schedule.Anchor, r.Schedule.Timezone, r.Schedule.WindowHours, r.Schedule.SlotsPerDay, slotKey)
}

// DefaultReactiveWindow returns the legacy On reset quota window watched when
// a provider still uses the pre-rules boolean connection switch.
func DefaultReactiveWindow(provider string) string {
	switch provider {
	case "claude":
		return "session (5h)"
	case "codex":
		return "session"
	case "commandcode-goat":
		return "Session (5h)"
	default:
		return ""
	}
}
