package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/assetwatch"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/theme"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workingsprite"
)

// newThemeTestApp builds the narrowest App that can answer the theme
// bindings: a config dir and nothing else. The themes surface touches no
// store, no provider, and no process, so it needs none of the
// session-capable fixtures — and it must never resolve the developer's
// real config dir, which is what configDir being set to t.TempDir()
// guarantees.
func newThemeTestApp(t *testing.T) (*App, string) {
	t.Helper()
	configDir := t.TempDir()
	return &App{configDir: configDir}, configDir
}

func TestGetThemeFilesAndSetAppearanceRoundTrip(t *testing.T) {
	t.Parallel()
	app, configDir := newThemeTestApp(t)

	files, err := app.GetThemeFiles()
	if err != nil {
		t.Fatalf("GetThemeFiles: %v", err)
	}
	if files.Dir != filepath.Join(configDir, theme.DirName) {
		t.Fatalf("dir = %q, want the themes subdirectory of %q", files.Dir, configDir)
	}
	if files.Appearance != theme.DefaultAppearance() {
		t.Fatalf("appearance = %+v, want defaults", files.Appearance)
	}

	if err := os.MkdirAll(files.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"name":"Mine","dark":{"colors":{"accent":"#ff0000"}}}`
	if err := os.WriteFile(filepath.Join(files.Dir, "mine.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.SetAppearance(theme.Appearance{Mode: "dark", UITheme: "mine", WindowBackground: "#0a0a0a"}); err != nil {
		t.Fatalf("SetAppearance: %v", err)
	}

	files, err = app.GetThemeFiles()
	if err != nil {
		t.Fatalf("GetThemeFiles: %v", err)
	}
	if len(files.Themes) != 1 || files.Themes[0].ID != "mine" || files.Themes[0].Raw != raw {
		t.Fatalf("themes = %+v, want the file's bytes verbatim under id \"mine\"", files.Themes)
	}
	if files.Appearance.UITheme != "mine" || files.Appearance.Mode != "dark" {
		t.Fatalf("appearance = %+v", files.Appearance)
	}
	if files.Appearance.CodeTheme != theme.DefaultCodeTheme {
		t.Fatalf("unset code axis = %q, want the default", files.Appearance.CodeTheme)
	}
	if len(files.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", files.Warnings)
	}
}

func TestSetAppearanceRejectsInvalidSelection(t *testing.T) {
	t.Parallel()
	app, _ := newThemeTestApp(t)
	err := app.SetAppearance(theme.Appearance{Mode: "midnight"})
	if err == nil {
		t.Fatal("an out-of-enum mode was accepted")
	}
	if !strings.Contains(err.Error(), "midnight") {
		t.Fatalf("error %q does not name the rejected value", err)
	}
}

func TestWindowBackgroundReplaysBootAndLiveColor(t *testing.T) {
	t.Parallel()
	app, _ := newThemeTestApp(t)
	bus := transport.NewEventBus(8)
	defer bus.Close()
	app.SetEventBus(bus)
	cursor := map[string]uint64{string(eventchan.WindowBackground): 0}
	app.seedWindowBackground()
	if got := bus.Replay(cursor); len(got) != 0 {
		t.Fatalf("fresh boot published a color: %v", got)
	}
	if err := app.SetAppearance(theme.Appearance{WindowBackground: "#fdf6e3"}); err != nil {
		t.Fatal(err)
	}
	check := func(seq uint64, want string) {
		t.Helper()
		got := bus.Replay(cursor)
		if len(got) != 1 || got[0].Gap || got[0].Seq != seq {
			t.Fatalf("replay = %+v, want only %s at %d", got, want, seq)
		}
		var frame struct{ Data string }
		if err := json.Unmarshal(got[0].WireBytes, &frame); err != nil || frame.Data != want {
			t.Fatalf("replay = %s, want %s (%v)", got[0].WireBytes, want, err)
		}
	}
	app.seedWindowBackground()
	check(1, "#fdf6e3")
	if err := app.SetWindowBackgroundColor(" #16161E "); err != nil {
		t.Fatal(err)
	}
	if err := app.SetWindowBackgroundColor("red"); err == nil {
		t.Fatal("invalid color accepted")
	}
	check(2, "#16161E")
}

func TestSetWindowBackgroundColorValidatesThenApplies(t *testing.T) {
	t.Parallel()
	app, _ := newThemeTestApp(t)

	// No native window (the headless WSL backend shape): a valid color
	// is satisfied as far as this process can satisfy it.
	if err := app.SetWindowBackgroundColor("#1a1b26"); err != nil {
		t.Fatalf("SetWindowBackgroundColor with no window: %v", err)
	}

	var applied [3]uint8
	calls := 0
	app.setWindowBackground = func(red, green, blue uint8) error {
		applied = [3]uint8{red, green, blue}
		calls++
		return nil
	}
	if err := app.SetWindowBackgroundColor("#1A1B26"); err != nil {
		t.Fatalf("SetWindowBackgroundColor: %v", err)
	}
	if calls != 1 || applied != [3]uint8{0x1a, 0x1b, 0x26} {
		t.Fatalf("applied %v after %d calls", applied, calls)
	}

	for _, bad := range []string{"", "1a1b26", "#abc", "rgb(0,0,0)", "oklch(0.2 0 0)"} {
		if err := app.SetWindowBackgroundColor(bad); err == nil {
			t.Fatalf("SetWindowBackgroundColor(%q) accepted a non-color", bad)
		}
	}
	if calls != 1 {
		t.Fatalf("a rejected color still reached the window (%d calls)", calls)
	}
}

// The retirement migration, end to end: an existing settings.json carries
// `theme` as a plain JSON key that the Settings struct no longer has, and
// the boot must still find it and seed appearance.json's mode with it. This
// is the whole user-visible promise of retiring the field: someone who chose
// Light two releases ago does not get a dark app back.
func TestBootAssetLibrariesSeedsModeFromRetiredSettingsField(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	settingsPath := filepath.Join(configDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"theme":"light","notifyQuietWhen":"never"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := settings.NewService(configDir)
	// The typed read cannot see it any more, which is exactly why the
	// migration goes through the raw accessor.
	if svc.Get().NotifyQuietWhen != "never" {
		t.Fatalf("sanity: settings file did not load")
	}

	app := &App{configDir: configDir, settings: svc}
	app.bootAssetLibraries()
	t.Cleanup(func() {
		if err := app.assetLibraryService().Close(); err != nil {
			t.Errorf("close asset libraries: %v", err)
		}
	})

	files, err := app.GetThemeFiles()
	if err != nil {
		t.Fatalf("GetThemeFiles: %v", err)
	}
	if files.Appearance.Mode != "light" {
		t.Fatalf("seeded mode = %q, want the retired settings.theme value", files.Appearance.Mode)
	}

	// A retired key is NOT republished: the next settings write drops it,
	// which is the whole point of retiring rather than preserving. That is
	// safe precisely because of the ordering above: bootAssetLibraries runs
	// on the boot path, before any Update can reach the file, so the value is
	// consumed before it is dropped. Pinned here because the reverse order
	// would silently lose an upgrading user's choice.
	if _, err := svc.Update(map[string]any{"notifyQuietWhen": "threadVisible"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := svc.RetiredString("theme"); got != "" {
		t.Fatalf("retired theme survived a write = %q, want it dropped", got)
	}
	// The seed is untouched by that, because it lives in its own file now.
	files, err = app.GetThemeFiles()
	if err != nil {
		t.Fatalf("GetThemeFiles: %v", err)
	}
	if files.Appearance.Mode != "light" {
		t.Fatalf("mode after the legacy key was dropped = %q, want light", files.Appearance.Mode)
	}
}

// newWorkingSpriteTestApp builds the narrowest App that can answer the
// working-sprite binding: a config dir and nothing else.
func newWorkingSpriteTestApp(t *testing.T) (*App, string) {
	t.Helper()
	configDir := t.TempDir()
	return &App{configDir: configDir}, configDir
}

func TestGetSpinnerFilesListsUserSprites(t *testing.T) {
	t.Parallel()
	app, configDir := newWorkingSpriteTestApp(t)

	files, err := app.GetSpinnerFiles()
	if err != nil {
		t.Fatalf("GetSpinnerFiles: %v", err)
	}
	if files.Dir != filepath.Join(configDir, workingsprite.DirName) {
		t.Fatalf("dir = %q, want the custom sprites subdirectory of %q", files.Dir, configDir)
	}
	if len(files.Sprites) != 0 || len(files.Warnings) != 0 {
		t.Fatalf("a fresh install answered %+v, want an empty, warning-free listing", files)
	}

	if err := os.MkdirAll(files.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', 0xff}
	manifest := `{"frames":8,"frameMs":100}`
	if err := os.WriteFile(filepath.Join(files.Dir, "robo-papers.png"), png, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files.Dir, "robo-papers.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	files, err = app.GetSpinnerFiles()
	if err != nil {
		t.Fatalf("GetSpinnerFiles: %v", err)
	}
	if len(files.Sprites) != 1 || files.Sprites[0].ID != "robo-papers" {
		t.Fatalf("sprites = %+v, want one under id \"robo-papers\"", files.Sprites)
	}
	if files.Sprites[0].Manifest != manifest {
		t.Fatalf("manifest = %q, want the file's bytes verbatim", files.Sprites[0].Manifest)
	}
	decoded, err := base64.StdEncoding.DecodeString(files.Sprites[0].PNG)
	if err != nil {
		t.Fatalf("png is not base64: %v", err)
	}
	if string(decoded) != string(png) {
		t.Fatalf("decoded strip = %v, want the file's bytes verbatim", decoded)
	}
	if len(files.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", files.Warnings)
	}
}

// Each library change reaches its own event channel.
func TestEmitAssetChangedProjectsEachKind(t *testing.T) {
	t.Parallel()
	app := &App{configDir: t.TempDir()}
	var got []string
	app.setTestEmitHook(func(name string, _ any) { got = append(got, name) })
	for _, kind := range []assetwatch.Kind{assetwatch.Themes, assetwatch.WorkingSprites, assetwatch.Sounds} {
		app.emitAssetChanged(kind)
	}
	want := []string{eventchan.ThemeChanged.String(), eventchan.WorkingSpritesChanged.String(), eventchan.SoundChanged.String()}
	if !slices.Equal(got, want) {
		t.Fatalf("emitted %v, want %v", got, want)
	}
}

// Shutdown closes the watchers the boot armed, as one recorded step.
// Serial: newFullyWiredTestApp sets the environment.
func TestShutdownClosesBootedAssetLibraryWatchers(t *testing.T) {
	app, rec := newFullyWiredTestApp(t)
	app.bootAssetLibraries()
	if !app.assetLibraryService().Watching() {
		t.Fatal("sanity: the boot armed no asset watcher")
	}
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !slices.Contains(rec.snapshot(), "close asset library watchers") {
		t.Fatalf("steps %v do not close the asset library watchers", rec.snapshot())
	}
	if app.assetLibraryService().Watching() {
		t.Fatal("an asset watcher is still armed after Shutdown")
	}
}

// Start refreshes the browser accelerators, which builds the keybindings
// service, before it sets configDir. The theme, working-sprite and sound
// libraries are built later, at their boot, and must resolve under the
// configDir set by then rather than under whatever an earlier library saw.
func TestAssetLibrariesResolveConfigDirWhenEachIsBuilt(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.refreshBrowserAccelerators()
	configDir := t.TempDir()
	app.configDir = configDir
	app.bootAssetLibraries()
	t.Cleanup(func() {
		if err := app.assetLibraryService().Close(); err != nil {
			t.Errorf("close asset libraries: %v", err)
		}
	})

	themes, err := app.GetThemeFiles()
	if err != nil {
		t.Fatal(err)
	}
	sprites, err := app.GetSpinnerFiles()
	if err != nil {
		t.Fatal(err)
	}
	sounds, err := app.GetSoundFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{themes.Dir, sprites.Dir, sounds.Dir} {
		if filepath.Dir(dir) != configDir {
			t.Fatalf("library dir %q is not under the config dir %q", dir, configDir)
		}
	}
}
