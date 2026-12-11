package settings

import (
	"errors"
	"sort"
)

// retiredWireKeys names retired settings keys that stale v0.0.x browser tabs
// and installed apps may still send in UpdateSettings patches before they
// reload onto v0.1.0. Stripping them before unknown-key refusal keeps those
// tabs' sibling notification writes working without triggering step-up prompts.
//
//ao:compat-expire v0.1.2
var retiredWireKeys = map[string]struct{}{
	"activityRunDefault":          {},
	"timestampFormat":             {},
	"sansFont":                    {},
	"monoFont":                    {},
	"fontSize":                    {},
	"diffWordWrap":                {},
	"collapseDiffPreviews":        {},
	"composerMeterStyle":          {},
	"composerMeterLabel":          {},
	"composerMeterContextIcon":    {},
	"composerShowMeter5h":         {},
	"composerShowMeter7d":         {},
	"composerShowMeterContext":    {},
	"composerShowUsageTokens":     {},
	"composerShowUsageCost":       {},
	"streamingEnabled":            {},
	"lowPowerMode":                {},
	"paneDensity":                 {},
	"activityRunLiveDefault":      {},
	"activityRunWindowRows":       {},
	"usagePeriod":                 {},
	"spinnerVerbsEnabled":         {},
	"spinnerAnimationsEnabled":    {},
	"spinnerCustomVerbs":          {},
	"spinnerBuiltinVerbsDisabled": {},
	"spinnerDisabledAnimations":   {},
	"spinnerCompactionAnimation":  {},
	"confirmArchive":              {},
	"confirmDelete":               {},
	"autoPinNewThreads":           {},
	"defaultThreadEnvMode":        {},
	"projectSortMode":             {},
	"recentWorkspaces":            {},
}

// StripRetiredWireKeys returns patch without any retired wire-compatibility
// keys, along with the number of keys removed. The input map is never mutated.
func StripRetiredWireKeys(patch map[string]any) (map[string]any, int) {
	removed := 0
	for key := range patch {
		if _, retired := retiredWireKeys[key]; retired {
			removed++
		}
	}
	if removed == 0 {
		return patch, 0
	}
	cleaned := make(map[string]any, len(patch)-removed)
	for key, value := range patch {
		if _, retired := retiredWireKeys[key]; !retired {
			cleaned[key] = value
		}
	}
	return cleaned, removed
}

// SkipReason classifies why SyncDeviceSettings left one key untouched.
const (
	SkipReasonUnknown = "unknown"
	SkipReasonInvalid = "invalid"
)

// SkippedDeviceSetting records one key that SyncDeviceSettings did not apply.
type SkippedDeviceSetting struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// SyncDeviceResult reports which keys SyncDeviceSettings skipped. Every other
// key in the caller's patch was applied to the calling screen's device bucket.
type SyncDeviceResult struct {
	Skipped []SkippedDeviceSetting `json:"skipped"`
}

var errNoDeviceSyncApplied = errors.New("settings: no device keys applied")

// SyncDevice applies every valid TierDevice entry in values to the calling
// screen's device bucket and reports any unknown, non-device, or invalid entry
// in Skipped without rejecting sibling keys. Because only TierDevice keys are
// accepted, it never touches host or user tiers and never requires step-up.
func (c Caller) SyncDevice(values map[string]any) (SyncDeviceResult, error) {
	result := SyncDeviceResult{Skipped: []SkippedDeviceSetting{}}
	if len(values) == 0 {
		return result, nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	deviceKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		tier, ok := TierForKey(key)
		if !ok || tier != TierDevice {
			result.Skipped = append(result.Skipped, SkippedDeviceSetting{
				Key:    key,
				Reason: SkipReasonUnknown,
			})
			continue
		}
		deviceKeys = append(deviceKeys, key)
	}
	if len(deviceKeys) == 0 {
		return result, nil
	}

	devicePatch := make(map[string]any, len(deviceKeys))
	for _, key := range deviceKeys {
		devicePatch[key] = values[key]
	}

	_, err := c.svc.mutate(c.bucket, c.class, func(current Settings) (Settings, error) {
		working := current
		appliedAny := false
		// Fast path: apply the whole TierDevice batch in one struct round-trip.
		// Fall back to key-by-key isolation only if the batch fails validation
		// or decoding so every valid sibling key still lands.
		if candidate, err := applyPatch(current, devicePatch); err == nil {
			if validated, err := validateSettings(candidate); err == nil {
				working = validated
				appliedAny = true
			}
		}
		if !appliedAny {
			for _, key := range deviceKeys {
				candidate, err := applyPatch(working, map[string]any{key: values[key]})
				if err != nil {
					result.Skipped = append(result.Skipped, SkippedDeviceSetting{
						Key:    key,
						Reason: SkipReasonInvalid,
					})
					continue
				}
				candidate, err = validateSettings(candidate)
				if err != nil {
					result.Skipped = append(result.Skipped, SkippedDeviceSetting{
						Key:    key,
						Reason: SkipReasonInvalid,
					})
					continue
				}
				working = candidate
				appliedAny = true
			}
		}
		if !appliedAny {
			return Settings{}, errNoDeviceSyncApplied
		}
		// Skip persistence and observer notifications when the synced values
		// match what the caller already sees, avoiding settings.json rewrites
		// on every reconnect mirror.
		if beforeVals, bErr := keyValues(current); bErr == nil {
			if afterVals, aErr := keyValues(working); aErr == nil && len(changedKeys(beforeVals, afterVals)) == 0 {
				return Settings{}, errNoDeviceSyncApplied
			}
		}
		return working, nil
	})
	if errors.Is(err, errNoDeviceSyncApplied) {
		sort.Slice(result.Skipped, func(i, j int) bool {
			return result.Skipped[i].Key < result.Skipped[j].Key
		})
		return result, nil
	}
	if err != nil {
		return SyncDeviceResult{Skipped: []SkippedDeviceSetting{}}, err
	}
	sort.Slice(result.Skipped, func(i, j int) bool {
		return result.Skipped[i].Key < result.Skipped[j].Key
	})
	return result, nil
}
