package app

import (
	"context"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/editor"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/transport"
)

// GetProviderStatuses reports provider binary availability using the configured paths.
// Also pushes a `provider:status` event per non-ready provider so thread-level
// banners (ProviderStatusBanner) stay in sync with the settings page without
// polling. Idempotent: re-emitting the same state is harmless — the frontend
// keeps only the latest per-provider entry.
//
//ao:scope access:admin
//ao:route home
func (a *App) GetProviderStatuses() ([]provider.ProviderStatus, error) {
	return a.providerStatuses(), nil
}

// providerStatuses detects every standalone provider at the binary a
// session would spawn now, records each binary's version for the upgrade
// watch, and emits each non-ready status.
func (a *App) providerStatuses() []provider.ProviderStatus {
	// Identity before the probe, for the reason recordProbedProviderVersion
	// states. A binary that does not resolve is reported by the statuses and
	// recorded by nobody.
	// A status read reports what is installed now, not what the last tick
	// saw: the settings page reads it after the user installs or moves codex.
	a.invalidateDefaultCodexBinary()
	standalone := provider.StandaloneProviders()
	identities := make(map[string]providerBinaryIdentity, len(standalone))
	for _, kind := range standalone {
		providerName := string(kind)
		if identity, ok := a.resolveProviderBinaryIdentity(providerName); ok {
			identities[providerName] = identity
		}
	}
	statuses := a.providerDiscoveryService().ProviderStatuses()
	for i, status := range statuses {
		if identity, ok := identities[status.Provider]; ok {
			a.recordProbedProviderVersion(status.Provider, identity, status)
		}
		if status.Provider == string(provider.Codex) && status.Installed {
			statuses[i].WrapperPath = a.codexWrapperFor(status.BinaryPath)
		}
	}
	return statuses
}

func (a *App) currentSettings() settings.Settings {
	if a.settings == nil {
		return settings.DefaultSettings
	}
	return a.settings.Get()
}

// GetSettings returns the current persisted settings merged over defaults,
// projected for the caller (see settingsForCaller).
//
// Resolved PER CALLER. The host and user tiers are global to this backend;
// the device tier comes out of the calling connection's own ui_state bucket
// over its DEVICE-CLASS defaults (docs/specs/remote-access.md §6,
// internal/settings/classdefaults.go), so two screens attached to one backend
// keep independent notification preferences while sharing host and user
// settings. A caller with no device behind it — a background saga, a test —
// reads the desktop class's defaults.
//
//ao:scope settings:read
//ao:route home
func (a *App) GetSettings(ctx context.Context) (settings.Settings, error) {
	if a.settings == nil {
		return settings.DefaultSettings, nil
	}
	caller, err := a.settingsCaller(ctx)
	if err != nil {
		return settings.Settings{}, err
	}
	return a.settingsForCaller(ctx, caller.Get()), nil
}

// settingsForCaller is the projection every bound method returning a full
// Settings value goes through. The settings:updated event carries key names
// only, so a receiver reads values back through here as well.
//
// Prompt override texts are left out: each lives in its file, which the
// user edits there, and the entry carries Blank instead
// (settings.PromptOverridesForWire).
//
// SECURITY: the values of custom environment variables flagged sensitive
// are cleared for every caller. A sensitive environment value has no read
// path at all, and the UI overwrites it by re-entry.
//
// A caller without access:admin also does not receive the network block or
// the OTLP endpoint. The network block's own read, GetNetworkSettings,
// requires access:admin, and it holds the DNS hook command line; the
// endpoint is a URL that can carry a collector credential. The rest of the
// host tier stays readable: a view-only device renders which providers and
// features this backend has enabled from it.
//
// The values are copied before clearing: settings.Service.Get returns a value
// copy of Settings, but its maps share backing memory with the service's
// cache, so clearing in place would corrupt every later reader.
func (a *App) settingsForCaller(ctx context.Context, current settings.Settings) settings.Settings {
	current.ClaudeCustomEnv = settings.RedactProviderEnvVars(current.ClaudeCustomEnv)
	current.CodexCustomEnv = settings.RedactProviderEnvVars(current.CodexCustomEnv)
	current.AgyCustomEnv = settings.RedactProviderEnvVars(current.AgyCustomEnv)
	current.ClaudePromptOverrides = settings.PromptOverridesForWire(current.ClaudePromptOverrides)
	current.CodexPromptOverrides = settings.PromptOverridesForWire(current.CodexPromptOverrides)
	current.AgyPromptOverrides = settings.PromptOverridesForWire(current.AgyPromptOverrides)
	if !a.callerHolds(ctx, transport.ScopeAccessAdmin) {
		current.Network = settings.NetworkSettings{}
		current.ObservabilityOtlpEndpoint = ""
	}
	return current
}

// UpdateSettings applies a partial settings patch and persists it. Observability
// toggles that can flip at runtime (e.g. replay log) are reconciled here.
// Tracing changes are persisted but require a restart to take effect — the
// UI shows a banner when that path is taken.
//
// When the patch touches "editor", the catalog detection cache is
// invalidated so the next ListAvailableEditors call surfaces fresh
// state. The dedicated SetEditorSettings binding does the same; this
// generic path needs the parallel hook because the frontend Settings
// panel writes through UpdateSettings for any field — a stale cache
// after a generic update would leave the picker showing the wrong
// availability flags until the next app launch.
//
// Each key is routed to its own tier's storage — settings.json for host keys,
// the `user:default` ui_state scope for user keys, the CALLING connection's
// bucket for device keys (docs/specs/remote-access.md §6). Validation runs on
// the whole merged struct first, so every key is validated the same way
// wherever it ends up.
//
// The patch is applied over the caller's CLASS-RESOLVED view, which is what
// lets a device write the opposite of any class default and persist a row
// that outranks the table from then on.
//
// The returned snapshot is projected like GetSettings': the frontend store
// re-seeds from it, and the two read paths must not disagree about whether the
// store holds a plaintext secret. (Nothing consumes the secrets from here:
// sensitive environment values have no read path at all.)
//
// The scope below is the FLOOR, and it is the floor VALUE: one method carries
// all three of §6's tiers, so the only honest thing its name can require is a
// live session. requireSettingsTier is where the real answer is decided, per
// key: device keys ride the session, user keys need settings:write, and host keys
// need control of this computer as well.
//
//ao:scope session
//ao:route home
func (a *App) UpdateSettings(ctx context.Context, patch map[string]any) (settings.Settings, error) {
	next, err := a.writeSettingsPatch(ctx, patch)
	if err != nil {
		return settings.Settings{}, err
	}
	return a.settingsForCaller(ctx, next), nil
}

// SyncDeviceSettings applies valid TierDevice entries in values to the calling
// screen's device bucket and reports any unknown, non-device, or invalid entry
// in Skipped without failing sibling keys. Because only TierDevice keys are
// accepted, it never triggers step-up.
//
//ao:scope session
//ao:route home
func (a *App) SyncDeviceSettings(ctx context.Context, values map[string]any) (settings.SyncDeviceResult, error) {
	if a.settings == nil {
		return settings.SyncDeviceResult{Skipped: []settings.SkippedDeviceSetting{}}, fmt.Errorf("settings service unavailable")
	}
	if _, refusal, hasSession := a.callerGrants(ctx); hasSession && refusal != "" {
		return settings.SyncDeviceResult{Skipped: []settings.SkippedDeviceSetting{}}, transport.AuthRefused(refusal)
	}
	caller, err := a.settingsCaller(ctx)
	if err != nil {
		return settings.SyncDeviceResult{Skipped: []settings.SkippedDeviceSetting{}}, err
	}
	return caller.SyncDevice(values)
}

// writeSettingsPatch is the ordinary settings write every bound method that
// takes a patch goes through: per-key tier authorization, one validated
// mutation, then the live reconciliation each touched key needs. It returns
// the caller's unprojected view.
func (a *App) writeSettingsPatch(ctx context.Context, patch map[string]any) (settings.Settings, error) {
	if a.settings == nil {
		return settings.Settings{}, fmt.Errorf("settings service unavailable")
	}
	if err := a.requireSettingsTier(ctx, patch); err != nil {
		return settings.Settings{}, err
	}
	caller, err := a.settingsCaller(ctx)
	if err != nil {
		return settings.Settings{}, err
	}
	if err := a.refuseUnrunnableProfiles(ctx, patch); err != nil {
		return settings.Settings{}, err
	}
	prev := a.settings.Get()
	next, err := caller.Update(patch)
	if err != nil {
		return settings.Settings{}, err
	}
	if !maps.Equal(prev.ContextPreferences, next.ContextPreferences) || prev.ClaudeAutoCompactStandardPercent != next.ClaudeAutoCompactStandardPercent || prev.ClaudeAutoCompactExtendedPercent != next.ClaudeAutoCompactExtendedPercent || prev.CodexAutoCompactStandardPercent != next.CodexAutoCompactStandardPercent || prev.CodexAutoCompactExtendedPercent != next.CodexAutoCompactExtendedPercent {
		a.reconcileContextChanges(prev, next)
	}
	if patchTouchesLiveClaudeAxis(patch) {
		// The settings-owned session axes a LIVE session reacts to. They
		// converge two different ways and each needs its own trigger,
		// because nothing else reconciles on a settings save — the
		// remaining axes here are spawn-only with no live consequence at
		// all, so without this the change would sit in the file until some
		// unrelated thread-config edit happened to reconcile.
		//
		//   - claudeThinking is adopted outright over a control request
		//     (set_max_thinking_tokens), except for the return to "Claude
		//     Code decides", which has no wire form and defers a restart.
		//   - claudeCrossSession binds once at spawn, so it can only
		//     converge by a DEFERRED restart the reconciler queues.
		//
		// Neither prompt override key is a trigger: a prompt change never
		// applies to a running session (docs/decisions.md 2026-10-14) and
		// reconcileSettingsOwnedAxes pins it, so the sweep could only be a
		// no-op. The settings change observer flags the live threads whose
		// prompt would differ at their next start (reconcileStalePromptSessions).
		//
		// Off the binding's goroutine: reconciling N threads means N control
		// requests, each with its own timeout, and a wedged provider process
		// must not hold up the save the user just made.
		a.scheduleLiveClaudeReconcile()
	}
	if patchTouchesKeepAwake(patch) {
		// Keep awake applies live, with no restart: re-derive the mode
		// from the saved snapshot and push it at both this process's OS
		// and the launcher that owns the host's power state. See
		// app_power.go for why one mode string rather than the two keys.
		a.applyKeepAwake(next)
	}
	if _, ok := patch["threadToolsEnabled"]; ok && prev.ThreadToolsEnabled != next.ThreadToolsEnabled {
		// The switch applies to live sessions without a restart: the
		// per-thread flag is pushed at every registered thread, so a
		// running conversation gains or loses the tool list in place.
		a.setThreadToolsEnabled(next.ThreadToolsEnabled)
	}
	if patchTouchesBrowserSettings(patch) {
		// Disabling revokes tool calls synchronously; enabling publishes the
		// tools after the manager accepts the new config. Process teardown and
		// provider refresh remain asynchronous and require no provider restart.
		a.scheduleBrowserSettings(next)
	}
	if _, ok := patch["backgroundGitFetch"]; ok {
		// Off means no background forge reads either: the merged-PR poll
		// stops (and is joined) or starts with the setting, no restart.
		a.reconcileMergedPRPoll(0)
	}
	a.reconfigureObservability(prev, next)
	if _, ok := patch["editor"]; ok {
		// Editor preference touched — drop the cached catalog so the
		// picker doesn't surface stale availability. Same invalidation
		// the dedicated SetEditorSettings path runs.
		editor.RefreshEditors()
	}
	if _, ok := patch["codexBinaryPath"]; ok {
		a.invalidateDefaultCodexBinary()
		a.drainCodexConnections()
		a.refreshCodexModelCatalog()
	}
	if _, ok := patch["agyBinaryPath"]; ok {
		a.drainAgyConnections()
		a.refreshAgyModelCatalog()
	}
	return next, nil
}

// liveClaudeSettingsAxes are the settings keys whose save must converge
// already-running Claude sessions. Kept as one list so the trigger and the
// reconciler cannot drift; see the call site for how each one converges.
var liveClaudeSettingsAxes = [...]string{
	"claudeThinking",
	"claudeCrossSession",
}

// patchTouchesLiveClaudeAxis reports whether an UpdateSettings patch names
// any key a live Claude session reacts to. Presence is what counts, not the
// value: clearing an axis converges exactly as setting one does.
func patchTouchesLiveClaudeAxis(patch map[string]any) bool {
	for _, key := range liveClaudeSettingsAxes {
		if _, ok := patch[key]; ok {
			return true
		}
	}
	return false
}

// GetModelsForProvider returns the known model registry for the given
// provider, with the provenance of the answer, as the model picker shows
// it: modelCatalog with the rows pickers leave out marked Unlisted, which
// reads the usage ledger (markPickerUnlisted).
//
// Each provider's catalog source is declared by its Capabilities, not by a
// name check here: Codex's list comes live off `model/list` (one CLI spawn,
// TTL-cached) and is `live`, Claude's is the shipped catalog enriched by
// whatever the last zero-token account probe reported (never a spawn of its
// own) and is `probed` once such an answer exists for the current identity,
// and anything else is the shipped list verbatim.
//
// A `shipped` Claude answer means no probe of this binary has reported yet,
// not that the binary stopped offering a model. Absence in a shipped catalog
// is never evidence a model was withdrawn.
//
//ao:scope threads:operate
//ao:route selected
func (a *App) GetModelsForProvider(providerName string) (provider.ModelCatalog, error) {
	catalog, err := a.modelCatalog(providerName)
	if err != nil {
		return catalog, err
	}
	a.markPickerUnlisted(&catalog)
	return catalog, nil
}

// modelCatalog is the provider's own answer: what it lists, and apart from
// it (ProviderUnlisted) what this computer still runs for threads already on
// it.
// Agent profiles, spawns and text generation resolve a model family from
// it; it reads no usage ledger.
func (a *App) modelCatalog(providerName string) (provider.ModelCatalog, error) {
	return a.modelCatalogContext(a.lifeCtx(), providerName)
}

func (a *App) modelCatalogContext(ctx context.Context, providerName string) (provider.ModelCatalog, error) {
	catalog, err := a.providerDiscoveryService().ModelsForProvider(ctx, providerName)
	if err != nil {
		return catalog, err
	}
	if provider.CapabilitiesForProvider(providerName).ContextControl == provider.ModelCapacity {
		a.enrichCodexWindows(catalog.Models)
	}
	a.unreadableModels.report(providerName, catalog.Models)
	return catalog, nil
}

// unreadableModelLog remembers, per provider, the listed models its version
// rule could not read (provider.UnreadableModels) when it last logged, so a
// change in that set is logged once and not on every catalog read. Such a
// model never runs for a family; the settings page names it beside each
// family profile.
type unreadableModelLog struct {
	mu   sync.Mutex
	last map[string]string
}

func (l *unreadableModelLog) report(providerName string, models []provider.ModelInfo) {
	listed := make([]string, 0, len(models))
	for _, model := range models {
		if !model.ProviderUnlisted {
			listed = append(listed, model.Slug)
		}
	}
	unreadable := provider.UnreadableModels(providerName, listed)
	key := strings.Join(unreadable, ", ")
	l.mu.Lock()
	changed := l.last[providerName] != key
	if changed {
		if l.last == nil {
			l.last = map[string]string{}
		}
		l.last[providerName] = key
	}
	l.mu.Unlock()
	if changed && key != "" {
		log.Printf("model catalog: %s lists %s, which its version rule cannot read, so no model family runs them", providerName, key)
	}
}

// recentModelUseWindow is how long a model that ran keeps its picker row after
// the provider's list stops offering it. The provider's list is a
// server-gated shortlist that can omit a working model from one answer; a model
// that ran recently is assumed still available, and a turn on it that the
// provider refuses reports the error in the timeline.
const recentModelUseWindow = 7 * 24 * time.Hour

// markPickerUnlisted marks Unlisted the catalog rows the provider does not
// list (ProviderUnlisted) whose model recorded no usage within
// recentModelUseWindow. When the ledger cannot be read no row is marked,
// so a store failure never hides a model the user can run.
func (a *App) markPickerUnlisted(catalog *provider.ModelCatalog) {
	if !slices.ContainsFunc(catalog.Models, func(m provider.ModelInfo) bool { return m.ProviderUnlisted }) {
		return
	}
	// Only the Claude catalog carries Unlisted rows; the two Claude
	// providers run the same models.
	family := []string{string(provider.Claude), string(provider.ClaudeTUI)}
	var recent []string
	var err error
	if a.store == nil {
		err = fmt.Errorf("store unavailable")
	} else {
		recent, err = a.store.RecentUsageModels(family, time.Now().Add(-recentModelUseWindow).UnixMilli())
	}
	if err != nil {
		log.Printf("model catalog: listing every model, recent usage unreadable: %v", err)
	}
	used := make(map[string]bool, len(recent))
	for _, model := range recent {
		used[provider.NormalizeModelSlug(family[0], model)] = true
	}
	for i := range catalog.Models {
		catalog.Models[i].Unlisted = catalog.Models[i].ProviderUnlisted && err == nil && !used[catalog.Models[i].Slug]
	}
}

func (a *App) refreshCodexModelCatalog() {
	a.providerDiscoveryService().RefreshCodexModelCatalog()
}

func (a *App) refreshAgyModelCatalog() {
	a.providerDiscoveryService().RefreshAgyModelCatalog()
}

func (a *App) cachedCodexModelsForBinary(binary string) ([]provider.ModelInfo, error, bool) {
	return a.providerDiscoveryService().CachedCodexModelsForBinary(binary)
}

func (a *App) providerBinaryPath(providerName string) string {
	// Harness mode pins every provider spawn to ao-mockprovider,
	// regardless of what the (mutable) settings say — see the field doc.
	if a.providerBinaryOverride != "" {
		return a.providerBinaryOverride
	}
	cfg := a.currentSettings()

	switch providerName {
	case string(provider.Claude), string(provider.ClaudeTUI):
		// The interactive TUI provider drives the same `claude` binary as the
		// headless one — one binary setting backs both.
		if path := strings.TrimSpace(cfg.ClaudeBinaryPath); path != "" && path != settings.DefaultSettings.ClaudeBinaryPath {
			return path
		}
		if a.defaultProviderBinaryOverride != "" {
			return a.defaultProviderBinaryOverride
		}
		return settings.DefaultSettings.ClaudeBinaryPath
	case string(provider.Codex):
		return a.codexBinary().Path
	case string(provider.Agy):
		if path := strings.TrimSpace(cfg.AgyBinaryPath); path != "" && path != settings.DefaultSettings.AgyBinaryPath {
			return path
		}
		if a.defaultProviderBinaryOverride != "" {
			return a.defaultProviderBinaryOverride
		}
		return agy.ResolveBinary(settings.DefaultSettings.AgyBinaryPath)
	default:
		return ""
	}
}
