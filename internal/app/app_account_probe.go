package app

import (
	"context"
	"log"
	"time"

	"agent-overflow/internal/provider"
)

// ProviderAccountEvent is the payload for the `provider:account` event.
// Fires once per provider after the startup account probe completes
// (success or "succeeded but unauthenticated"). The frontend
// accountInfoStore hydrates from this event.
//
// On probe failure (binary missing, RPC error) we DO NOT emit; the
// existing `provider:status` channel already carries that diagnostic
// via probeStartupProviderStatuses and we don't want two banners
// fighting for the same condition.
type ProviderAccountEvent struct {
	Provider   string               `json:"provider"`
	AccountID  string               `json:"accountId,omitempty"`
	Account    provider.AccountInfo `json:"account"`
	Generation uint64               `json:"generation,omitempty"`
	Cleared    bool                 `json:"cleared,omitempty"`
}

// probeStartupAccountInfo runs ProbeClaudeAccount and ProbeCodexAccount
// concurrently. The probes themselves emit the
// `provider:account` event on cache miss, so this function is the
// orchestrator: spawn one goroutine per provider, swallow errors
// (provider:status carries the binary-level diagnostic), don't block
// app startup.
//
// The probes spawn short-lived subprocesses (5–8s each) on goroutines
// startupProbeWG joins at shutdown.
func (a *App) probeStartupAccountInfo() {
	if a.settings == nil {
		return
	}

	a.startupProbeWG.Go(func() {
		if a.retryClaudeStartupProbe(a.lifeCtx()) {
			a.providerLifecycleService().RequestClaudeUsage()
		}
	})
	a.startupProbeWG.Go(func() {
		_, _ = a.providerDiscoveryService().ProbeCodexAccount()
	})
	a.startupProbeWG.Go(func() {
		lookPath := a.resolveLookPath()
		if binary := a.providerBinaryPath(string(provider.Agy)); binary != "" && lookPath(binary) == nil {
			if _, err := a.providerDiscoveryService().ProbeAgyAccount(); err == nil {
				a.providerLifecycleService().RequestAgyUsage()
			}
		}
	})
}

// defaultClaudeStartupProbeBackoff is the wait before each retry of a
// failed startup Claude probe; the last delay repeats.
var defaultClaudeStartupProbeBackoff = [...]time.Duration{
	15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute,
}

// claudeStartupProbeBackoff is defaultClaudeStartupProbeBackoff unless a test
// set claudeStartupProbeBackoffForTest to shorten it.
func (a *App) claudeStartupProbeBackoff() []time.Duration {
	if len(a.claudeStartupProbeBackoffForTest) > 0 {
		return a.claudeStartupProbeBackoffForTest
	}
	return defaultClaudeStartupProbeBackoff[:]
}

// retryClaudeStartupProbe runs the Claude account probe until it succeeds or
// ctx ends, and reports whether it succeeded. The probe is what reports the
// CLI's model list; until one succeeds the picker serves the saved or shipped
// list. A failed probe emits nothing, and an expired login fails before any
// process is spawned, so a retry costs at most one bounded subprocess.
//
// While the binary does not resolve nothing is spawned or logged; the loop
// only looks again, so a CLI installed after launch is probed when it lands.
func (a *App) retryClaudeStartupProbe(ctx context.Context) bool {
	lookPath := a.resolveLookPath()
	lastLogged := ""
	backoff := a.claudeStartupProbeBackoff()
	for attempt := 0; ; attempt++ {
		delay := backoff[min(attempt, len(backoff)-1)]
		if binary := a.providerBinaryPath(string(provider.Claude)); binary != "" && lookPath(binary) == nil {
			_, err := a.providerDiscoveryService().ProbeClaudeAccount()
			if err == nil {
				return true
			}
			// One line per distinct failure: an expired login or a broken
			// binary fails the same way every attempt.
			if err.Error() != lastLogged {
				lastLogged = err.Error()
				log.Printf("claude startup probe failed (attempt %d), retrying until it answers: %v", attempt+1, err)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}
