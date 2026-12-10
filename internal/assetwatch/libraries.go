package assetwatch

import (
	"errors"
	"log"
	"sync"

	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/soundlib"
	"agent-overflow/internal/theme"
	"agent-overflow/internal/workingsprite"
)

// Kind names the library whose content changed.
type Kind int

const (
	Themes Kind = iota + 1
	WorkingSprites
	Sounds
)

// Libraries owns the configDir-rooted client asset libraries: the themes,
// working-sprite, sound and keybindings services, built on first use, and
// the live-reload watchers over the first three directories.
//
// Changed is called once per debounced external change and once per
// successful sound write. The owner projects it onto its event channels.
type Libraries struct {
	configDir func() string
	changed   func(Kind)

	themes         lazy[*theme.Service]
	workingSprites lazy[*workingsprite.Service]
	sounds         lazy[*soundlib.Service]
	keybindings    lazy[*keybindings.Service]

	// mu guards the watchers: Boot arms them, the write paths read them for
	// suppression and Close takes them.
	mu                   sync.Mutex
	themeWatcher         *ThemeWatcher
	workingSpriteWatcher *WorkingSpriteWatcher
	soundWatcher         *SoundWatcher
}

// NewLibraries returns libraries rooted at the directory configDir returns.
// Each service reads it when it is first built, so a library first used
// before the owner knows its config dir does not fix that answer for the
// others. A service resolves an empty dir to its default. Both arguments
// are required.
func NewLibraries(configDir func() string, changed func(Kind)) *Libraries {
	return &Libraries{configDir: configDir, changed: changed}
}

// lazy builds a value once and keeps its construction error.
type lazy[T any] struct {
	once  sync.Once
	value T
	err   error
}

func (l *lazy[T]) get(build func() (T, error)) (T, error) {
	l.once.Do(func() { l.value, l.err = build() })
	return l.value, l.err
}

// Themes returns the themes-directory service. The error covers
// construction only (no writable config path).
func (l *Libraries) Themes() (*theme.Service, error) {
	return l.themes.get(func() (*theme.Service, error) { return theme.New(l.configDir()) })
}

// WorkingSprites returns the custom working-sprites directory service.
func (l *Libraries) WorkingSprites() (*workingsprite.Service, error) {
	return l.workingSprites.get(func() (*workingsprite.Service, error) { return workingsprite.New(l.configDir()) })
}

// Sounds returns the custom notification-cue directory service.
func (l *Libraries) Sounds() (*soundlib.Service, error) {
	return l.sounds.get(func() (*soundlib.Service, error) { return soundlib.New(l.configDir()) })
}

// Keybindings returns the persisted keybindings service.
func (l *Libraries) Keybindings() (*keybindings.Service, error) {
	return l.keybindings.get(func() (*keybindings.Service, error) { return keybindings.New(l.configDir()) })
}

// Boot materializes the themes, spinners and sounds directories with their
// generated references and arms a watcher over each. legacyThemeMode is the
// retired settings.theme value, which seeds appearance.json when it is
// absent. Nothing fails boot: a directory that cannot be created costs live
// reload and its reference, the services retry the seed on the next read,
// and a watcher that cannot start is logged and skipped.
func (l *Libraries) Boot(legacyThemeMode string) {
	themes, err := l.Themes()
	bootLibrary(l, "theme", themes, err, func(s *theme.Service) error { return s.EnsureBoot(legacyThemeMode) }, &l.themeWatcher, Themes, NewThemeWatcher)
	sprites, err := l.WorkingSprites()
	bootLibrary(l, "working-sprite", sprites, err, (*workingsprite.Service).EnsureBoot, &l.workingSpriteWatcher, WorkingSprites, NewWorkingSpriteWatcher)
	sounds, err := l.Sounds()
	bootLibrary(l, "sound", sounds, err, (*soundlib.Service).EnsureBoot, &l.soundWatcher, Sounds, NewSoundWatcher)
}

// bootLibrary seeds one library's directory and arms its watcher into slot,
// reporting the watcher's changes as kind.
func bootLibrary[S interface{ Dir() string }, W any](l *Libraries, label string, service S, err error, ensure func(S) error, slot **W, kind Kind, start func(dir string, emit func()) (*W, error)) {
	if err != nil {
		log.Printf("%s directory unavailable: %v", label, err)
		return
	}
	if err := ensure(service); err != nil {
		log.Printf("%s directory setup: %v", label, err)
	}
	watcher, err := start(service.Dir(), func() { l.changed(kind) })
	if err != nil {
		log.Printf("%s watcher unavailable: %v", label, err)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	*slot = watcher
}

// SetAppearance validates and atomically persists the appearance selection.
// Its file events are suppressed before and after the write, since they
// arrive after os.Rename returns: the caller already knows what it wrote.
func (l *Libraries) SetAppearance(appearance theme.Appearance) error {
	service, err := l.Themes()
	if err != nil {
		return err
	}
	path := service.AppearancePath()
	l.suppressTheme(path)
	defer l.suppressTheme(path)
	return service.SetAppearance(appearance)
}

// PutSound validates and stores one custom cue sent base64-encoded. Each
// sound write's watcher events are suppressed, so a successful write reports
// the Sounds change itself for the other screens attached to this backend.
func (l *Libraries) PutSound(id string, wavBase64 string) error {
	// The size is checked before the decode, inside soundlib.DecodeWAV.
	wav, err := soundlib.DecodeWAV(id, wavBase64)
	if err != nil {
		return err
	}
	return l.writeSound(id, func(service *soundlib.Service) error { return service.Put(id, wav) })
}

// DeleteSound removes one custom cue; a cue that is not there is not an error.
func (l *Libraries) DeleteSound(id string) error {
	return l.writeSound(id, func(service *soundlib.Service) error { return service.Delete(id) })
}

func (l *Libraries) writeSound(id string, write func(*soundlib.Service) error) error {
	service, err := l.Sounds()
	if err != nil {
		return err
	}
	// Path validates the id, so a wire string never reaches the
	// suppression ledger or a filesystem path built from it.
	path, err := service.Path(id)
	if err != nil {
		return err
	}
	l.suppressSound(path)
	defer l.suppressSound(path)
	if err := write(service); err != nil {
		return err
	}
	l.changed(Sounds)
	return nil
}

func (l *Libraries) suppressTheme(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.themeWatcher.Suppress(path)
}

func (l *Libraries) suppressSound(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.soundWatcher.Suppress(path)
}

// Watching reports whether Boot armed any watcher that Close has not closed.
func (l *Libraries) Watching() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.themeWatcher != nil || l.workingSpriteWatcher != nil || l.soundWatcher != nil
}

// Close closes every armed watcher and joins its loop. A second Close finds
// nothing armed.
func (l *Libraries) Close() error {
	l.mu.Lock()
	themeWatcher, workingSpriteWatcher, soundWatcher := l.themeWatcher, l.workingSpriteWatcher, l.soundWatcher
	l.themeWatcher, l.workingSpriteWatcher, l.soundWatcher = nil, nil, nil
	l.mu.Unlock()
	return errors.Join(themeWatcher.Close(), workingSpriteWatcher.Close(), soundWatcher.Close())
}
