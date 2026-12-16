package app

import (
	"encoding/json"
	"testing"

	"agent-overflow/internal/provider"
)

// A session on a dedicated account with a turn open is demand for that
// account only: the pool's read and auto-switch never see it, and a pooled
// session's open turn is the pool's alone.
func TestActiveWorkOnADedicatedAccountIsThatAccountsAlone(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()
	claudeName := string(provider.Claude)

	putLiveSession(t, app, "dedicated-running", claudeName, "claude-opus-5", "claude-opus-5")
	entry, _ := app.sessionManager().get("dedicated-running")
	entry.DedicatedAccount, entry.CredentialAccountID = true, "dedicated"
	app.sessionManager().put("dedicated-running", entry)
	openClaudeTurn(t, app, "dedicated-running")

	if app.providerHasActiveWork(claudeName) || len(app.providerActiveWork(claudeName)) != 0 {
		t.Fatal("a dedicated session's open turn counts as the pool's demand")
	}
	if !app.dedicatedHasActiveWork(claudeName, "dedicated") || !app.dedicatedHasActiveWork(string(provider.ClaudeTUI), "dedicated") {
		t.Fatal("a dedicated session's open turn is not its account's")
	}
	if app.dedicatedHasActiveWork(claudeName, "other") || app.dedicatedHasActiveWork(string(provider.Codex), "dedicated") {
		t.Fatal("a dedicated session's open turn counts for another account")
	}

	putLiveSession(t, app, "pooled-running", claudeName, "claude-opus-5", "claude-opus-5")
	openClaudeTurn(t, app, "pooled-running")
	if !app.providerHasActiveWork(claudeName) {
		t.Fatal("a pooled session's open turn is not the pool's demand")
	}
	if active := app.providerActiveWork(claudeName); len(active) != 1 || active[0].ThreadID != "pooled-running" {
		t.Fatalf("pool demand = %+v, want the pooled session alone", active)
	}
	if app.dedicatedHasActiveWork(claudeName, "") {
		t.Fatal("a pooled session's open turn counts as a dedicated account's")
	}
}

// A dedicated Codex session's usage frame that arrives before its session is
// registered (a broadcast on the account's shared connection while it opens)
// is cached under its account, never as an unattributed reading; a pooled
// session's frame in the same state stays unattributed, as before.
func TestADedicatedReadingBeforeRegistrationCarriesItsAccount(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.ensureTriageRouter()
	codex := string(provider.Codex)
	meta, err := json.Marshal(provider.RateLimitsSnapshot{Provider: codex, Limits: []provider.RateLimitEntry{{LimitID: "codex", WindowMins: 300, UsedPercent: 61}}})
	if err != nil {
		t.Fatal(err)
	}
	frame := func(threadID, dedicatedAccountID string) {
		ref := rig.thread(t, threadID, codex)
		// The start commits the thread to the session before it spawns; the
		// registry has no entry until the start returns.
		app.triageRouter().MarkThreadActive(ref.ID(), "opening")
		app.sessionEventHandler(ref.ID(), "opening", codex, dedicatedAccountID)(provider.ProviderEvent{
			Kind: provider.EventRateLimits, ThreadID: ref.ID(), Meta: meta,
		})
		if err := app.providerEvents.drain(ref.ID()); err != nil {
			t.Fatal(err)
		}
	}
	lifecycle := app.providerLifecycleService()

	frame("dedicated-opening", rig.codexID)
	if snapshot, ok := lifecycle.Snapshot(codex, rig.codexID); !ok || snapshot.Limits[0].UsedPercent != 61 {
		t.Fatalf("dedicated reading = %+v, %v", snapshot, ok)
	}
	if _, ok := lifecycle.Snapshot(codex, ""); ok {
		t.Fatal("the dedicated session's reading is cached unattributed")
	}

	frame("pooled-opening", "")
	if _, ok := lifecycle.Snapshot(codex, ""); !ok {
		t.Fatal("the pooled session's reading is no longer cached as before")
	}
}
