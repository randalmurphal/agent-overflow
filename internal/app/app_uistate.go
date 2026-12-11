package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/identity"
	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"

	"github.com/google/uuid"
)

// UI-state bindings: the wire surface over a connection's own ui_state
// bucket. The shipped frontend reads its bucket once (GetUIState) to
// migrate legacy view state into its own localStorage
// (frontend/src/lib/stores/appStorage.ts); the same buckets hold the
// device settings tier (internal/settings/residency.go). A bucket lives
// in the ui_state table under a scope this package builds from the
// CONNECTION — never from a parameter, which is the identity hole
// docs/specs/remote-access.md §6 opens by naming: a caller-supplied
// client id is a bearer string, and any client could spell another's.
//
// Two scope shapes, resolved by uiStateScope below: "device:<id>" for a
// paired device, "client:<id>" for a screen on this backend's own local
// page channel. "user:<id>" stays reserved for the user tier (§6).
//
// GetUIState carries the `session` FLOOR rather than a settings scope: the
// table is keyed per screen — remote clients (--connect, LAN browsers) own
// their own buckets — and the bucket a call may touch is resolved from the
// connection below, never from an argument. So the authority is "you are a
// session reading your own bucket", which is the one thing the floor says.
// The rows are opaque strings, and a session reaches no bucket but its own.

// validClientID bounds every id that reaches a scope string — the client
// id a screen declares on its upgrade URL and the device id a session
// resolves to alike. It accepts the shapes all three sides mint (Go
// uuid.NewString, frontend crypto.randomUUID) with room for future
// formats: 8..64 chars of [A-Za-z0-9-].
//
// The bound is what keeps a colon, a path separator, or an empty string
// out of the scope namespace, so it stays in front of scope building even
// now that the ids are backend-resolved rather than caller-supplied: an
// id that could carry a colon could name somebody else's namespace.
func validClientID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	return true
}

// EnsureClientIDIn loads or creates the durable client identity shared by the
// pre-Start bootstrap manifest and the post-Start UI-state migration.
func EnsureClientIDIn(dir string) string {
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, "client-id.json")
	var state struct {
		ClientID string `json:"clientId"`
	}
	found, err := atomicfile.ReadJSON(path, &state)
	if err != nil {
		log.Printf("client-id: read %s: %v", path, err)
	}
	if found && validClientID(state.ClientID) {
		return state.ClientID
	}
	state.ClientID = uuid.NewString()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("client-id: mkdir %s: %v", dir, err)
		return ""
	}
	if err := atomicfile.WriteJSON(path, state); err != nil {
		log.Printf("client-id: write %s: %v", path, err)
		return ""
	}
	return state.ClientID
}

// errNoUIStateBucket is the one refusal that means "this connection has no
// bucket", as opposed to "this connection may not have one". A launch-
// credential tool, an in-process saga and a test all land here, and callers
// that can answer from defaults (settingsScreen) treat it as a normal answer
// rather than an error.
var errNoUIStateBucket = errors.New("ui state: this connection names neither a session nor a client")

// uiStateScope resolves the bucket this call may touch, from the
// connection and nothing else (docs/specs/remote-access.md §6, "Fix the
// identity hole").
//
// Three outcomes:
//
//  1. The connection presented a session whose device is a PAIRED one →
//     "device:<deviceID>". The screen's declared client id is ignored:
//     a paired device is the unit the spec scopes device-tier state to,
//     and its state is dropped when the device is revoked.
//  2. The connection presented a session on the LOCAL page channel →
//     "client:<declared client id>", exactly today's buckets. See the
//     comment on that branch; the carve-out is deliberate.
//  3. No session at all → the same client scope, which keeps every
//     launch-credential client (the harness CLI, the e2e rig, a
//     `--connect` stub predating the forwarded credential) working
//     unchanged. A connection with neither a session nor a declared
//     client id gets an error: there is no anonymous bucket, because one
//     would be a bucket every anonymous connection shares.
//
// A session the core refuses is an error rather than a fall-through to
// the client scope. Falling through would hand a revoked device a
// working bucket by dropping the credential it presented, which is the
// opposite of what revoking it meant.
func (a *App) uiStateScope(ctx context.Context) (string, error) {
	scope, _, err := a.uiStateScreen(ctx)
	return scope, err
}

// uiStateScreen is uiStateScope plus the second half of the same answer: the
// CLASS of screen behind the bucket, which the settings device tier resolves
// its class defaults from (internal/settings/classdefaults.go).
//
// One derivation for both, because they are one fact. A bucket resolved here
// and a class resolved somewhere else could disagree, and the disagreement
// would be silent — a paired phone reading desktop defaults out of its own
// bucket looks exactly like a phone whose owner changed the setting.
func (a *App) uiStateScreen(ctx context.Context) (string, settings.DeviceClass, error) {
	if sessionID := transport.SessionFromContext(ctx); sessionID != "" {
		state := a.identityState()
		if state == nil {
			return "", "", fmt.Errorf("ui state: this connection names a session and identity is not wired")
		}
		session, reason := state.sessions.Live(sessionID)
		if reason.Refused() {
			return "", "", fmt.Errorf("ui state: session refused (%s)", reason.Code())
		}
		device, err := a.store.GetDevice(session.DeviceID)
		if err != nil {
			return "", "", fmt.Errorf("ui state: read the session's device: %w", err)
		}
		if device.Channel != identity.LocalChannel {
			if !validClientID(device.ID) {
				return "", "", fmt.Errorf("ui state: device id is not a usable scope")
			}
			return "device:" + device.ID, settingsDeviceClass(device.Class), nil
		}
		// The local page channel names the BACKEND's own channel, not one
		// screen. The embedded webview, the WSL relay and the `--connect`
		// stub all present the single session this backend minted for
		// itself, so scoping by it would collapse several distinct screens
		// — two desktops, a relayed window, a stub — into one bucket and
		// make them fight over pane layout and window geometry.
		//
		// So per-screen buckets stay keyed on the durable client id until
		// native clients pair as their own devices (phase 5). That id is
		// declared by the peer, which is exactly as strong as it was
		// before this change and no weaker: the only connections reaching
		// this branch are ones already holding this backend's own
		// loopback-only credential.
		//
		// The class of such a screen is DESKTOP, and it is read off the
		// branch rather than off the local channel's device row on purpose:
		// that row describes the CHANNEL, which several distinct screens
		// share, so its class could not describe any one of them. Every
		// surface on it is this machine's own — the embedded webview, the
		// WSL-relayed window, a `--connect` stub — and the channel is
		// loopback-bound, so no phone can reach this branch at all.
	}
	client := transport.ClientFromContext(ctx).DeviceID
	if !validClientID(client) {
		return "", settings.DeviceDesktop, errNoUIStateBucket
	}
	return "client:" + client, settings.DeviceDesktop, nil
}

// settingsDeviceClass converts a device row's recorded class into the
// settings package's mirror of it (internal/settings/classdefaults.go says
// why the two are mirrored rather than one importing the other).
//
// An unreadable class resolves to DESKTOP rather than to nothing. The column
// is CHECK-constrained to the declared set, so the only value that can land
// here undeclared is the empty string of a zero-valued row — and a device we
// cannot classify is most likely this machine's own kind of screen, which is
// also what every device resolved as before the class table existed.
func settingsDeviceClass(class string) settings.DeviceClass {
	if converted := settings.DeviceClass(class); converted.Valid() {
		return converted
	}
	return settings.DeviceDesktop
}

// settingsScreen resolves the screen the caller's DEVICE-tier settings belong
// to (internal/settings/residency.go): its bucket and its class. Same
// derivation as uiStateScope, one difference — a connection with no bucket at
// all is not an error here.
//
// Reading a bucket and reading settings are different acts. GetUIState with
// no bucket has nothing to answer with, but settings always have an answer —
// the class defaults — and a background saga or a test asking for settings
// must get them rather than a refusal. A session the core REFUSES still
// errors, because that refusal is about the credential, not about the bucket.
func (a *App) settingsScreen(ctx context.Context) (string, settings.DeviceClass, error) {
	scope, class, err := a.uiStateScreen(ctx)
	if errors.Is(err, errNoUIStateBucket) {
		return "", class, nil
	}
	return scope, class, err
}

// settingsCaller is the ONE way this package gets a per-connection settings
// view. Every bound method that reads or writes settings for whoever is on
// the other end goes through it, so the bucket and the class are resolved
// together, from the same connection, in one place — the pairing a second
// derivation site would eventually get wrong.
func (a *App) settingsCaller(ctx context.Context) (settings.Caller, error) {
	bucket, class, err := a.settingsScreen(ctx)
	if err != nil {
		return settings.Caller{}, err
	}
	return a.settings.For(bucket, class), nil
}

// GetUIState returns the calling connection's full persisted UI-state
// bucket. A fresh client gets an empty map — defaults, not an error.
//
//ao:scope session
//ao:route home
func (a *App) GetUIState(ctx context.Context) (map[string]string, error) {
	if a.store == nil {
		return nil, fmt.Errorf("ui state: store unavailable")
	}
	scope, err := a.uiStateScope(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := a.store.GetUIState(scope)
	if err != nil {
		return nil, err
	}
	// client:preferences is served solely through GetClientPreferences /
	// SetClientPreferences so legacy appStorage hydration never copies up to
	// 64 KB of UI preferences into the layout storage bucket.
	delete(rows, settings.ClientPreferencesUIStateKey)
	return rows, nil
}

// GetClientPreferences returns the calling screen's opaque frontend
// preferences JSON object from its own ui_state bucket, or "" if none has been
// persisted yet.
//
//ao:scope session
//ao:route home
func (a *App) GetClientPreferences(ctx context.Context) (string, error) {
	if a.store == nil {
		return "", fmt.Errorf("client preferences: store unavailable")
	}
	if _, refusal, hasSession := a.callerGrants(ctx); hasSession && refusal != "" {
		return "", transport.AuthRefused(refusal)
	}
	scope, err := a.uiStateScope(ctx)
	if err != nil {
		return "", err
	}
	rows, err := a.store.GetUIState(scope)
	if err != nil {
		return "", err
	}
	return rows[settings.ClientPreferencesUIStateKey], nil
}

// SetClientPreferences stores the calling screen's opaque, size-bounded
// frontend preferences JSON object in its own ui_state bucket. Go validates
// only size and JSON-object syntax and never interprets individual keys.
//
//ao:scope session
//ao:route home
func (a *App) SetClientPreferences(ctx context.Context, raw string) error {
	if a.store == nil {
		return fmt.Errorf("client preferences: store unavailable")
	}
	if _, refusal, hasSession := a.callerGrants(ctx); hasSession && refusal != "" {
		return transport.AuthRefused(refusal)
	}
	if err := settings.ValidateClientPreferencesJSON(raw); err != nil {
		return err
	}
	scope, err := a.uiStateScope(ctx)
	if err != nil {
		return err
	}
	return a.store.SetUIState(scope, map[string]string{
		settings.ClientPreferencesUIStateKey: raw,
	})
}

// migrateClientPreferencesFromLegacy folds each client/device bucket's retired
// typed UI preference rows (plus the 5 retired user:default UI preference rows
// and any settings.json fallback for the backend's own screen) into that
// bucket's single opaque `client:preferences` JSON blob, then deletes the old
// typed rows (and dead `recentWorkspaces`). Unexpiring and idempotent: an
// existing `client:preferences` blob is never overwritten, and if writing any
// bucket fails, the old rows are kept so the next boot retries cleanly.
func migrateClientPreferencesFromLegacy(configDir string, st *store.Store, backendBucket string) error {
	if st == nil {
		return nil
	}
	cleanupDeviceKeys := append(
		slices.Clone(settings.LegacyClientPreferenceDeviceKeys),
		"recentWorkspaces",
		"activityRunDefault",
	)
	allLegacyKeys := make([]string, 0, len(cleanupDeviceKeys)+len(settings.LegacyClientPreferenceUserKeys))
	allLegacyKeys = append(allLegacyKeys, cleanupDeviceKeys...)
	allLegacyKeys = append(allLegacyKeys, settings.LegacyClientPreferenceUserKeys...)

	legacyScopes, err := st.ListUIStateScopesWithKeys(allLegacyKeys)
	if err != nil {
		return fmt.Errorf("client preferences migration: list legacy ui_state scopes: %w", err)
	}
	hasBackendBucket := backendBucket != "" && backendBucket != "client:"

	// Fast path once migrated: no legacy rows remain in SQLite, and if the
	// backend's own bucket already has its blob (or there is no settings.json
	// carrying legacy keys), skip reading settings.json and every other bucket.
	var legacyFile map[string]json.RawMessage
	var errs []error
	readLegacyFile := func() {
		if configDir == "" {
			return
		}
		raw, readErr := os.ReadFile(filepath.Join(configDir, "settings.json"))
		if readErr != nil {
			if !os.IsNotExist(readErr) {
				errs = append(errs, fmt.Errorf("client preferences migration: read settings.json: %w", readErr))
			}
			return
		}
		if parseErr := json.Unmarshal(raw, &legacyFile); parseErr != nil {
			errs = append(errs, fmt.Errorf("client preferences migration: parse settings.json: %w", parseErr))
		}
	}

	if len(legacyScopes) == 0 {
		if !hasBackendBucket {
			return nil
		}
		backendRows, err := st.GetUIState(backendBucket)
		if err != nil {
			return fmt.Errorf("client preferences migration: read %s: %w", backendBucket, err)
		}
		if backendRows[settings.ClientPreferencesUIStateKey] != "" {
			return nil
		}
		readLegacyFile()
		hasFileLegacy := false
		for _, key := range settings.LegacyClientPreferenceUserKeys {
			if raw, ok := legacyFile[key]; ok && validNonNullJSON(string(raw)) {
				hasFileLegacy = true
				break
			}
		}
		if !hasFileLegacy {
			for _, key := range settings.LegacyClientPreferenceDeviceKeys {
				if raw, ok := legacyFile[key]; ok && validNonNullJSON(string(raw)) {
					hasFileLegacy = true
					break
				}
			}
		}
		if !hasFileLegacy {
			return errors.Join(errs...)
		}
	} else {
		readLegacyFile()
	}

	userRows, err := st.GetUIState(settings.UserScope)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("client preferences migration: read %s: %w", settings.UserScope, err))...)
	}
	// Resolve the 5 former TierUser UI preference values from user:default,
	// falling back to settings.json for direct upgrades from pre-tier files.
	sharedUserValues := make(map[string]json.RawMessage, len(settings.LegacyClientPreferenceUserKeys))
	for _, key := range settings.LegacyClientPreferenceUserKeys {
		if raw, ok := userRows[key]; ok && validNonNullJSON(raw) {
			sharedUserValues[key] = json.RawMessage(raw)
			continue
		}
		if raw, ok := legacyFile[key]; ok && validNonNullJSON(string(raw)) {
			sharedUserValues[key] = raw
		}
	}

	// If any retired user:default values exist, every existing screen bucket
	// needs a chance to fold them; otherwise visit only scopes holding legacy keys.
	candidateScopes := legacyScopes
	if len(sharedUserValues) > 0 {
		allScopes, err := st.ListUIStateScopes()
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("client preferences migration: list ui_state scopes: %w", err))...)
		}
		candidateScopes = allScopes
	}
	buckets := make([]string, 0, len(candidateScopes)+1)
	for _, scope := range candidateScopes {
		if strings.HasPrefix(scope, "client:") || strings.HasPrefix(scope, "device:") {
			buckets = append(buckets, scope)
		}
	}
	if hasBackendBucket && !slices.Contains(buckets, backendBucket) {
		buckets = append(buckets, backendBucket)
	}

	allMigrated := true
	for _, bucket := range buckets {
		rows, err := st.GetUIState(bucket)
		if err != nil {
			errs = append(errs, fmt.Errorf("client preferences migration: read %s: %w", bucket, err))
			allMigrated = false
			continue
		}
		if rows[settings.ClientPreferencesUIStateKey] == "" {
			merged := make(map[string]json.RawMessage, len(sharedUserValues)+len(settings.LegacyClientPreferenceDeviceKeys))
			for key, raw := range sharedUserValues {
				merged[key] = raw
			}
			for _, key := range settings.LegacyClientPreferenceDeviceKeys {
				if raw, ok := rows[key]; ok && validNonNullJSON(raw) {
					merged[key] = json.RawMessage(raw)
					continue
				}
				if bucket == backendBucket {
					if raw, ok := legacyFile[key]; ok && validNonNullJSON(string(raw)) {
						merged[key] = raw
					}
				}
			}
			if len(merged) > 0 {
				encoded, err := json.Marshal(merged)
				if err != nil {
					errs = append(errs, fmt.Errorf("client preferences migration: encode %s: %w", bucket, err))
					allMigrated = false
					continue
				}
				if err := st.SetUIState(bucket, map[string]string{
					settings.ClientPreferencesUIStateKey: string(encoded),
				}); err != nil {
					errs = append(errs, fmt.Errorf("client preferences migration: write %s: %w", bucket, err))
					allMigrated = false
					continue
				}
				log.Printf("client preferences migration: folded %d key(s) into %s", len(merged), bucket)
			}
		}

		var stale []string
		for _, key := range cleanupDeviceKeys {
			if _, ok := rows[key]; ok {
				stale = append(stale, key)
			}
		}
		if len(stale) > 0 {
			if err := st.DeleteUIState(bucket, stale); err != nil {
				errs = append(errs, fmt.Errorf("client preferences migration: clean %s: %w", bucket, err))
			}
		}
	}

	if allMigrated {
		var staleUser []string
		for _, key := range settings.LegacyClientPreferenceUserKeys {
			if _, ok := userRows[key]; ok {
				staleUser = append(staleUser, key)
			}
		}
		if len(staleUser) > 0 {
			if err := st.DeleteUIState(settings.UserScope, staleUser); err != nil {
				errs = append(errs, fmt.Errorf("client preferences migration: clean %s: %w", settings.UserScope, err))
			}
		}
	}
	return errors.Join(errs...)
}

func validNonNullJSON(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return trimmed != "" && trimmed != "null" && json.Valid([]byte(trimmed))
}

// migrateUIStateFromSettings performs the one-shot move of the UI view
// state that used to persist in settings.json — paneLayout and
// collapsedProjects, fields the Settings struct no longer declares —
// into this installation's ui_state bucket (the embedded client's
// identity from client-id.json). It reads the raw file because the
// typed loader silently drops unknown keys. Idempotent: a key already
// present in the bucket is never overwritten, and the stale JSON keys
// vanish from settings.json on its next sparse save. Failures log and
// continue — worst case the user re-collapses a project or re-arranges
// panes once; blocking startup over view state would be backwards.
func migrateUIStateFromSettings(configDir string, st *store.Store) {
	clientID := EnsureClientIDIn(configDir)
	if clientID == "" || st == nil {
		return
	}
	raw, err := os.ReadFile(filepath.Join(configDir, "settings.json"))
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("ui state migration: read settings.json: %v", err)
		}
		return
	}
	var legacy map[string]json.RawMessage
	if err := json.Unmarshal(raw, &legacy); err != nil {
		log.Printf("ui state migration: parse settings.json: %v", err)
		return
	}

	scope := "client:" + clientID
	existing, err := st.GetUIState(scope)
	if err != nil {
		log.Printf("ui state migration: read bucket: %v", err)
		return
	}

	// settings.json key → ui_state key. Values move as their raw JSON;
	// the frontend readers validate shape on load, same as they did
	// against the settings wire value.
	moves := map[string]string{
		"paneLayout":        "paneLayout",
		"collapsedProjects": "sidebar:collapsedProjects",
	}
	entries := make(map[string]string, len(moves))
	for settingsKey, uiStateKey := range moves {
		value, ok := legacy[settingsKey]
		if !ok || string(value) == "null" {
			continue
		}
		if _, taken := existing[uiStateKey]; taken {
			continue
		}
		entries[uiStateKey] = string(value)
	}
	if len(entries) == 0 {
		return
	}
	if err := st.SetUIState(scope, entries); err != nil {
		log.Printf("ui state migration: write bucket: %v", err)
		return
	}
	log.Printf("ui state migration: moved %d settings.json key(s) into %s", len(entries), scope)
}
