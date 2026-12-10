package app

import (
	"log"

	"agent-overflow/internal/assetwatch"
	"agent-overflow/internal/eventchan"
)

// assetLibraryService returns the configDir-rooted asset libraries: the theme,
// working-sprite, sound and keybindings services and the directory watchers
// over the first three. Each library reads configDir when it is first
// built: Start builds the keybindings service for the browser accelerators
// before it sets configDir, and the others at their boot, after.
func (a *App) assetLibraryService() *assetwatch.Libraries {
	a.assetLibrariesOnce.Do(func() {
		a.assetLibraries = assetwatch.NewLibraries(func() string { return a.configDir }, a.emitAssetChanged)
	})
	return a.assetLibraries
}

// emitAssetChanged projects a library change onto its event channel.
func (a *App) emitAssetChanged(kind assetwatch.Kind) {
	switch kind {
	case assetwatch.Themes:
		a.emit(eventchan.ThemeChangedSignal.Event())
	case assetwatch.WorkingSprites:
		a.emit(eventchan.WorkingSpritesChangedSignal.Event())
	case assetwatch.Sounds:
		a.emit(eventchan.SoundChangedSignal.Event())
	default:
		log.Printf("asset libraries: change of unknown kind %d not announced", kind)
	}
}

// bootAssetLibraries materializes the asset directories and arms their
// watchers. The retired settings.theme value is read raw here
// (Service.RetiredString): it is gone from the Settings struct and the next
// settings write drops it, so this one-time migration runs before any
// Update (docs/architecture/theme-system.md §6.2). Nothing fails boot.
func (a *App) bootAssetLibraries() {
	legacyThemeMode := ""
	if a.settings != nil {
		legacyThemeMode = a.settings.RetiredString("theme")
	}
	a.assetLibraryService().Boot(legacyThemeMode)
}
