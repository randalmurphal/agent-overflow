package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provider/contextpolicy"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

type ContextRow struct {
	Model      string                   `json:"model"`
	Name       string                   `json:"name"`
	Limits     contextpolicy.Limits     `json:"limits"`
	Native     contextpolicy.Native     `json:"native"`
	Preference contextpolicy.Preference `json:"preference"`
	Inherited  contextpolicy.Resolution `json:"inherited"`
	Effective  contextpolicy.Resolution `json:"effective"`
	Pending    bool                     `json:"pending"`
}

type ProviderContext struct {
	Preference contextpolicy.Preference `json:"preference"`
	Rows       []ContextRow             `json:"rows"`
	Warning    string                   `json:"warning"`
	Disabled   string                   `json:"disabled"`
}

func (a *App) contextHome(t store.Thread) (provider.Home, error) {
	if t.ID != "" {
		return a.threadHome(t.ProviderRef())
	}
	user, err := a.canonicalHome()
	if err != nil {
		return provider.Home{}, err
	}
	return user.Home(), nil
}

func (a *App) codexWindowOptions(t store.Thread) map[string][]provider.ContextWindowOption {
	home, err := a.contextHome(t)
	if err == nil {
		entries, readErr := a.codexWindows.Load(home)
		if readErr == nil {
			return entries
		}
		err = readErr
	}
	log.Printf("Codex model windows unavailable: %v", err)
	return nil
}

func (a *App) enrichCodexWindows(models []provider.ModelInfo) {
	entries := a.codexWindowOptions(store.Thread{})
	for i, m := range models {
		if windows := entries[m.Slug]; len(windows) > 0 {
			models[i].ContextWindows = slices.Clone(windows)
		}
	}
}

func (a *App) threadLimits(t store.Thread) contextpolicy.Limits {
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.ModelCapacity {
		if options := a.codexWindowOptions(t)[provider.NormalizeModelSlug(t.Provider, t.Model)]; len(options) > 0 {
			return provider.ContextLimits(options)
		}
	}
	l := provider.ContextLimits(a.poolModels().contextWindowOptionsForModel(t.Provider, t.Model))
	// A resumed model can outlive its catalog entry. Keep the tier of its history.
	if l.Base == 0 && (t.SessionRef != "" || t.PendingForkRef != "") && provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.CompactWindow {
		l.Base = t.ContextWindow
	}
	return l
}

func (a *App) contextLayers(s settings.Settings, t store.Thread, l contextpolicy.Limits) contextpolicy.Layers {
	caps := provider.CapabilitiesForProvider(t.Provider)
	if caps.ContextControl == provider.FixedWindow && !agyCompactSupported(a.installedProviderVersion(t.Provider)) {
		return contextpolicy.Layers{}
	}
	t.Provider = string(caps.UsageFamily)
	t.Model = provider.NormalizeModelSlug(t.Provider, t.Model)
	pref := s.ContextPreferences[t.Provider]
	model := s.ContextPreferences[t.Provider+"/"+t.Model]
	thread := t.ContextOverride
	std, ext := s.AutoCompactPercents(t.Provider)
	window := contextpolicy.Resolve(t.Provider, l, contextpolicy.Native{}, contextpolicy.Layers{Provider: pref, Model: model, Thread: thread}).Window
	extended := window > l.Base || window >= 1000000
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.CompactWindow {
		extended = window > provider.ClaudeStandardContextWindow
	}
	old, local := std, t.AutoCompactStandardPercent
	if extended {
		old, local = ext, t.AutoCompactExtendedPercent
	}
	if old > 0 && old != 90 && pref.Compact == "" {
		pref.Compact, pref.Threshold = "percent", old
	}
	if local > 0 && thread.Compact == "" {
		thread.Compact, thread.Threshold = "percent", local
	}
	return contextpolicy.Layers{Provider: pref, Model: model, Thread: thread}
}

func (a *App) resolveSessionContext(t store.Thread, s settings.Settings, opts *provider.SessionOptions) error {
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.NoContextControl {
		return nil
	}
	l := a.threadLimits(t)
	layers := a.contextLayers(s, t, l)
	var n contextpolicy.Native
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.FixedWindow {
		n = agy.CompactSetting(a.sessionProcessEnv(t.Provider))
	}
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.CompactWindow {
		home, err := a.contextHome(t)
		if err != nil {
			return err
		}
		config, err := claude.ReadContextSettings(home, t.WorkspacePath)
		if err != nil {
			log.Printf("thread %s: Claude context settings unavailable: %v", t.ID, err)
			n.WindowSource = "Unverified"
		} else {
			n = config.ForModel(t.Model)
		}
	}
	r := contextpolicy.Resolve(t.Provider, l, n, layers)
	opts.Context = &r
	opts.ContextLimits = l
	return nil
}

//ao:scope settings:read
//ao:route home
func (a *App) GetProviderContext(ctx context.Context, providerName string) (ProviderContext, error) {
	if err := (contextpolicy.Preference{}).Validate(providerName); err != nil {
		return ProviderContext{}, err
	}
	catalog, err := a.modelCatalogContext(ctx, providerName)
	if err != nil {
		return ProviderContext{}, err
	}
	a.markPickerUnlisted(&catalog)
	return a.contextView(ctx, store.Thread{Provider: providerName}, catalog.Models)
}

//ao:scope threads:read
func (a *App) GetThreadContext(ctx context.Context, threadID string) (ProviderContext, error) {
	t, err := a.store.GetThread(threadID)
	if err != nil {
		return ProviderContext{}, err
	}
	if err := (contextpolicy.Preference{}).Validate(t.Provider); err != nil {
		return ProviderContext{}, err
	}
	return a.contextView(ctx, t, []provider.ModelInfo{{Slug: t.Model, Name: t.Model}})
}

func (a *App) contextView(ctx context.Context, t store.Thread, models []provider.ModelInfo) (ProviderContext, error) {
	s := a.settings.Get()
	v := ProviderContext{Preference: s.ContextPreferences[t.Provider], Rows: []ContextRow{}}
	var native contextpolicy.Native
	var cc claude.ContextSettings
	var err error
	active, live := a.sessionManager().get(t.ID)
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.FixedWindow {
		native = agy.CompactSetting(a.sessionProcessEnv(t.Provider))
		if !agyCompactSupported(a.installedProviderVersion(t.Provider)) {
			v.Disabled = "Requires Antigravity CLI 1.5.32 or later"
		}
	} else {
		home, homeErr := a.contextHome(t)
		if homeErr != nil {
			return v, homeErr
		}
		if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.CompactWindow {
			cc, err = claude.ReadContextSettings(home, t.WorkspacePath)
		} else {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if live && active.Codex != nil {
				native, err = active.Codex.ContextSettings(ctx)
			} else {
				cwd := t.WorkspacePath
				if cwd == "" {
					cwd = providerProbeWorkDir()
				}
				native, err = codex.ProbeContext(ctx, codex.ModelListConfig{Binary: a.providerBinaryPath(t.Provider), Env: a.sessionProcessEnv(t.Provider), Reaper: a.groupReaper("Codex context settings"), WorkDir: cwd}, home)
			}
		}
		if err != nil {
			log.Printf("read %s context settings: %v", t.Provider, err)
			v.Warning = "Couldn’t read provider settings. Inherited values are unverified."
		}
	}
	for _, m := range models {
		if m.Unlisted {
			continue
		}
		t.Model = m.Slug
		l := provider.ContextLimits(m.ContextWindows)
		if t.ID != "" {
			l = a.threadLimits(t)
		}
		if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.CompactWindow {
			native = cc.ForModel(m.Slug)
		}
		layers := a.contextLayers(s, t, l)
		row := ContextRow{Model: m.Slug, Name: m.Name, Limits: l, Native: native, Preference: layers.Model}
		row.Effective = contextpolicy.Resolve(t.Provider, l, native, layers)
		if t.ID != "" {
			row.Preference = layers.Thread
			if live && active.LaunchOptions.Context != nil {
				row.Pending = active.LaunchOptions.Context.Send != row.Effective.Send
			}
			t.ContextOverride = contextpolicy.Preference{}
			t.AutoCompactStandardPercent, t.AutoCompactExtendedPercent = 0, 0
			layers = a.contextLayers(s, t, l)
		} else {
			layers.Model = contextpolicy.Preference{}
		}
		row.Inherited = contextpolicy.Resolve(t.Provider, l, native, layers)
		v.Rows = append(v.Rows, row)
	}
	return v, nil
}

//ao:scope threads:operate
func (a *App) SetThreadContext(ctx context.Context, threadID, model string, pref contextpolicy.Preference) (store.Thread, error) {
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return store.Thread{}, err
	}
	defer unlock()
	t, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, err
	}
	if t.Model != model {
		return store.Thread{}, errors.New("thread model changed, reopen context settings")
	}
	return a.setContextLocked(t, pref)
}

func (a *App) setContextLocked(t store.Thread, pref contextpolicy.Preference) (store.Thread, error) {
	if err := pref.Validate(t.Provider); err != nil {
		return store.Thread{}, err
	}
	l := a.threadLimits(t)
	if pref.Window == "max" && l.Max <= l.Base || pref.Window == "base" && l.Base == 0 {
		return store.Thread{}, fmt.Errorf("window unavailable for %s", t.Model)
	}
	if provider.CapabilitiesForProvider(t.Provider).ContextControl == provider.FixedWindow && pref.Compact != "" && !agyCompactSupported(a.installedProviderVersion(t.Provider)) {
		return store.Thread{}, errors.New("requires Antigravity CLI 1.5.32 or later")
	}
	desired := t
	desired.ContextOverride = pref
	w := contextpolicy.Resolve(t.Provider, l, contextpolicy.Native{}, a.contextLayers(a.settings.Get(), desired, l)).Window
	if w == 0 || l.Max == 0 {
		w = t.ContextWindow
	}
	updated, changed, err := a.store.UpdateContextOverride(t, pref, w)
	if err != nil {
		return store.Thread{}, err
	}
	if !changed {
		return t, nil
	}
	a.schedulePendingConfigReconnect(t.ID)
	a.announceThreadIfChanged(triage.ThreadActionFull, t.ID, true)
	return updated, nil
}

// sessionContext projects only the settings already in force. No store or
// provider I/O runs on the token-usage path.
func (a *App) sessionContext(id string) (provider.SessionOptions, bool) {
	entry, ok := a.sessionManager().get(id)
	opts := entry.LaunchOptions
	if entry.Codex != nil && opts.Context != nil {
		native, _ := entry.Codex.LaunchContext()
		send := opts.Context.Send
		p := contextpolicy.Preference{}
		if send.Window > 0 {
			p.Window, p.Size = "tokens", send.Window
		}
		if send.Percent > 0 {
			p.Compact, p.Threshold = "percent", send.Percent
		}
		if send.Tokens > 0 {
			p.Compact, p.Threshold = "tokens", send.Tokens
		}
		applied := contextpolicy.Resolve(opts.Provider, opts.ContextLimits, native, contextpolicy.Layers{Thread: p})
		opts.Context = &applied
	}
	return opts, ok
}

func agyCompactSupported(version string) bool {
	return semver.Compare("v"+strings.TrimPrefix(version, "v"), "v1.5.32") >= 0
}

// Scheduling is synchronous so even a send immediately after saving sees
// the pending change. The watcher owns provider I/O and rechecks the diff.
func (a *App) reconcileContextChanges(prev, next settings.Settings) {
	for _, name := range []string{string(provider.Codex), string(provider.Claude), string(provider.ClaudeTUI), string(provider.Agy)} {
		for _, id := range a.sessionManager().threadIDsForProviderOrStarting(name) {
			entry, live := a.sessionManager().get(id)
			if live && entry.Provider != name {
				continue
			}
			if !live {
				a.schedulePendingConfigReconnect(id)
				continue
			}
			t, err := a.store.GetThread(id)
			if err != nil {
				log.Printf("context settings: load %s: %v", id, err)
				continue
			}
			l := a.threadLimits(t)
			desired := func(s settings.Settings) contextpolicy.Overrides {
				return contextpolicy.Resolve(t.Provider, l, contextpolicy.Native{}, a.contextLayers(s, t, l)).Send
			}
			if desired(prev) != desired(next) {
				a.schedulePendingConfigReconnect(id)
			}
		}
	}
}
