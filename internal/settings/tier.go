package settings

import (
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"
	"sync"
)

// Tier says WHOSE preference a settings key is: the machine running the
// backend, the person using it, or the screen it is being read on. It is the
// taxonomy docs/specs/remote-access.md §6 describes ("One mechanism, three
// tiers"), stated here because `settings:updated` carries it (§8) and a
// consumer that must decide "does this change concern me?" cannot answer from
// the key name alone.
//
// THE TIER NOW DECIDES STORAGE. Phase 4 (residency.go) made this map the
// routing table for where a key persists: host tier in settings.json, user
// tier in the `ui_state` scope `user:default`, device tier in the calling
// connection's own `ui_state` bucket. Moving a key between tiers therefore
// moves where its value lives, and a key with no tier at all is not
// persistable — which is what `TestEverySettingsKeyHasATier` is guarding.
type Tier string

const (
	// TierHost configures the backend machine: the listeners it binds, the
	// provider binaries and environment it spawns with, what it retains, what
	// it reports, and the authorities it grants a provider session. §6: "it
	// configures the backend before identity or the DB matter, and must be
	// hand-editable when the UI is unreachable."
	TierHost Tier = "host"
	// TierUser is the person's working preference — it should follow them to
	// whatever machine they are driving: confirmations, commit-message style,
	// text-generation routing, hidden models, agent behaviour axes.
	TierUser Tier = "user"
	// TierDevice is a property of the screen in front of the user: fonts,
	// density, motion, sort order, the recent list, and the spinner's
	// appearance.
	TierDevice Tier = "device"
)

// schemaVersionKey is file bookkeeping, not a setting. writeSparse stamps
// CurrentSchemaVersion on every save, so a file written before versioning
// existed would report `$schemaVersion` as a changed key on the next
// unrelated save — a change no consumer can act on. It is excluded from the
// change set and deliberately carries no tier.
const schemaVersionKey = "$schemaVersion"

// tierByKey answers Tier for every JSON key on Settings.
//
// The keys §6 names explicitly are placed where it puts them. The rest were
// classified by the same question §6 asks: does this configure the BACKEND
// MACHINE (host), the PERSON (user), or the SCREEN (device)?
//
// TestEverySettingsKeyHasATier fails on any Settings field missing from this
// map, so a new setting cannot ship without a tier decision.
var tierByKey = map[string]Tier{
	// ---- host: what this backend machine is and what it may do ----------
	"network":                 TierHost,
	"claudeBinaryPath":        TierHost,
	"codexBinaryPath":         TierHost,
	"agyBinaryPath":           TierHost,
	"claudeCustomEnv":         TierHost,
	"codexCustomEnv":          TierHost,
	"agyCustomEnv":            TierHost,
	"claudeEnabled":           TierHost,
	"codexEnabled":            TierHost,
	"agyEnabled":              TierHost,
	"agyAllowAgentDelegation": TierHost,
	"claudeTuiEnabled":        TierHost,
	// Shared memory makes the memory folders writable roots of every
	// session: an authority granted to a provider session.
	"sharedMemoryEnabled":          TierHost,
	"retention":                    TierHost,
	"observabilityEventLogEnabled": TierHost,
	"observabilityOtlpEndpoint":    TierHost,
	"observabilityTracingEnabled":  TierHost,
	// The browser keys grant a provider session an authority over this
	// machine (a managed browser process, its persisted site data, and
	// filesystem reach outside the workspace). Host, like the binaries.
	"browserEnabled":               TierHost,
	"browserPersistSiteData":       TierHost,
	"browserAllowOutsideWorkspace": TierHost,
	// browserChromiumPath names an executable on THIS machine, like the
	// provider binaries above it.
	"browserChromiumPath": TierHost,
	// threadToolsEnabled grants a provider session on this machine the
	// authority to read and drive this computer's other threads. Host, for
	// the reason the browser keys are.
	"threadToolsEnabled": TierHost,
	// dictationSubscriptionEnabled spends this machine's Codex sign-in on
	// every client's dictation. Host, like the other grants above.
	"dictationSubscriptionEnabled": TierHost,
	// The OpenAI API dictation switch spends this machine's key, and its
	// options shape every client's transcription through it.
	"dictationAPIEnabled":   TierHost,
	"dictationAPIDelay":     TierHost,
	"dictationAPILanguages": TierHost,
	"dictationAPIKeywords":  TierHost,
	"dictationAPIPrompt":    TierHost,
	// Read aloud in OpenAI voices spends this machine's key too.
	"readAloudAPIEnabled": TierHost,
	// Keep-awake inhibits THIS machine's sleep, and workflowPaused is the
	// backend engine's own run state.
	"keepAwakeEnabled": TierHost,
	"keepAwakeScreen":  TierHost,
	"workflowPaused":   TierHost,
	// Window geometry is THIS machine's own window. It is written by the
	// geometry tracker, which has no RPC and no connection to derive a
	// device from, and the Windows launcher already keeps its own
	// per-installation file. Retiered from device 2026-08-31 (phase-4
	// design, docs/specs/remote-access.md §6).
	"window": TierHost,

	// ---- user: the person's working preferences -------------------------
	"confirmArchive":                   TierUser,
	"confirmDelete":                    TierUser,
	"autoPinNewThreads":                TierUser,
	"commitMessageStyle":               TierUser,
	"commitMessageStyleCustom":         TierUser,
	"textGenerationProvider":           TierUser,
	"textGenerationModel":              TierUser,
	"textGenerationReasoningEffort":    TierUser,
	"claudeHiddenModels":               TierUser,
	"codexHiddenModels":                TierUser,
	"agyHiddenModels":                  TierUser,
	"defaultThreadEnvMode":             TierUser,
	"worktreeBranchPrefix":             TierUser,
	"claudeAutoCompactStandardPercent": TierUser,
	"claudeAutoCompactExtendedPercent": TierUser,
	"codexAutoCompactStandardPercent":  TierUser,
	"codexAutoCompactExtendedPercent":  TierUser,
	"gitlabSelfHostedHosts":            TierUser,
	// How the person wants an agent to behave — prompt and tool overrides,
	// thinking budget, cross-session recall, subagent and memory caps. These
	// travel with the person, not with the machine that happens to spawn the
	// process.
	"claudeThinking":              TierUser,
	"claudeCrossSession":          TierUser,
	"claudeOutputStyle":           TierUser,
	"claudeTodoRemindersDisabled": TierUser,
	"claudeToolMemoryLimit":       TierUser,
	"claudeSubagentLimits":        TierUser,
	"claudeDisabledTools":         TierUser,
	"codexDisabledTools":          TierUser,
	"claudePromptOverrides":       TierUser,
	"codexPromptOverrides":        TierUser,
	"agyPromptOverrides":          TierUser,
	"agentGuideEnabled":           TierUser,
	// Assistants and issue trackers on or off are the person's choice of how
	// they work, like the guide and the profiles beside them. Backend behavior
	// reads them (the wake supervisor's pause, tracker sync and MCP tools), so
	// neither is device tier.
	"assistantsEnabled":    TierUser,
	"issueTrackersEnabled": TierUser,
	"agentProfiles":        TierUser,
	"agentNotes":           TierUser,
	"subThreadLevels":      TierUser,
	// The providers' own memory is a spawn-time preference of the same
	// kind; shared memory is host tier, since it grants write access
	// outside the workspace.
	"claudeOwnMemoryOff": TierUser,
	"codexOwnMemoryOff":  TierUser,
	// The command timeout ceiling is the same kind of preference.
	"claudeMaxCommandTimeoutHours": TierUser,
	// Account auto-switch applies to every provider and travels with the
	// person (docs/specs/account-auto-switch.md#settings).
	"accountAutoSwitchStrategy":  TierUser,
	"accountAutoSwitchThreshold": TierUser,
	"accountAutoContinue":        TierUser,

	// Retiered from device 2026-08-31: both are read by BACKEND behaviour
	// rather than rendered by a client, and one backend behaviour cannot
	// be driven by a per-screen value.
	//
	//   - backgroundGitFetch drives the periodic fetch loop
	//     (app_git_background_fetch.go), which runs once for the whole
	//     backend with no caller to attribute a read to.
	//   - editor names the editor this backend SPAWNS. OpenInEditor
	//     launches a process on the backend machine, so the preference
	//     describes what is installed there, not what a screen looks
	//     like.
	"backgroundGitFetch": TierUser,
	"editor":             TierUser,
	// Retiered from device 2026-09-03: how a person likes their project
	// list ordered is a preference about their own work, not about the
	// screen showing it. The sidebar store has always said so in prose
	// ("a user preference, not view state"), and the two halves
	// disagreeing meant a phone and a laptop sorted differently with
	// nothing in the UI to explain why. Its value on installs that
	// predate this move is promoted out of the screen bucket it was
	// written into; see retieredKeys in residency.go.
	"projectSortMode": TierUser,

	// ---- device: this screen and this installation ----------------------
	"lowPowerMode":          TierDevice,
	"sansFont":              TierDevice,
	"monoFont":              TierDevice,
	"fontSize":              TierDevice,
	"paneDensity":           TierDevice,
	"activityRunWindowRows": TierDevice,
	"activityRunDefault":    TierDevice,
	"streamingEnabled":      TierDevice,
	"diffWordWrap":          TierDevice,
	"collapseDiffPreviews":  TierDevice,
	"timestampFormat":       TierDevice,
	"usagePeriod":           TierDevice,
	"recentWorkspaces":      TierDevice,
	// OS notifications are a property of the SCREEN they interrupt: a
	// laptop at the desk wants approval alerts, a phone in a pocket wants
	// only the ones that block work, and a wall display wants none. §9
	// states the tier ("per event type × per backend").
	//
	// These are read by backend code, which the retiering note above says
	// is the mark of a user-tier key — and the distinction is real, not a
	// carve-out. backgroundGitFetch and editor drive ONE backend behaviour
	// with no screen attached to it, so a per-screen value has no caller to
	// resolve against. A notification has one: it is presented ON a screen,
	// and the host-side sender resolves these against the backend
	// machine's own screen bucket (Service.BackendScreen), exactly as an
	// attached remote client will resolve them against its own.
	"notificationsEnabled":    TierDevice,
	"notifyTurnComplete":      TierDevice,
	"notifyApprovalNeeded":    TierDevice,
	"notifyError":             TierDevice,
	"notifyProviderSignedOut": TierDevice,
	"notifyWorkflowAttention": TierDevice,
	"notifyAppUpdate":         TierDevice,
	"notifyThreadAttention":   TierDevice,
	"notifyHiddenThreads":     TierDevice,
	// The "quiet when" key is the same tier for the same reason, one step
	// further in: it does not ask which moments matter, it asks whether
	// THIS screen is already being looked at. That question has no answer
	// at all without a screen to ask it of.
	"notifyQuietWhen": TierDevice,
	// Sounds are the same tier for the same reason once more: a cue plays
	// out of the speakers of ONE screen, and which cue (or whether any) is
	// that screen's answer. A laptop at the desk and a phone in a pocket do
	// not want the same one.
	"notificationSoundsEnabled":  TierDevice,
	"notifySoundTurnComplete":    TierDevice,
	"notifySoundInputNeeded":     TierDevice,
	"notifySoundAttention":       TierDevice,
	"notifySoundCueTurnComplete": TierDevice,
	"notifySoundCueInputNeeded":  TierDevice,
	"notifySoundCueAttention":    TierDevice,
	// Spinner appearance is display, like fonts and motion.
	"spinnerVerbsEnabled":         TierDevice,
	"spinnerAnimationsEnabled":    TierDevice,
	"spinnerBuiltinVerbsDisabled": TierDevice,
	"spinnerCustomVerbs":          TierDevice,
	"spinnerDisabledAnimations":   TierDevice,
	"spinnerCompactionAnimation":  TierDevice,
}

// TierForKey reports the tier a settings key belongs to. An unknown key
// answers TierHost and false: the caller learns the key was never classified
// rather than silently receiving a plausible-looking answer, and the
// fail-closed default is the most restrictive of the three (§6 gives host-tier
// writes the step-up requirement).
func TierForKey(key string) (Tier, bool) {
	tier, ok := tierByKey[key]
	if !ok {
		return TierHost, false
	}
	return tier, true
}

// defaultKeyValues is DefaultSettings under the same per-key projection,
// computed once. Seeding compares against it to skip a file value that only
// restates a default, and the residency writer never has to re-marshal the
// defaults to answer "is this key still at its default?".
var defaultKeyValues = sync.OnceValue(func() map[string]string {
	values, err := keyValues(DefaultSettings)
	if err != nil {
		// DefaultSettings is a compile-time literal of JSON-encodable types;
		// this cannot fail without the struct itself being unmarshalable,
		// which every other path here would fail on too.
		log.Printf("settings: project defaults: %v", err)
		return map[string]string{}
	}
	return values
})

// keyValues projects a Settings value onto its per-key JSON encoding, which is
// what change detection compares. Marshalling produces independent strings, so
// a probe taken before a mutation survives an in-place edit of the value it
// was taken from.
func keyValues(current Settings) (map[string]string, error) {
	encoded, err := json.Marshal(current)
	if err != nil {
		return nil, fmt.Errorf("settings: encode for change detection: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &raw); err != nil {
		return nil, fmt.Errorf("settings: decode for change detection: %w", err)
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		out[key] = string(value)
	}
	return out, nil
}

// rowValue encodes one key's field of current the way keyValues would if the
// field were not omitempty. keyValues leaves out an omitempty field at its
// zero value, and a store row needs the value itself.
func rowValue(current Settings, key string) (string, error) {
	value := reflect.ValueOf(current)
	fields := value.Type()
	for i := range fields.NumField() {
		name, _, _ := strings.Cut(fields.Field(i).Tag.Get("json"), ",")
		if name != key {
			continue
		}
		encoded, err := json.Marshal(value.Field(i).Interface())
		if err != nil {
			return "", fmt.Errorf("encode %s: %w", key, err)
		}
		return string(encoded), nil
	}
	return "", fmt.Errorf("no settings field is named %q", key)
}

// changedKeys reports the keys whose value differs between two projections,
// sorted. A key present on one side only counts as changed — that is a field
// crossing its omitempty boundary, which is a real change.
func changedKeys(before, after map[string]string) []string {
	var keys []string
	for key, afterValue := range after {
		if key == schemaVersionKey {
			continue
		}
		if beforeValue, ok := before[key]; !ok || beforeValue != afterValue {
			keys = append(keys, key)
		}
	}
	for key := range before {
		if key == schemaVersionKey {
			continue
		}
		if _, ok := after[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}
