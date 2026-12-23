// Package contextpolicy describes sparse context choices shared by settings,
// threads and provider sessions. Zero on either axis inherits independently.
package contextpolicy

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
)

type Preference struct {
	Window    string `json:"window,omitempty"`
	Size      int    `json:"size,omitempty"`
	Compact   string `json:"compact,omitempty"`
	Threshold int    `json:"value,omitempty"`
}

func (p Preference) Validate(name string) error {
	if name == "claude-tui" {
		name = "claude"
	}
	switch name {
	case "claude", "codex", "agy":
	default:
		return fmt.Errorf("context controls unavailable for %q", name)
	}
	switch p.Window {
	case "":
	case "base", "max":
		if name != "codex" {
			return fmt.Errorf("%s does not support %s window", name, p.Window)
		}
	case "tokens":
		if name != "claude" || p.Size < 100000 || p.Size > 1000000 {
			return fmt.Errorf("custom windows require Claude and 100,000 to 1,000,000 tokens")
		}
	default:
		return fmt.Errorf("unknown window choice %q", p.Window)
	}
	if p.Window != "tokens" && p.Size != 0 {
		return fmt.Errorf("only a custom window accepts a size")
	}
	switch p.Compact {
	case "":
		if p.Threshold != 0 {
			return fmt.Errorf("inherited compaction cannot set a value")
		}
	case "percent":
		limit := 100
		if name == "codex" {
			limit = 90
		}
		if p.Threshold < 1 || p.Threshold > limit {
			return fmt.Errorf("compact percentage must be between 1 and %d", limit)
		}
	case "tokens":
		if name == "claude" || p.Threshold < 1 || p.Threshold > 2147483647 {
			return fmt.Errorf("invalid %s token threshold %d", name, p.Threshold)
		}
	default:
		return fmt.Errorf("unknown compaction choice %q", p.Compact)
	}
	return nil
}

func (p Preference) Value() (driver.Value, error) {
	if p == (Preference{}) {
		return "", nil
	}
	b, err := json.Marshal(p)
	return string(b), err
}

func (p *Preference) Scan(src any) error {
	*p = Preference{}
	s, ok := src.(string)
	if !ok {
		return fmt.Errorf("context override: expected text, got %T", src)
	}
	if s == "" {
		return nil
	}
	return json.Unmarshal([]byte(s), p)
}
