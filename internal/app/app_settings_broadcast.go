package app

import (
	"slices"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/settings"
)

// The `settings:updated` broadcast.
//
// Every persisted settings mutation broadcasts the tier it moved and the keys
// it moved in that tier, so a second attached client converges without a
// refresh — the RPC's return value only ever reaches the client that issued
// it. The rules match `thread:updated` (app_thread_broadcast.go), with one
// difference that is deliberate:
//
//   - One emit per tier a write moved. A settings-panel save touching a font
//     and a confirmation is two frames, because the two tiers are separately
//     authorized (spec §6) and, from phase 4, separately stored.
//   - A write that changed nothing emits nothing. The settings service reports
//     the changed keys, so a repeat save of an unchanged form is silent.
//   - **The frame names keys, never values.** GetSettings projects values
//     per caller (settingsForCaller); a broadcast carrying values would be
//     the single place around that. Receivers re-read through GetSettings
//     and get their own projection, the same one the initiator got back from
//     its own write when both hold the same scopes.
//
// Registered once at startup (registerSettingsBroadcast); the settings service
// holds exactly one observer, which is what keeps this the only emit site.

// SettingsUpdatedEvent is the wire shape for settings:updated.
//
// Tier is one of "host" / "user" / "device" — WHOSE preference moved (the
// backend machine's, the person's, or this screen's). Keys are the changed
// settings keys belonging to that tier, sorted.
type SettingsUpdatedEvent struct {
	Tier string   `json:"tier"`
	Keys []string `json:"keys"`
}

// setSettingsService installs the settings service AND its broadcast in one
// step, so an App can never hold a service whose writes nothing announces.
// TestSettingsServiceIsInstalledThroughOneHelper keeps this the only
// assignment site; a second one would be a settings surface that silently
// stopped converging other clients.
func (a *App) setSettingsService(service *settings.Service) {
	a.settings = service
	a.registerSettingsBroadcast()
}

// registerSettingsBroadcast wires the settings service's change observer to
// the event bus.
func (a *App) registerSettingsBroadcast() {
	if a.settings == nil {
		return
	}
	a.settings.SetChangeObserver(func(changes []settings.TierChange) {
		// Message search shows or hides assistants before any client hears
		// of the change and requeries (app_assistants_switch.go).
		if _, ok := switchRevision(changes, "assistantsEnabled"); ok && a.store != nil {
			a.store.HideAssistants(!a.currentSettings().AssistantsEnabled)
		}
		promptsMoved := false
		for _, change := range changes {
			a.emitEvent(eventchan.SettingsUpdated, SettingsUpdatedEvent{
				Tier: string(change.Tier),
				Keys: change.Keys,
			})
			promptsMoved = promptsMoved || slices.ContainsFunc(change.Keys, settings.IsPromptOverrideKey)
		}
		// A prompt override change (in the app, or a prompt file reload)
		// never reaches a running session; it flags the live threads whose
		// next start would use a different prompt.
		if promptsMoved {
			a.reconcileStalePromptSessions()
		}
		// A live recording admitted while live dictation was on, before
		// this write switched it, saw it go off: it ends now, not at its
		// next piece, and a quick off and on again cannot spare it.
		if revision, ok := switchRevision(changes, "dictationAPIEnabled"); ok {
			a.liveDictations().RevokeBefore(revision)
		}
		// The same for recorded dictation: a transcription admitted before
		// this write ends, its sign-in retry included.
		if revision, ok := switchRevision(changes, "dictationSubscriptionEnabled"); ok {
			a.dictationRecordings().RevokeBefore(revision)
		}
		// The same for read aloud in OpenAI voices: sentences admitted
		// before this write are dropped and their syntheses ended.
		if revision, ok := switchRevision(changes, "readAloudAPIEnabled"); ok {
			a.readAloudSentences().RevokeBefore(revision)
		}
		// The same for continues after a usage limit: threads that started
		// waiting before this write no longer receive one.
		if revision, ok := switchRevision(changes, "accountAutoContinue"); ok {
			a.accountSwitch().RevokeWaitsBefore(revision)
		}
		// Assistants turned off pause, and turned on resume
		// (app_assistants_switch.go).
		if _, ok := switchRevision(changes, "assistantsEnabled"); ok {
			a.onAssistantsSettingChanged()
		}
		// Issue trackers turned off stop background sync, active subscriptions
		// and activity recording; turned on resumes them
		// (app_tracker_switch.go).
		if _, ok := switchRevision(changes, "issueTrackersEnabled"); ok {
			a.onTrackersSettingChanged()
		}
	})
}

// switchRevision is the revision of the write that changed the setting
// key, if this one did.
func switchRevision(changes []settings.TierChange, key string) (uint64, bool) {
	for _, change := range changes {
		if slices.Contains(change.Keys, key) {
			return change.Revision, true
		}
	}
	return 0, false
}
