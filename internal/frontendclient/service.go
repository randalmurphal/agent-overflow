package frontendclient

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/assetwatch"
	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/editor"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/externalurl"
	"agent-overflow/internal/forgeapi"
	"agent-overflow/internal/highlight"
	"agent-overflow/internal/highlightapp"
	"agent-overflow/internal/keybindings"
	"agent-overflow/internal/secret"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/soundlib"
	"agent-overflow/internal/sshsetup"
	"agent-overflow/internal/theme"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/uitrace"
	"agent-overflow/internal/workgroup"
	"agent-overflow/internal/workingsprite"
)

// Only these methods are registered on the local controller. Their names use
// the existing App wire IDs; all actual behavior stays in its owning package.
type service struct {
	transport     *transport.Server
	ctx           context.Context
	cancel        context.CancelFunc
	cfg           Config
	computers     *attachedbackends.Manager
	bus           *transport.EventBus
	theme         *theme.Service
	workingSprite *workingsprite.Service
	sound         *soundlib.Service
	keys          *keybindings.Service
	highlight     *highlightapp.Service
	updater       *appupdate.Service
	errors        *uitrace.Tracer
	uiTrace       *uitrace.Tracer
	ssh           *sshsetup.Manager
	// forge is the forge API transport the SSH install's GitLab release
	// feed reads through, as the desktop's does. Nothing dials until a
	// request; close ends it.
	forge              *forgeapi.Service
	nameWatch          *assetwatch.DeviceNameWatcher
	themeWatch         *assetwatch.ThemeWatcher
	workingSpriteWatch *assetwatch.WorkingSpriteWatcher
	soundWatch         *assetwatch.SoundWatcher
	// jobs joins the attachment settlements; close stops it before it
	// cancels ctx, so a job either starts before close or is refused.
	jobs    workgroup.Group
	prefsMu sync.Mutex
}

func newService(ctx context.Context, cancel context.CancelFunc, cfg Config, computers *attachedbackends.Manager, bus *transport.EventBus) (*service, error) {
	s := &service{ctx: ctx, cancel: cancel, cfg: cfg, computers: computers, bus: bus}
	gitlab := appupdate.ForgeGitLab(func() (*forgeapi.Service, error) { return s.forge, nil })
	s.ssh = sshsetup.New(ctx, sshsetup.Deps{Runner: sshsetup.OSRunner{}, Attacher: sshAttacher{s}, Release: sshsetup.NewRelease(cfg.Version, gitlab)})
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
	if s.uiTrace, err = uitrace.New(cfg.ConfigDir); err != nil {
		return nil, err
	}
	// The controller has no host retention setting, so prune stale bookmarks
	// once at boot using the product default (30 days).
	if _, err := uitrace.PruneBookmarksOlderThan(cfg.ConfigDir, time.Now().AddDate(0, 0, -30)); err != nil {
		log.Printf("frontend client: prune ui trace bookmarks: %v", err)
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
	if s.forge, err = forgeapi.New(forgeapi.Options{Version: cfg.Version, TokenSource: forgeapi.CLITokenSource{Run: forgeapi.ExecProcess}}); err != nil {
		return nil, err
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
	s.jobs.Stop()
	s.cancel()
	// Before the joins below: an own-device sync waiting on an
	// introduction's redemption returns once it is cancelled.
	s.computers.BeginClose()
	s.ssh.Close()
	s.jobs.Wait()
	s.computers.WaitOwnDevices()
	s.computers.Close()
	s.forge.Close()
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
	if !s.jobs.Go(func() {
		// The outcome is announced on backend:attach.
		_ = s.settleAttachment(s.ctx, attachment)
	}) {
		return attachment, errors.New("This frontend is closing.") //nolint:staticcheck // ST1005: the user sees this sentence as written.
	}
	return attachment, nil
}

// settleAttachment waits for one confirmation and announces how it ended.
func (s *service) settleAttachment(ctx context.Context, attachment attachedbackends.Attachment) error {
	err := s.computers.Await(ctx, attachment.ID, attachment.SessionID)
	if errors.Is(err, attachedbackends.ErrPairingReplaced) {
		// A later pairing's own wait announces how it ends.
		return err
	}
	outcome := attachedbackends.AttachOutcome{ID: attachment.ID, Attached: err == nil}
	if err != nil {
		// The far computer's words can carry credential-shaped text.
		outcome.Error = secret.ScrubText(err.Error())
	} else {
		s.computers.WakeOwnDevices()
	}
	s.emit(attachedbackends.AttachChannel.With(outcome))
	return err
}

// sshAttacher is the SSH setup's pairing owner on this frontend: the same
// profiles, wait and events as AddBackend.
type sshAttacher struct{ s *service }

func (a sshAttacher) Attach(ctx context.Context, invitation string) (sshsetup.Attachment, error) {
	attachment, err := a.s.computers.AddUnpaired(ctx, invitation)
	if errors.Is(err, attachedbackends.ErrAlreadyConnected) {
		return sshsetup.Attachment{}, sshsetup.ErrAlreadyConnected
	}
	if err != nil {
		return sshsetup.Attachment{}, err
	}
	return sshsetup.Attachment{ID: attachment.ID, Name: attachment.Name, VerificationNumber: attachment.VerificationNumber, SessionID: attachment.SessionID}, nil
}
func (a sshAttacher) Await(ctx context.Context, attachment sshsetup.Attachment) error {
	return a.s.settleAttachment(ctx, attachedbackends.Attachment{ID: attachment.ID, Name: attachment.Name, SessionID: attachment.SessionID})
}
func (a sshAttacher) Abandon(ctx context.Context, attachment sshsetup.Attachment) (sshsetup.Abandoned, error) {
	outcome, err := a.s.computers.Abandon(ctx, attachment.ID, attachment.SessionID)
	switch outcome {
	case attachedbackends.AbandonRemoved:
		return sshsetup.AbandonRemoved, err
	case attachedbackends.AbandonReplaced:
		return sshsetup.AbandonReplaced, err
	case attachedbackends.AbandonKept:
	}
	return sshsetup.AbandonKept, err
}

func (s *service) RepairBackendAddress(ctx context.Context, id, endpoint string) (string, error) {
	return s.computers.RepairAddress(ctx, id, endpoint)
}

func (s *service) CheckBackendRoutes(ctx context.Context, id string) ([]deviceclient.RouteStatus, error) {
	return s.computers.CheckRoutes(ctx, id)
}

// RemoveBackend takes the host's `abandon` parameter and ignores it: a
// frontend-only desktop keeps no store, so it holds no agent thread
// requests to abandon. The signature matches so one wire shape serves both.
func (s *service) RemoveBackend(id string, _ bool) error   { return s.computers.Remove(id) }
func (s *service) RenameBackend(id, nickname string) error { return s.computers.Rename(id, nickname) }
func (s *service) ProbeSSHHost(ctx context.Context, request sshsetup.Request) (sshsetup.Probe, error) {
	return s.ssh.Probe(ctx, request)
}
func (s *service) StartSSHConnection(_ context.Context, request sshsetup.Request) (sshsetup.Status, error) {
	return s.ssh.Begin(request)
}
func (s *service) GetSSHConnection(_ context.Context, id string) (sshsetup.Status, error) {
	return s.ssh.Get(id)
}
func (s *service) ConfirmSSHConnection(_ context.Context, id string) error { return s.ssh.Confirm(id) }
func (s *service) CancelSSHConnection(_ context.Context, id string) error {
	s.ssh.Cancel(id)
	return nil
}
func (s *service) StartSSHComputer(ctx context.Context, request sshsetup.Request) error {
	return s.ssh.Start(ctx, request)
}
func (s *service) ListSSHConfigHosts(ctx context.Context) ([]string, error) {
	return sshsetup.ConfigHostsFor(ctx, s.cfg.SSHConfigIsolated, s.cfg.SSHConfigHome)
}

func (s *service) Version() string { return s.cfg.Version }

func (s *service) GetUpdaterStatus() (appupdate.UpdaterStatus, error) {
	return s.updater.Status(), nil
}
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
func (s *service) DownloadUpdate(tag string) error                 { return s.updater.DownloadUpdate(tag) }
func (s *service) RestartToUpdate() error                          { return s.updater.RestartToUpdate(nil) }
func (s *service) CancelRestartToUpdate() error                    { return nil }
func (s *service) RequestWebviewMemoryTrim(_ bool) (string, error) { return "unsupported", nil }

// No backend layout exists to migrate. Subsequent layout writes stay in this
// frontend's storage, just as they do in the ordinary desktop and phone.
func (s *service) GetUIState() map[string]string { return map[string]string{} }

func (s *service) clientPreferencesPath() string {
	return filepath.Join(s.cfg.ConfigDir, "client-preferences.json")
}

// GetClientPreferences returns the local frontend's persisted UI preferences
// JSON object, or "" when none has been written yet.
func (s *service) GetClientPreferences() (string, error) {
	if s.cfg.ConfigDir == "" {
		return "", nil
	}
	s.prefsMu.Lock()
	defer s.prefsMu.Unlock()
	data, err := os.ReadFile(s.clientPreferencesPath())
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// SetClientPreferences atomically persists the local frontend's validated UI
// preferences JSON object into ConfigDir so preferences survive webview port
// changes in standalone frontend mode too.
func (s *service) SetClientPreferences(raw string) error {
	if err := settings.ValidateClientPreferencesJSON(raw); err != nil {
		return err
	}
	if s.cfg.ConfigDir == "" {
		return errors.New("client preferences: config dir unavailable")
	}
	s.prefsMu.Lock()
	defer s.prefsMu.Unlock()
	if err := os.MkdirAll(s.cfg.ConfigDir, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(s.clientPreferencesPath(), []byte(raw))
}
func (s *service) GetThemeFiles() (theme.Files, error) { return s.theme.Files(), nil }
func (s *service) SetAppearance(value theme.Appearance) error {
	s.themeWatch.Suppress(s.theme.AppearancePath())
	defer s.themeWatch.Suppress(s.theme.AppearancePath())
	return s.theme.SetAppearance(value)
}
func (s *service) SetWindowBackgroundColor(hex string) error {
	r, g, b, err := theme.ParseHexColor(hex)
	if err == nil && s.cfg.SetWindowBackground != nil {
		return s.cfg.SetWindowBackground(r, g, b)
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
func (s *service) AppendUIRenderTraceBatch(lines []string) (string, error) {
	return s.uiTrace.Append(lines)
}
func (s *service) BookmarkUIRenderTrace() (string, error) {
	return s.uiTrace.Bookmark(time.Now())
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

func (s *service) MintDesktopDownloadTicket(ctx context.Context, filename, mimeType string, size int64) (string, error) {
	return s.transport.MintDesktopDownloadTicket(filename, mimeType, size)
}

func (s *service) ListAvailableEditors() ([]editor.Info, error) {
	return editor.List(s.ctx), nil
}

func (s *service) GetEditorSettings() settings.EditorSettings { return settings.EditorSettings{} }

func (s *service) OpenSSHWorkspace(ctx context.Context, alias, workspace, path string, line, col int, editorID string) error {
	detached := context.WithoutCancel(s.ctx)
	chosen, err := editor.Choose(detached, editorID, "")
	if err != nil {
		return err
	}
	return editor.OpenSSH(detached, chosen, alias, workspace, path, line, col)
}
