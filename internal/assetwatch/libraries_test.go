package assetwatch

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"agent-overflow/internal/soundlib"
	"agent-overflow/internal/theme"
	"agent-overflow/internal/workingsprite"
)

// changeLog records every Kind a Libraries reports, in order.
type changeLog struct {
	mu    sync.Mutex
	kinds []Kind
	seen  chan Kind
}

func newChangeLog() *changeLog { return &changeLog{seen: make(chan Kind, 64)} }

func (c *changeLog) record(kind Kind) {
	c.mu.Lock()
	c.kinds = append(c.kinds, kind)
	c.mu.Unlock()
	c.seen <- kind
}

func (c *changeLog) snapshot() []Kind {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Kind(nil), c.kinds...)
}

// await waits for the next reported change and fails unless it is want.
func (c *changeLog) await(t *testing.T, want Kind) {
	t.Helper()
	select {
	case got := <-c.seen:
		if got != want {
			t.Fatalf("change = %d, want %d", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no change of kind %d was reported", want)
	}
}

func fixedDir(dir string) func() string { return func() string { return dir } }

// newBootedLibraries boots libraries over a fresh config dir and closes
// them at cleanup, failing on a close error.
func newBootedLibraries(t *testing.T, configDir, legacyThemeMode string) (*Libraries, *changeLog) {
	t.Helper()
	changes := newChangeLog()
	libraries := NewLibraries(fixedDir(configDir), changes.record)
	libraries.Boot(legacyThemeMode)
	t.Cleanup(func() {
		if err := libraries.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return libraries, changes
}

// canonicalCue builds a conforming cue holding sampleBytes of silence.
func canonicalCue(sampleBytes int) []byte {
	out := make([]byte, 44+sampleBytes)
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1)
	binary.LittleEndian.PutUint16(out[22:24], 1)
	binary.LittleEndian.PutUint32(out[24:28], 44100)
	binary.LittleEndian.PutUint32(out[28:32], 88200)
	binary.LittleEndian.PutUint16(out[32:34], 2)
	binary.LittleEndian.PutUint16(out[34:36], 16)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(sampleBytes))
	return out
}

// Boot materializes every directory with its reference, seeds the
// appearance from the legacy mode, and arms one watcher per directory.
func TestLibrariesBootSeedsEveryDirectoryAndArmsItsWatcher(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	libraries, _ := newBootedLibraries(t, configDir, "light")

	for _, path := range []string{
		filepath.Join(configDir, theme.DirName, theme.AppearanceFileName),
		filepath.Join(configDir, workingsprite.DirName, workingsprite.ReferenceFileName),
		filepath.Join(configDir, soundlib.DirName, soundlib.ReferenceFileName),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s was not seeded: %v", path, err)
		}
	}
	themes, err := libraries.Themes()
	if err != nil {
		t.Fatal(err)
	}
	if mode := themes.Files().Appearance.Mode; mode != "light" {
		t.Fatalf("seeded mode = %q, want the legacy mode", mode)
	}
	if libraries.themeWatcher == nil || libraries.workingSpriteWatcher == nil || libraries.soundWatcher == nil {
		t.Fatalf("watchers armed: theme %v, working-sprite %v, sound %v",
			libraries.themeWatcher != nil, libraries.workingSpriteWatcher != nil, libraries.soundWatcher != nil)
	}
	if !libraries.Watching() {
		t.Fatal("Watching() = false after a clean boot")
	}
}

// Every service is built once: a second accessor call returns the same
// Service, and so the same mutex.
func TestLibrariesBuildEachServiceOnce(t *testing.T) {
	t.Parallel()
	libraries := NewLibraries(fixedDir(t.TempDir()), func(Kind) {})
	first, err := libraries.Keybindings()
	if err != nil {
		t.Fatal(err)
	}
	second, err := libraries.Keybindings()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("Keybindings() built a second service")
	}
	themes, _ := libraries.Themes()
	again, _ := libraries.Themes()
	if themes != again {
		t.Fatal("Themes() built a second service")
	}
}

// An external edit in each directory reaches the owner as that library's
// kind.
func TestLibrariesReportExternalChangesByKind(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	_, changes := newBootedLibraries(t, configDir, "")

	for _, step := range []struct {
		dir, name string
		kind      Kind
	}{
		{theme.DirName, "mine.json", Themes},
		{workingsprite.DirName, "robo.png", WorkingSprites},
		{soundlib.DirName, "bell.wav", Sounds},
	} {
		if err := os.WriteFile(filepath.Join(configDir, step.dir, step.name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		changes.await(t, step.kind)
	}
}

// The app's own writes are suppressed on the watcher over their directory,
// and a sound write reports its change itself, once.
func TestLibrariesSuppressTheirOwnWrites(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	libraries, changes := newBootedLibraries(t, configDir, "")

	if err := libraries.SetAppearance(theme.Appearance{Mode: "dark"}); err != nil {
		t.Fatalf("SetAppearance: %v", err)
	}
	appearance := filepath.Join(configDir, theme.DirName, theme.AppearanceFileName)
	if !libraries.themeWatcher.core.isSuppressed(appearance) {
		t.Fatal("the appearance write is not suppressed on the theme watcher")
	}

	if err := libraries.PutSound("desk-bell", base64.StdEncoding.EncodeToString(canonicalCue(4410))); err != nil {
		t.Fatalf("PutSound: %v", err)
	}
	cue := filepath.Join(configDir, soundlib.DirName, "desk-bell"+soundlib.FileExt)
	if !libraries.soundWatcher.core.isSuppressed(cue) {
		t.Fatal("the cue write is not suppressed on the sound watcher")
	}
	if got := changes.snapshot(); len(got) != 1 || got[0] != Sounds {
		t.Fatalf("changes after PutSound = %v, want one Sounds", got)
	}
	if err := libraries.DeleteSound("desk-bell"); err != nil {
		t.Fatalf("DeleteSound: %v", err)
	}
	if got := changes.snapshot(); len(got) != 2 || got[1] != Sounds {
		t.Fatalf("changes after DeleteSound = %v, want a second Sounds", got)
	}
}

// A refused write reports nothing.
func TestLibrariesRefusedSoundWriteReportsNoChange(t *testing.T) {
	t.Parallel()
	changes := newChangeLog()
	libraries := NewLibraries(fixedDir(t.TempDir()), changes.record)
	if err := libraries.PutSound("Desk Bell", base64.StdEncoding.EncodeToString(canonicalCue(4410))); err == nil {
		t.Fatal("PutSound accepted an id that is not one")
	}
	if err := libraries.DeleteSound("../../etc/passwd"); err == nil {
		t.Fatal("DeleteSound accepted an id that is not one")
	}
	if got := changes.snapshot(); len(got) != 0 {
		t.Fatalf("refused writes reported %v", got)
	}
}

// The write paths work before Boot and when a watcher could not start.
func TestLibrariesWritesWorkWithoutWatchers(t *testing.T) {
	t.Parallel()
	libraries := NewLibraries(fixedDir(t.TempDir()), func(Kind) {})
	if err := libraries.SetAppearance(theme.Appearance{Mode: "dark"}); err != nil {
		t.Fatalf("SetAppearance before Boot: %v", err)
	}
	if err := libraries.PutSound("desk-bell", base64.StdEncoding.EncodeToString(canonicalCue(4410))); err != nil {
		t.Fatalf("PutSound before Boot: %v", err)
	}
	if libraries.Watching() {
		t.Fatal("Watching() = true before Boot")
	}
	if err := libraries.Close(); err != nil {
		t.Fatalf("Close before Boot: %v", err)
	}
}

// Close closes every watcher, and a second Close finds nothing to close.
func TestLibrariesCloseStopsEveryWatcher(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	changes := newChangeLog()
	libraries := NewLibraries(fixedDir(configDir), changes.record)
	libraries.Boot("")
	themeWatcher, spriteWatcher, soundWatcher := libraries.themeWatcher, libraries.workingSpriteWatcher, libraries.soundWatcher

	if err := libraries.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if libraries.Watching() {
		t.Fatal("Watching() = true after Close")
	}
	for label, core := range map[string]*watcher{
		"theme": themeWatcher.core, "working-sprite": spriteWatcher.core, "sound": soundWatcher.core,
	} {
		if err := core.watcher.Add(core.dir); !errors.Is(err, fsnotify.ErrClosed) {
			t.Fatalf("the %s watcher is still open: Add = %v", label, err)
		}
	}
	if err := libraries.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// A blocked directory is degraded, not broken: Boot arms no watcher over a
// path that is a file, the reads still answer, and the theme service keeps
// the legacy mode in process and seeds it once the blocker is gone.
func TestLibrariesSurviveABlockedBoot(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	for _, dir := range []string{theme.DirName, workingsprite.DirName, soundlib.DirName} {
		if err := os.WriteFile(filepath.Join(configDir, dir), []byte("in the way"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	libraries, _ := newBootedLibraries(t, configDir, "light")
	if libraries.Watching() {
		t.Fatal("a watcher armed over a path that is a file")
	}

	themes, err := libraries.Themes()
	if err != nil {
		t.Fatal(err)
	}
	if mode := themes.Files().Appearance.Mode; mode != theme.DefaultMode {
		t.Fatalf("blocked read mode = %q, want the default", mode)
	}
	sprites, err := libraries.WorkingSprites()
	if err != nil {
		t.Fatal(err)
	}
	if files := sprites.Files(); len(files.Sprites) != 0 {
		t.Fatalf("blocked sprite listing = %+v, want empty", files.Sprites)
	}
	sounds, err := libraries.Sounds()
	if err != nil {
		t.Fatal(err)
	}
	if files := sounds.Files(); len(files.Sounds) != 0 {
		t.Fatalf("blocked sound listing = %+v, want empty", files.Sounds)
	}
	if err := libraries.PutSound("desk-bell", base64.StdEncoding.EncodeToString(canonicalCue(4410))); err == nil {
		t.Fatal("PutSound succeeded with a file sitting on the directory path")
	}

	for _, dir := range []string{theme.DirName, workingsprite.DirName, soundlib.DirName} {
		if err := os.Remove(filepath.Join(configDir, dir)); err != nil {
			t.Fatal(err)
		}
	}
	themeFiles := themes.Files()
	if themeFiles.Appearance.Mode != "light" {
		t.Fatalf("healed mode = %q, want the legacy mode the blocked boot carried", themeFiles.Appearance.Mode)
	}
	if len(themeFiles.Warnings) != 0 {
		t.Fatalf("a healed theme listing still warns: %v", themeFiles.Warnings)
	}
	if files := sprites.Files(); len(files.Warnings) != 0 {
		t.Fatalf("a healed sprite listing still warns: %v", files.Warnings)
	}
	if files := sounds.Files(); len(files.Warnings) != 0 {
		t.Fatalf("a healed sound listing still warns: %v", files.Warnings)
	}
	for _, path := range []string{
		filepath.Join(configDir, theme.DirName, theme.AppearanceFileName),
		filepath.Join(configDir, workingsprite.DirName, workingsprite.ReferenceFileName),
		filepath.Join(configDir, soundlib.DirName, soundlib.ReferenceFileName),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s was not seeded after unblocking: %v", path, err)
		}
	}
}

// Each service reads the config dir when it is first built, so one built
// before the owner set its dir does not decide where the others live.
func TestLibrariesResolveTheConfigDirPerService(t *testing.T) {
	t.Parallel()
	early, late := t.TempDir(), t.TempDir()
	current := early
	libraries := NewLibraries(func() string { return current }, func(Kind) {})
	keys, err := libraries.Keybindings()
	if err != nil {
		t.Fatal(err)
	}
	current = late
	themes, err := libraries.Themes()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(keys.Path()) != early {
		t.Fatalf("keybindings path = %q, want it under %q", keys.Path(), early)
	}
	if filepath.Dir(themes.Dir()) != late {
		t.Fatalf("themes dir = %q, want it under %q", themes.Dir(), late)
	}
}
