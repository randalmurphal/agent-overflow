package frontendclient

import (
	"context"
	"errors"
	"log"
	"sync"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/assetwatch"
	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/externalurl"
	"agent-overflow/internal/highlight"
	"agent-overflow/internal/highlightapp"
	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/soundlib"
	"agent-overflow/internal/sshsetup"
	"agent-overflow/internal/theme"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/uitrace"
	"agent-overflow/internal/workingsprite"
)

// Only these methods are registered on the local controller. Their names use
// the existing App wire IDs; all actual behavior stays in its owning package.
type service struct {
	ctx                context.Context
	cancel             context.CancelFunc
	cfg                Config
	computers          *attachedbackends.Manager
	bus                *transport.EventBus
	theme              *theme.Service
	workingSprite      *workingsprite.Service
	sound              *soundlib.Service
	keys               *keybindings.Service
	highlight          *highlightapp.Service
	updater            *appupdate.Service
	errors             *uitrace.Tracer
	ssh                *sshsetup.Manager
	nameWatch          *assetwatch.DeviceNameWatcher
	themeWatch         *assetwatch.ThemeWatcher
	workingSpriteWatch *assetwatch.WorkingSpriteWatcher
	soundWatch         *assetwatch.SoundWatcher
	mu                 sync.Mutex
	closed             bool
	jobs               sync.WaitGroup
}

func newService(ctx context.Context, cancel context.CancelFunc, cfg Config, computers *attachedbackends.Manager, bus *transport.EventBus) (*service, error) {
	s := &service{ctx: ctx, cancel: cancel, cfg: cfg, computers: computers, bus: bus, ssh: sshsetup.New(sshsetup.OSRunner{})}
	s.highlight = highlightapp.New(highlightapp.Config{IsShuttingDown: func() bool { return ctx.Err() != nil }})
	s.updater = appupdate.New(cfg.Version, appupdate.Deps{
		Context:        func() context.Context { return ctx },
		IsShuttingDown: func() bool { return ctx.Err() != nil }, Emit: s.emit,
	})
	var err error
	if s.theme, err = theme.New(cfg.ConfigDir); err != nil {
		return nil, err
	}
	if s.workingSprite, err = workingsprite.New(cfg.ConfigDir); err != nil {
		return nil, err
	}
	if s.sound, err = soundlib.New(cfg.ConfigDir); err != nil {
		return nil, err
	}
	if s.keys, err = keybindings.New(cfg.ConfigDir); err != nil {
		return nil, err
	}
	if s.errors, err = uitrace.NewErrors(cfg.ConfigDir); err != nil {
		return nil, err
	}
	// Failed seeding is retained by the services and returned with their file
	// warnings; a read-only configuration does not prevent opening the frontend.
	if err := s.theme.EnsureBoot("system"); err != nil {
		log.Printf("frontend client: theme files: %v", err)
	}
	if err := s.workingSprite.EnsureBoot(); err != nil {
		log.Printf("frontend client: working-sprite files: %v", err)
	}
	if err := s.sound.EnsureBoot(); err != nil {
		log.Printf("frontend client: sound files: %v", err)
	}
	s.themeWatch, err = assetwatch.NewThemeWatcher(s.theme.Dir(), func() { s.emit(eventchan.ThemeChangedSignal.Event()) })
	if err != nil {
		log.Printf("frontend client: theme watcher: %v", err)
	}
	s.workingSpriteWatch, err = assetwatch.NewWorkingSpriteWatcher(s.workingSprite.Dir(), func() { s.emit(eventchan.WorkingSpritesChangedSignal.Event()) })
	if err != nil {
		log.Printf("frontend client: working-sprite watcher: %v", err)
	}
	s.soundWatch, err = assetwatch.NewSoundWatcher(s.sound.Dir(), func() { s.emit(eventchan.SoundChangedSignal.Event()) })
	if err != nil {
		log.Printf("frontend client: sound watcher: %v", err)
	}
	s.nameWatch, err = assetwatch.NewDeviceNameWatcher(cfg.DeviceName.Path(), func() {
		name, err := s.GetDeviceName()
		if err != nil {
			log.Printf("device name: %v", err)
			return
		}
		s.deviceNameChanged(name)
	})
	if err != nil {
		log.Printf("device name watcher: %v", err)
	}
	// One observer for every mutation of the set, the same shape the
	// desktop with a backend emits (attachedbackends.SetChange).
	computers.SetChanged(func(change attachedbackends.SetChange) {
		s.emit(attachedbackends.SetChangedChannel.With(change))
	})
	if cfg.ConfigureUpdater != nil {
		cfg.ConfigureUpdater(s.updater)
	}
	return s, nil
}

func (s *service) emit(evt eventchan.Event) {
	if s.ctx.Err() != nil {
		return
	}
	if _, err := s.bus.EmitEvent(evt); err != nil {
		log.Printf("frontend client: event: %v", err)
	}
}

func (s *service) close() {
	s.mu.Lock()
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	// Before the joins below: an own-device sync waiting on an
	// introduction's redemption returns once it is cancelled.
	s.computers.BeginClose()
	s.ssh.Close()
	s.jobs.Wait()
	s.computers.WaitOwnDevices()
	s.computers.Close()
	for _, entry := range []struct {
		name string
		fn   func() error
	}{
		{"device name watcher", s.nameWatch.Close},
		{"theme watcher", s.themeWatch.Close},
		{"working-sprite watcher", s.workingSpriteWatch.Close},
		{"sound watcher", s.soundWatch.Close},
	} {
		if err := entry.fn(); err != nil {
			log.Printf("frontend client: close %s: %v", entry.name, err)
		}
	}
	s.bus.Close()
}

func (s *service) ListBackends() ([]attachedbackends.Attached, error) {
	rows, err := s.computers.List()
	if rows == nil {
		rows = []attachedbackends.Attached{}
	}
	return rows, err
}

func (s *service) AddBackend(link string) (attachedbackends.Attachment, error) {
	attachment, err := s.computers.Add(s.ctx, link)
	if err != nil {
		return attachment, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return attachment, errors.New("This frontend is closing.")
	}
	s.jobs.Go(func() {
		err := s.computers.Await(s.ctx, attachment.ID)
		outcome := attachedbackends.AttachOutcome{ID: attachment.ID, Attached: err == nil}
		if err != nil {
			outcome.Error = err.Error()
		}
		if outcome.Attached {
			s.computers.WakeOwnDevices()
		}
		s.emit(attachedbackends.AttachChannel.With(outcome))
	})
	return attachment, nil
}

func (s *service) RepairBackendAddress(ctx context.Context, id, endpoint string) (string, error) {
	return s.computers.RepairAddress(ctx, id, endpoint)
}

// RemoveBackend takes the host's `abandon` parameter and ignores it: a
// frontend-only desktop keeps no store, so it holds no agent thread
// requests to abandon. The signature matches so one wire shape serves both.
func (s *service) RemoveBackend(id string, _ bool) error   { return s.computers.Remove(id) }
func (s *service) RenameBackend(id, nickname string) error { return s.computers.Rename(id, nickname) }
func (s *service) StartSSHConnection(request sshsetup.Request) (sshsetup.Status, error) {
	return s.ssh.Begin(s.ctx, request)
}
func (s *service) GetSSHConnection(id string) (sshsetup.Status, error) { return s.ssh.Get(id) }
func (s *service) ConfirmSSHConnection(ctx context.Context, id, number string) error {
	return s.ssh.Confirm(ctx, id, number)
}
func (s *service) CancelSSHConnection(id string) error { s.ssh.Cancel(id); return nil }
func (s *service) StartSSHComputer(ctx context.Context, request sshsetup.Request) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	return s.ssh.Start(ctx, request)
}

func (s *service) Version() string { return s.cfg.Version }

func (s *service) CheckForUpdate() (appupdate.UpdateAvailability, error) {
	return s.updater.CheckForUpdate()
}
func (s *service) ListReleases() ([]appupdate.ReleaseSummary, error) {
	rows, err := s.updater.ListReleases()
	if rows == nil {
		rows = []appupdate.ReleaseSummary{}
	}
	return rows, err
}
func (s *service) DownloadUpdate(tag string) error { return s.updater.DownloadUpdate(tag) }
func (s *service) RestartToUpdate() error          { return s.updater.RestartToUpdate(nil) }

// No backend layout exists to migrate. Subsequent layout writes stay in this
// frontend's storage, just as they do in the ordinary desktop and phone.
func (s *service) GetUIState() map[string]string       { return map[string]string{} }
func (s *service) GetThemeFiles() (theme.Files, error) { return s.theme.Files(), nil }
func (s *service) SetAppearance(value theme.Appearance) error {
	s.themeWatch.Suppress(s.theme.AppearancePath())
	defer s.themeWatch.Suppress(s.theme.AppearancePath())
	return s.theme.SetAppearance(value)
}
func (s *service) SetWindowBackgroundColor(hex string) error {
	r, g, b, err := theme.ParseHexColor(hex)
	if err == nil && s.cfg.SetWindowBackground != nil {
		s.cfg.SetWindowBackground(r, g, b)
	}
	return err
}
func (s *service) GetSpinnerFiles() (workingsprite.Files, error) {
	return s.workingSprite.Files(), nil
}
func (s *service) GetSoundFiles() (soundlib.Files, error) { return s.sound.Files(), nil }

// The cue library is this installation's, on the machine whose speakers play
// it, so the controller owns the same three methods App does rather than
// routing them to an execution computer.
func (s *service) PutSoundFile(id string, wavBase64 string) error {
	wav, err := soundlib.DecodeWAV(id, wavBase64)
	if err != nil {
		return err
	}
	path, err := s.sound.Path(id)
	if err != nil {
		return err
	}
	s.soundWatch.Suppress(path)
	defer s.soundWatch.Suppress(path)
	if err := s.sound.Put(id, wav); err != nil {
		return err
	}
	s.emit(eventchan.SoundChangedSignal.Event())
	return nil
}

func (s *service) DeleteSoundFile(id string) error {
	path, err := s.sound.Path(id)
	if err != nil {
		return err
	}
	s.soundWatch.Suppress(path)
	defer s.soundWatch.Suppress(path)
	if err := s.sound.Delete(id); err != nil {
		return err
	}
	s.emit(eventchan.SoundChangedSignal.Event())
	return nil
}

func (s *service) GetKeybindings() (keybindings.LoadResult, error) { return s.keys.Get(), nil }
func (s *service) UpdateKeybindings(value []keybindings.Keybinding) error {
	if err := s.keys.Update(value); err != nil {
		return err
	}
	s.emit(eventchan.KeybindingsUpdatedSignal.Event())
	return nil
}
func (s *service) ResetKeybindings() error {
	if err := s.keys.Reset(); err != nil {
		return err
	}
	s.emit(eventchan.KeybindingsUpdatedSignal.Event())
	return nil
}
func (s *service) HighlightClassNames() []string  { return highlight.ClassNames() }
func (s *service) HighlightSchemaVersion() string { return highlight.SchemaVersion() }
func (s *service) HighlightCode(req highlightapp.CodeRequest) (highlightapp.Result, error) {
	return s.highlight.Code(req.Lang, req.Source)
}
func (s *service) HighlightPatch(req highlightapp.PatchRequest) (highlightapp.Result, error) {
	return s.highlight.Patch(req.Path, req.Patch)
}
func (s *service) ReportFrontendErrorBatch(lines []string) (string, error) {
	return s.errors.Append(lines)
}
func (s *service) OpenExternalURL(rawURL string) error { return externalurl.Open(s.ctx, rawURL) }

func (s *service) GetDeviceName() (string, error) { return s.cfg.DeviceName.Get() }
func (s *service) SetDeviceName(name string) error {
	if err := s.cfg.DeviceName.Set(name); err != nil {
		return err
	}
	current, err := s.cfg.DeviceName.Get()
	if err != nil {
		return err
	}
	if s.nameWatch == nil {
		s.deviceNameChanged(current)
	}
	return nil
}

func (s *service) deviceNameChanged(name string) {
	s.computers.SyncDeviceName()
	s.emit(appidentity.BackendNameChangedChannel.With(appidentity.BackendNameChangedEvent{Name: name}))
}

func (s *service) DiscoverComputers(ctx context.Context) ([]attachedbackends.DiscoveredComputer, error) {
	return s.computers.Discover(ctx, nil)
}
