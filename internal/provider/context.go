package provider

import (
	"errors"
	"fmt"
	"strconv"

	"agent-overflow/internal/provider/contextpolicy"
)

func ContextLimits(options []ContextWindowOption) contextpolicy.Limits {
	var l contextpolicy.Limits
	for _, o := range options {
		if o.Default {
			l.Base = o.Tokens
			l.UsablePercent = o.UsablePercent
		}
		l.Max = max(l.Max, o.Tokens)
	}
	return l
}

func CodexWindowOptions(base, maximum, usable int) []ContextWindowOption {
	option := func(tokens int, tier string) ContextWindowOption {
		label := strconv.Itoa(tokens)
		if tokens%1000000 == 0 {
			label = strconv.Itoa(tokens/1000000) + "M"
		} else if tokens%1000 == 0 {
			label = strconv.Itoa(tokens/1000) + "k"
		}
		return ContextWindowOption{Tokens: tokens, Label: label, Tier: tier, Default: tokens == base, UsablePercent: usable}
	}
	options := []ContextWindowOption{option(base, ContextTierStandard)}
	if maximum > base {
		options = append(options, option(maximum, ContextTierExtended))
	}
	return options
}

// WindowChoice converts the exact-size composer and thread_spawn controls
// to the same durable intent as the context editor.
func WindowChoice(name string, tokens int, limits contextpolicy.Limits) (contextpolicy.Preference, error) {
	switch ProviderKind(name) {
	case Agy:
		return contextpolicy.Preference{}, errors.New("the Antigravity model sets its own context window")
	case Codex:
		if tokens > 0 && tokens == limits.Base {
			return contextpolicy.Preference{Window: "base"}, nil
		}
		if tokens > limits.Base && tokens == limits.Max {
			return contextpolicy.Preference{Window: "max"}, nil
		}
	case Claude, ClaudeTUI:
		if tokens == ClaudeStandardContextWindow || tokens == ClaudeExtendedContextWindow && limits.Max >= tokens {
			return contextpolicy.Preference{Window: "tokens", Size: tokens}, nil
		}
	}
	return contextpolicy.Preference{}, fmt.Errorf("unsupported %s context window %d", name, tokens)
}
