package settings

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// portableKeys is the reviewed allowlist of user-tier preferences one
// computer may copy to another in a single setup step. Each value is a
// bounded structured choice, a number, or a switch, and means the same thing
// on every computer. Export and import both read this list, so a key added
// to the settings shape travels only after it is reviewed here
// (TestEveryUserKeyIsReviewedForPortability).
var portableKeys = []string{
	"commitMessageStyle",
	"textGenerationProvider",
	"textGenerationModel",
	"textGenerationReasoningEffort",
	"worktreeBranchPrefix",
	"claudeAutoCompactStandardPercent",
	"claudeAutoCompactExtendedPercent",
	"codexAutoCompactStandardPercent",
	"codexAutoCompactExtendedPercent",
	"claudeThinking",
	"claudeOutputStyle",
	"claudeTodoRemindersDisabled",
	"agentGuideEnabled",
	"claudeOwnMemoryOff",
	"codexOwnMemoryOff",
	"accountAutoSwitchStrategy",
	"accountAutoSwitchThreshold",
	"accountAutoSwitchWeeklyThreshold",
}

// notPortable names every other user-tier key and why it stays on its
// computer. The reasons are for review; they never reach a caller.
var notPortable = map[string]string{
	// Each window keeps these itself and shows them on every computer.
	"confirmArchive":       "kept by each window",
	"confirmDelete":        "kept by each window",
	"autoPinNewThreads":    "kept by each window",
	"projectSortMode":      "kept by each window",
	"defaultThreadEnvMode": "kept by each window",
	// Model availability varies per computer.
	"claudeHiddenModels": "model availability varies per computer",
	"codexHiddenModels":  "model availability varies per computer",
	"agyHiddenModels":    "model availability varies per computer",
	// Free text can carry private prose.
	"commitMessageStyleCustom": "free text",
	"claudePromptOverrides":    "prompt text",
	"codexPromptOverrides":     "prompt text",
	"agyPromptOverrides":       "prompt text",
	"agentNotes":               "free text",
	// What agents may do or reach on the destination stays its own choice.
	"agentProfiles":        "runtime modes and instructions",
	"claudeDisabledTools":  "tool authority",
	"codexDisabledTools":   "tool authority",
	"claudeCrossSession":   "cross-session messaging authority",
	"subThreadLevels":      "agent fan-out",
	"claudeSubagentLimits": "agent fan-out",
	"accountAutoContinue":  "unattended continuation",
	"assistantsEnabled":    "feature membership",
	"issueTrackersEnabled": "feature membership",
	// Machine-specific: a local binary, a cgroup limit, background network.
	"editor":                       "names a local binary",
	"claudeToolMemoryLimit":        "machine resource limit",
	"claudeMaxCommandTimeoutHours": "machine command ceiling",
	"backgroundGitFetch":           "background network activity",
}

// PortableKeys returns the reviewed allowlist in display order.
func PortableKeys() []string { return slices.Clone(portableKeys) }

// IsPortable reports whether key is on the reviewed allowlist.
func IsPortable(key string) bool { return slices.Contains(portableKeys, key) }

// PortableSettings is one computer's copyable preferences. Values holds only
// allowlisted keys; Withheld names allowlisted keys whose current value
// depends on something that is not copied.
type PortableSettings struct {
	Values   map[string]any `json:"values"`
	Withheld []string       `json:"withheld"`
}

// Portable projects s onto the allowlist. A commit style of "custom" is
// withheld because its text is not copied.
func Portable(s Settings) (PortableSettings, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return PortableSettings{}, fmt.Errorf("settings: portable projection: %w", err)
	}
	var all map[string]any
	if err := json.Unmarshal(raw, &all); err != nil {
		return PortableSettings{}, fmt.Errorf("settings: portable projection: %w", err)
	}
	out := PortableSettings{Values: make(map[string]any, len(portableKeys)), Withheld: []string{}}
	for _, key := range portableKeys {
		if key == "commitMessageStyle" && s.CommitMessageStyle == "custom" {
			out.Withheld = append(out.Withheld, key)
			continue
		}
		value, ok := all[key]
		if !ok {
			// An omitempty key at its zero value is still a choice to copy.
			if value = zeroPortableValue(key); value == nil {
				continue
			}
		}
		out.Values[key] = value
	}
	return out, nil
}

// zeroPortableValue is the wire zero of an allowlisted key that omitempty
// left out of the projection.
func zeroPortableValue(key string) any {
	switch key {
	case "claudeOutputStyle":
		return ""
	case "claudeTodoRemindersDisabled":
		return false
	}
	return nil
}

// maxPortableValues bounds one incoming copy; a newer source may name keys
// this release lacks, so the bound leaves room beyond the allowlist.
const maxPortableValues = 128

// maxPortableKeyLen bounds an unknown key echoed back as skipped.
const maxPortableKeyLen = 64

// PortablePatch checks an incoming copy against the allowlist and returns the
// patch to apply through the ordinary settings write. A key this release does
// not know is returned in skipped; a known key that is not portable refuses
// the whole copy, since no reviewed source sends one.
func PortablePatch(values map[string]any) (patch map[string]any, skipped []string, err error) {
	if len(values) > maxPortableValues {
		return nil, nil, fmt.Errorf("settings: too many preferences in one copy")
	}
	patch = make(map[string]any, len(values))
	var refused []string
	for key, value := range values {
		switch {
		case IsPortable(key):
			if value == nil {
				refused = append(refused, key)
				continue
			}
			patch[key] = value
		case isKnownKey(key):
			refused = append(refused, key)
		case len(key) > maxPortableKeyLen:
			return nil, nil, fmt.Errorf("settings: a preference name is too long")
		default:
			skipped = append(skipped, key)
		}
	}
	if len(refused) > 0 {
		sort.Strings(refused)
		return nil, nil, fmt.Errorf("settings: these preferences cannot be copied: %s", strings.Join(refused, ", "))
	}
	sort.Strings(skipped)
	return patch, skipped, nil
}

// isKnownKey reports whether this release has key at any tier.
func isKnownKey(key string) bool {
	_, ok := tierByKey[key]
	return ok
}
