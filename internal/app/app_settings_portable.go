package app

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"agent-overflow/internal/settings"
)

// ExportPortableSettings returns this computer's reviewed copyable
// preferences (settings.PortableKeys) for the computer setup flow. It never
// returns the rest of the settings snapshot.
//
//ao:scope settings:read
//ao:route selected
func (a *App) ExportPortableSettings(ctx context.Context) (settings.PortableSettings, error) {
	if a.settings == nil {
		return settings.PortableSettings{}, fmt.Errorf("settings service unavailable")
	}
	caller, err := a.settingsCaller(ctx)
	if err != nil {
		return settings.PortableSettings{}, err
	}
	return settings.Portable(caller.Get())
}

// PortableSettingsApplied names the preferences one copy wrote and the ones
// this computer's release does not have.
type PortableSettingsApplied struct {
	Applied []string `json:"applied"`
	Skipped []string `json:"skipped"`
}

// ApplyPortableSettings writes preferences copied from another computer. Every
// key must be on the reviewed allowlist; the accepted values are validated
// together and written once through the ordinary settings write, with its
// authorization, events and live reconciliation.
//
//ao:scope settings:write
//ao:route selected
func (a *App) ApplyPortableSettings(ctx context.Context, values map[string]any) (PortableSettingsApplied, error) {
	patch, skipped, err := settings.PortablePatch(values)
	if err != nil {
		return PortableSettingsApplied{}, err
	}
	result := PortableSettingsApplied{Applied: slices.Sorted(maps.Keys(patch)), Skipped: skipped}
	if result.Skipped == nil {
		result.Skipped = []string{}
	}
	if len(patch) == 0 {
		return result, nil
	}
	if _, err := a.writeSettingsPatch(ctx, patch); err != nil {
		return PortableSettingsApplied{}, err
	}
	return result, nil
}
