package settings

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ClientPreferencesUIStateKey is the single ui_state key in each client/device
// bucket that holds the frontend-owned UI preferences JSON document.
// Go treats the payload as an opaque, size-bounded JSON object so adding or
// changing a purely UI preference requires zero Go or wire schema changes.
const ClientPreferencesUIStateKey = "client:preferences"

// MaxClientPreferencesBytes caps one screen's opaque client-preferences JSON
// document (far above normal UI preference sizes while protecting storage and
// wire frames from unbounded writes).
const MaxClientPreferencesBytes = 64 * 1024

// LegacyClientPreferenceDeviceKeys names the 18 display-only keys that moved
// from Go TierDevice settings into the frontend-owned client-preferences blob.
// Used by the unexpiring boot migration to fold upgrading users' saved rows
// into ClientPreferencesUIStateKey and clean up the old typed rows.
var LegacyClientPreferenceDeviceKeys = []string{
	"timestampFormat",
	"sansFont",
	"monoFont",
	"fontSize",
	"diffWordWrap",
	"collapseDiffPreviews",
	"composerMeterStyle",
	"composerMeterLabel",
	"composerMeterContextIcon",
	"composerShowMeter5h",
	"composerShowMeter7d",
	"composerShowMeterContext",
	"composerShowUsageTokens",
	"composerShowUsageCost",
	"streamingEnabled",
	"lowPowerMode",
	"paneDensity",
	"activityRunLiveDefault",
	"activityRunWindowRows",
	"usagePeriod",
	"spinnerVerbsEnabled",
	"spinnerAnimationsEnabled",
	"spinnerCustomVerbs",
	"spinnerBuiltinVerbsDisabled",
	"spinnerDisabledAnimations",
	"spinnerCompactionAnimation",
}

// LegacyClientPreferenceUserKeys names the 5 frontend-only preference keys
// that moved from Go TierUser settings into the frontend-owned
// client-preferences blob.
var LegacyClientPreferenceUserKeys = []string{
	"confirmArchive",
	"confirmDelete",
	"autoPinNewThreads",
	"defaultThreadEnvMode",
	"projectSortMode",
}

// ValidateClientPreferencesJSON ensures raw is a bounded JSON object. Both
// App.SetClientPreferences and frontendclient.service.SetClientPreferences
// call this so every surface enforces the exact same contract.
func ValidateClientPreferencesJSON(raw string) error {
	if len(raw) == 0 {
		return errors.New("client preferences payload must not be empty")
	}
	if len(raw) > MaxClientPreferencesBytes {
		return fmt.Errorf("client preferences payload is %d bytes, max is %d", len(raw), MaxClientPreferencesBytes)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return fmt.Errorf("client preferences must be valid JSON object: %w", err)
	}
	if obj == nil {
		return errors.New("client preferences must be a JSON object")
	}
	return nil
}
