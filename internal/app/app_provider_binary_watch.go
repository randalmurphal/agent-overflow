package app

import (
	"fmt"
	"log"
	"sync"
	"time"

	"agent-overflow/internal/claudecatalog"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/providerstatus"
)

// providerBinaryWatchInterval is how often the watcher stats the provider
// binaries. 60s is a background housekeeping cadence, not a live signal:
// the thing it detects (`npm i -g`, `brew upgrade`, a CLI self-update)
// takes longer than that to run, and the user's next act is a send, not a
// stopwatch. A quiet tick is two stats and nothing else: the version
// subprocess runs only when the bytes on disk actually changed.
const providerBinaryWatchInterval = 60 * time.Second

// detectProviderBinary is the watcher's version probe: provider.DetectProvider,
// which spawns `<binary> --version`, unless a test set providerBinaryDetectFn
// so a test binary can never resolve a real provider CLI.
func (a *App) detectProviderBinary(providerName, binaryPath string) provider.ProviderStatus {
	if a.providerBinaryDetectFn != nil {
		return a.providerBinaryDetectFn(providerName, binaryPath)
	}
	return provider.DetectProvider(providerName, binaryPath)
}

// appProviderBinaryWatchState is the watcher's whole memory: what each
// provider binary looked like the last time its version was successfully
// read, and which live threads are currently flagged stale because of it.
//
// It is process-local by nature: a stale session is a fact about a running
// subprocess, so it dies with the process and is never persisted.
type appProviderBinaryWatchState struct {
	// emitMu serializes the stale reconcile with a dismissal, each from its
	// state change through its emission, so a dismissal's withdraw cannot
	// land after the enter of a newer version. Taken before mu.
	emitMu sync.Mutex
	mu     sync.Mutex
	// installed is keyed by provider name. An entry exists only for a
	// binary whose version was read successfully; a failed read leaves the
	// previous entry (or none) in place so the next tick retries.
	installed map[string]providerBinaryVersion
	// drained tracks the latest binary identity for which pooled connections
	// were already drained, so a transient catalog refresh failure does not
	// re-drain healthy pools on every watch tick.
	drained map[string]providerBinaryIdentity
	// stale is keyed by thread id, holding the two versions the banner
	// shows. GetThreadLiveState reads it so a reconnecting webview
	// converges without waiting for the next push.
	stale map[string]staleProviderBinary
}

type providerBinaryVersion struct {
	identity providerBinaryIdentity
	// version is the parsed token of the last SUCCESSFUL probe, which is
	// what a later probe is compared against.
	version string
}

// staleProviderBinary is one flagged thread's two versions, in the wire
// spelling the banner and GetThreadLiveState both use, plus the provider
// that owns them: the clear event needs it after the session is gone.
type staleProviderBinary struct {
	provider  string
	session   string
	installed string
	// token pins the flag to the session that earned it. A hydration read
	// answers only while that exact session is still live, so a restart or
	// reap that lands between two ticks cannot resurrect a withdrawn banner.
	token string
	// dismissed is the installed version the user dismissed the banner for,
	// "" for none. The banner shows while installed != dismissed, so a
	// further version change shows it again.
	dismissed string
}

func (s staleProviderBinary) visible() bool { return s.installed != s.dismissed }

// sameFlag compares two flags apart from the dismissal, which is the user's
// answer to a flag rather than part of it.
func (s staleProviderBinary) sameFlag(other staleProviderBinary) bool {
	s.dismissed, other.dismissed = "", ""
	return s == other
}

// startProviderBinaryWatcher runs the provider-binary upgrade watcher.
// Starts at app boot, exits when lifeCtx is cancelled (Shutdown step 1b),
// and Shutdown joins it through unattendedLoops before the stores close.
// It never mutates the session map (it only reads a snapshot of it and
// emits) so unlike the idle reaper it needs no stop channel of its own.
//
// The first tick is at t = providerBinaryWatchInterval, not t=0: nothing can
// have been upgraded in the first minute of a process that just resolved
// those binaries, and boot already has enough subprocesses in flight.
func (a *App) startProviderBinaryWatcher() {
	ctx := a.lifeCtx()
	a.unattendedLoops.Go(func() {
		ticker := time.NewTicker(providerBinaryWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.sweepProviderBinaries()
			}
		}
	})
}

// sweepProviderBinaries is one tick: refresh what each provider binary
// reports about itself, then reconcile every live session against it.
func (a *App) sweepProviderBinaries() {
	if a.shuttingDown.Load() || a.settings == nil {
		return
	}
	// The tick is when an install, upgrade or removal of the default codex
	// becomes visible to everything that reads the binary.
	a.invalidateDefaultCodexBinary()
	for _, providerName := range []string{string(provider.Claude), string(provider.Codex), string(provider.Agy)} {
		a.refreshInstalledProviderVersion(providerName)
	}
	a.reconcileStaleProviderSessions()
}

// refreshInstalledProviderVersion re-reads one provider binary's version if
// and only if the file behind it changed. An in-place upgrade keeps the
// configured path AND the resolved path (npm rewrites the file the shim
// points at), which is why identity is (resolved path, size, mtime) and not
// the path alone.
//
// Every failure leaves the previous entry untouched, so the next tick sees
// a mismatched identity and retries. That is what makes a torn read (a
// half-written binary caught mid-upgrade) self-healing instead of a
// permanently wrong "installed version".
func (a *App) refreshInstalledProviderVersion(providerName string) {
	identity, ok := a.resolveProviderBinaryIdentity(providerName)
	if !ok {
		return
	}
	previous, known := a.providerBinaries.lookupInstalled(providerName)
	if known && previous.identity == identity {
		return
	}

	status := a.detectProviderBinary(providerName, a.providerBinaryPath(providerName))
	a.recordProbedProviderVersion(providerName, identity, status)
}

// recordProbedProviderVersion commits one probe's answer about the binary
// `identity` describes. Both probe paths end here: the watcher tick above,
// and GetProviderStatuses, which seeds the baseline at boot so a session
// spawned before the first tick already knows its binary's version
// (installedProviderVersion). Resolving identity BEFORE the probe is the
// caller's job: a binary swapped mid-probe then shows up as a changed
// identity on the next tick instead of being recorded under the new identity
// with the old version.
func (a *App) recordProbedProviderVersion(providerName string, identity providerBinaryIdentity, status provider.ProviderStatus) {
	previous, known := a.providerBinaries.lookupInstalled(providerName)
	if known && previous.identity == identity {
		return
	}
	version := providerstatus.VersionToken(status.Version)
	if version == "" {
		// Not a version we can compare anything against. Report it and
		// retry next tick rather than recording a blank as truth.
		log.Printf(
			"provider binary watch: %s at %s reported no usable version (status %q: %s)",
			providerName, identity.path, status.Status, status.Message,
		)
		return
	}
	if !known {
		// Baseline. Nothing to compare against yet: this is what the
		// binary was when the app started watching it.
		a.providerBinaries.storeInstalled(providerName, providerBinaryVersion{identity: identity, version: version})
		return
	}
	if version == previous.version {
		// The bytes moved but the version did not (a reinstall of the same
		// release, a touched mtime). Record the new identity so the next
		// tick is a stat again.
		a.providerBinaries.storeInstalled(providerName, providerBinaryVersion{identity: identity, version: version})
		return
	}

	// Drain pooled servers once per upgraded binary identity before catalog
	// refresh so new sessions immediately launch on the upgraded binary even
	// if catalog refresh fails transiently, without re-draining healthy pools
	// on subsequent retry ticks.
	if a.providerBinaries.markDrainedIfNew(providerName, identity) {
		switch providerName {
		case string(provider.Codex):
			a.drainCodexConnections()
		case string(provider.Agy):
			a.drainAgyConnections()
		}
	}

	if err := a.refreshProviderCatalogAfterUpgrade(providerName); err != nil {
		// The catalog is still describing the old binary. Leaving the old
		// entry in place means the next tick re-probes and retries the
		// refresh; committing it here would strand the model picker on a
		// version that is gone.
		log.Printf("provider binary watch: %s %s -> %s: refresh catalog: %v",
			providerName, previous.version, version, err)
		return
	}
	log.Printf("provider binary watch: %s upgraded %s -> %s; model catalog refreshed",
		providerName, previous.version, version)
	a.providerBinaries.storeInstalled(providerName, providerBinaryVersion{identity: identity, version: version})
}

// refreshProviderCatalogAfterUpgrade re-reads everything the app cached
// about the old binary. Recheck invalidates the probe cache first, so the
// re-probe is a cache miss and `provider:account` re-emits; which is what
// makes the model picker refresh. A bare probe would be a cache hit and
// emit nothing.
func (a *App) refreshProviderCatalogAfterUpgrade(providerName string) error {
	switch providerName {
	case string(provider.Codex):
		// The Codex model cache is keyed by binary path, and an in-place
		// upgrade does not change the path: so the entry must be dropped
		// explicitly or `model/list` answers for the previous build.
		a.refreshCodexModelCatalog()
		_, err := a.providerDiscoveryService().RecheckCodexAccount()
		return err
	case string(provider.Claude):
		// Learned models and flags are claims about the binary that reported
		// them, and claudemodels retains them across probes of one binary:
		// so they must be dropped BEFORE the recheck, or the re-probe's
		// store would carry the old binary's models into the new one's
		// answer. A version change is the one legitimate subtraction event.
		claudecatalog.DropModelsForBinary(a.providerBinaryPath(providerName))
		_, err := a.providerDiscoveryService().RecheckClaudeAccount()
		return err
	case string(provider.Agy):
		a.refreshAgyModelCatalog()
		_, err := a.providerDiscoveryService().RecheckAgyAccount()
		return err
	}
	return fmt.Errorf("no catalog refresh for provider %q", providerName)
}

// reconcileStaleProviderSessions compares every live session's self-reported
// build against the binary on disk and emits only on transitions.
//
// Absence is never staleness: a session that has not reported a version yet
// (no `system/init` has landed, or the handshake carried no user agent) and
// a provider whose version could not be read are both "unknown", and unknown
// never raises a banner.
func (a *App) reconcileStaleProviderSessions() {
	a.providerBinaries.emitMu.Lock()
	defer a.providerBinaries.emitMu.Unlock()
	live := a.sessionManager().runtime.Snapshot()
	// Allocated only if something is actually stale: the common tick finds
	// nothing and should cost no map.
	var current map[string]staleProviderBinary
	for threadID, entry := range live {
		installed, known := a.providerBinaries.lookupInstalled(entry.Provider)
		if !known {
			continue
		}
		sessionVersion := liveSessionCLIVersion(entry)
		if !providerstatus.BinaryStale(sessionVersion, installed.version) {
			continue
		}
		if current == nil {
			current = make(map[string]staleProviderBinary, 1)
		}
		current[threadID] = staleProviderBinary{
			provider:  entry.Provider,
			session:   providerstatus.VersionToken(sessionVersion),
			installed: installed.version,
			token:     entry.Token,
		}
	}

	entered, cleared := a.providerBinaries.reconcileStale(current)
	for threadID, versions := range entered {
		a.emitProviderStatus(providerstatus.Event{
			Provider: versions.provider,
			// Status is deliberately empty: this event speaks the `kind`
			// vocabulary, which the frontend router resolves before it
			// ever looks at `status`.
			Kind:     providerstatus.KindBinaryStale,
			ThreadID: threadID,
			Message: fmt.Sprintf(
				"The %s CLI was updated to %s while this session was running %s. Restart the session to use the new version.",
				versions.provider, versions.installed, versions.session,
			),
			Version:          versions.installed,
			SessionVersion:   versions.session,
			InstalledVersion: versions.installed,
			// The action is ReconnectSession, which is a button, not a URL.
			Actionable: true,
		})
	}
	for threadID, providerName := range cleared {
		a.emitSessionBannerWithdraw(threadID, providerName, providerstatus.KindBinaryStale)
	}
}

// dismissBinaryStale records the user's dismissal of the thread's stale
// binary banner for the installed version it names, and withdraws it. A
// no-op when no banner shows.
func (a *App) dismissBinaryStale(threadID string) {
	a.providerBinaries.emitMu.Lock()
	defer a.providerBinaries.emitMu.Unlock()
	a.providerBinaries.mu.Lock()
	versions, ok := a.providerBinaries.stale[threadID]
	ok = ok && versions.visible()
	if ok {
		versions.dismissed = versions.installed
		a.providerBinaries.stale[threadID] = versions
	}
	a.providerBinaries.mu.Unlock()
	if !ok {
		return
	}
	a.emitSessionBannerWithdraw(threadID, versions.provider, providerstatus.KindBinaryStale)
}

// liveSessionCLIVersion asks a live session what build its own process
// reported. claude-tui has no such accessor (the TUI never states a version
// on a channel AO reads) so it is permanently unknown rather than
// permanently stale.
func liveSessionCLIVersion(entry session) string {
	switch {
	case entry.Claude != nil:
		return entry.Claude.CLIVersion()
	case entry.Codex != nil:
		return entry.Codex.AppServerVersion()
	case entry.ACP != nil:
		return entry.ACP.ServerVersion()
	default:
		return ""
	}
}

// staleProviderBinaryVersions returns the flagged versions for one thread.
// Empty strings when the thread is not currently flagged, which is what
// GetThreadLiveState hydrates a non-stale pane with.
func (a *App) staleProviderBinaryVersions(threadID string) (sessionVersion, installedVersion string) {
	a.providerBinaries.mu.Lock()
	versions, ok := a.providerBinaries.stale[threadID]
	a.providerBinaries.mu.Unlock()
	if !ok || !versions.visible() {
		return "", ""
	}
	// The flag is a claim about one running process. If that session is gone
	// or has been replaced since the last tick, the claim is void even though
	// the tick has not yet noticed.
	live, active := a.sessionManager().get(threadID)
	if !active || live.Token != versions.token {
		return "", ""
	}
	return versions.session, versions.installed
}

// forgetStale drops a thread's flag the moment its session leaves, so the
// window between a disconnect and the next tick cannot hand a reconnecting
// pane a banner about a process that no longer exists. No event is owed: the
// disconnect that triggers this is the frontend's clear.
func (s *appProviderBinaryWatchState) forgetStale(threadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.stale, threadID)
	if len(s.stale) == 0 {
		s.stale = nil
	}
}

func (s *appProviderBinaryWatchState) lookupInstalled(providerName string) (providerBinaryVersion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.installed[providerName]
	return entry, ok
}

func (s *appProviderBinaryWatchState) storeInstalled(providerName string, entry providerBinaryVersion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.installed == nil {
		s.installed = make(map[string]providerBinaryVersion, 2)
	}
	s.installed[providerName] = entry
}

func (s *appProviderBinaryWatchState) markDrainedIfNew(providerName string, identity providerBinaryIdentity) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.drained[providerName]; ok && prev == identity {
		return false
	}
	if s.drained == nil {
		s.drained = make(map[string]providerBinaryIdentity, 2)
	}
	s.drained[providerName] = identity
	return true
}

// reconcileStale swaps in the tick's flagged set and reports the two
// transitions worth an event: threads that just became stale (or whose
// versions changed while stale), and threads that stopped being stale,
// including the ones whose session simply ended, since a pane whose session
// is gone must not keep a banner about it. An unchanged flag keeps its
// dismissal.
//
// The cleared map carries each thread's provider name so the caller can emit
// without a second lookup into a session map the thread has already left.
func (s *appProviderBinaryWatchState) reconcileStale(
	current map[string]staleProviderBinary,
) (entered map[string]staleProviderBinary, cleared map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for threadID, versions := range current {
		if previous, ok := s.stale[threadID]; ok && previous.sameFlag(versions) {
			current[threadID] = previous
			continue
		}
		if entered == nil {
			entered = make(map[string]staleProviderBinary, len(current))
		}
		entered[threadID] = versions
	}
	for threadID, versions := range s.stale {
		if _, ok := current[threadID]; ok {
			continue
		}
		if cleared == nil {
			cleared = make(map[string]string, len(s.stale))
		}
		cleared[threadID] = versions.provider
	}

	if len(current) == 0 {
		s.stale = nil
		return entered, cleared
	}
	s.stale = current
	return entered, cleared
}

// installedProviderVersion is the version token of the binary providerName
// would spawn right now, or "" when that is not known: no probe has recorded
// it yet, or the file on disk is no longer the one that was probed (an
// upgrade the watcher has not ticked past). Two stats and no subprocess, so
// a spawn can afford to ask every time. Callers gate a flag on the answer
// and omit the flag when it is "".
func (a *App) installedProviderVersion(providerName string) string {
	entry, known := a.providerBinaries.lookupInstalled(providerName)
	if !known {
		return ""
	}
	identity, ok := a.resolveProviderBinaryIdentity(providerName)
	if !ok || identity != entry.identity {
		return ""
	}
	return entry.version
}
