package agy

import (
	"strconv"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
)

// CompactSetting reads the launch environment before AO pins an override.
func CompactSetting(env provider.EnvInput) contextpolicy.Native {
	for _, entry := range provider.BuildEnvironment(env) {
		if value, ok := strings.CutPrefix(entry, provider.AgyAutoCompactEnv.Name()+"="); ok {
			return parseCompactSetting(value)
		}
	}
	return contextpolicy.Native{}
}

func parseCompactSetting(value string) contextpolicy.Native {
	if value == "" {
		return contextpolicy.Native{}
	}
	digits, percent := strings.CutSuffix(value, "%")
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 || percent && n > 100 {
		return contextpolicy.Native{CompactSource: "Invalid environment value"}
	}
	if percent {
		return contextpolicy.Native{Percent: n, CompactSource: "Environment"}
	}
	return contextpolicy.Native{Tokens: n, CompactSource: "Environment"}
}
