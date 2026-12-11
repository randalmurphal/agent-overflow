package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/settings"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

func TestClientPreferencesRoundTripAndCallerIsolation(t *testing.T) {
	t.Parallel()
	app := withTierStore(t, newTestAppWithStore(t))
	phone := callerCtx("client-phone-prefs-1")
	desk := callerCtx("client-desk-prefs-1")

	initial, err := app.GetClientPreferences(phone)
	if err != nil {
		t.Fatalf("initial GetClientPreferences: %v", err)
	}
	if initial != "" {
		t.Fatalf("initial GetClientPreferences = %q, want empty", initial)
	}

	phonePayload := `{"fontSize":16,"paneDensity":"compact","lowPowerMode":true}`
	deskPayload := `{"fontSize":13,"paneDensity":"spacious","confirmDelete":false}`
	if err := app.SetClientPreferences(phone, phonePayload); err != nil {
		t.Fatalf("phone SetClientPreferences: %v", err)
	}
	if err := app.SetClientPreferences(desk, deskPayload); err != nil {
		t.Fatalf("desk SetClientPreferences: %v", err)
	}

	gotPhone, err := app.GetClientPreferences(phone)
	if err != nil {
		t.Fatalf("phone GetClientPreferences: %v", err)
	}
	if gotPhone != phonePayload {
		t.Fatalf("phone prefs = %q, want %q", gotPhone, phonePayload)
	}
	// GetUIState must exclude client:preferences so legacy appStorage hydration
	// never copies a frozen duplicate into the layout bucket.
	if err := app.store.SetUIState("client:client-phone-prefs-1", map[string]string{"paneLayout": `{"v":1}`}); err != nil {
		t.Fatalf("SetUIState(paneLayout): %v", err)
	}
	uiState, err := app.GetUIState(phone)
	if err != nil {
		t.Fatalf("phone GetUIState: %v", err)
	}
	if _, leaked := uiState[settings.ClientPreferencesUIStateKey]; leaked {
		t.Fatalf("GetUIState leaked %s: %v", settings.ClientPreferencesUIStateKey, uiState)
	}
	if uiState["paneLayout"] != `{"v":1}` {
		t.Fatalf("GetUIState lost paneLayout: %v", uiState)
	}
	gotDesk, err := app.GetClientPreferences(desk)
	if err != nil {
		t.Fatalf("desk GetClientPreferences: %v", err)
	}
	if gotDesk != deskPayload {
		t.Fatalf("desk prefs = %q, want %q", gotDesk, deskPayload)
	}

	// Paired device sessions use their device:<id> bucket, not a declared client id.
	app2 := withTierStore(t, identityApp(t))
	_, sess := pairDevice(t, app2, "Paired browser", "thumb-prefs-paired")
	pairedCtx := sessionCtx(sess.ID, "")
	if err := app2.SetClientPreferences(pairedCtx, `{"fontSize":18}`); err != nil {
		t.Fatalf("paired SetClientPreferences: %v", err)
	}
	gotPaired, err := app2.GetClientPreferences(pairedCtx)
	if err != nil {
		t.Fatalf("paired GetClientPreferences: %v", err)
	}
	if gotPaired != `{"fontSize":18}` {
		t.Fatalf("paired prefs = %q, want %q", gotPaired, `{"fontSize":18}`)
	}
}

func TestClientPreferencesValidationAndRevokedSession(t *testing.T) {
	t.Parallel()
	app := withTierStore(t, identityApp(t))
	caller := callerCtx("client-valid-prefs-1")

	for _, bad := range []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "whitespace", raw: "   "},
		{name: "invalid json", raw: "{broken"},
		{name: "array", raw: "[1,2]"},
		{name: "null", raw: "null"},
		{name: "string", raw: `"hello"`},
		{name: "oversized", raw: `{"k":"` + strings.Repeat("a", settings.MaxClientPreferencesBytes) + `"}`},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if err := app.SetClientPreferences(caller, bad.raw); err == nil {
				t.Fatalf("SetClientPreferences(%s) = nil, want error", bad.name)
			}
		})
	}

	// Revoked sessions are refused with ErrCodeAuthFailed.
	revokedCtx := callFrom("revoked-session", false)
	for name, fn := range map[string]func() error{
		"GetClientPreferences": func() error { _, err := app.GetClientPreferences(revokedCtx); return err },
		"SetClientPreferences": func() error { return app.SetClientPreferences(revokedCtx, `{"fontSize":15}`) },
	} {
		err := fn()
		frame, ok := transport.AuthzFrame(err)
		if !ok || frame.Code != transport.ErrCodeAuthFailed {
			t.Fatalf("%s on revoked session: err = %v, want %s", name, err, transport.ErrCodeAuthFailed)
		}
	}
}

// TestMigrateClientPreferencesFromV0022Fixture simulates upgrading a v0.0.22
// data directory whose settings.json and ui_state table hold the 18 retired
// device UI keys, the 5 retired user:default UI keys, plus dead
// recentWorkspaces / activityRunDefault. Boot migration must fold every bucket
// into its opaque client:preferences JSON blob, preserve real backend settings,
// drop the migrated typed rows, and stay idempotent on repeat boots.
func TestMigrateClientPreferencesFromV0022Fixture(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)
	configDir := t.TempDir()
	backendBucket := "client:backend-screen-0001"
	phoneBucket := "device:paired-phone-0001"
	preMigratedBucket := "client:already-migrated-0001"

	// Legacy settings.json (pre-tier fallback for the backend's own screen).
	legacySettingsJSON := `{
  "fontSize": 17,
  "sansFont": "hack-nerd",
  "monoFont": "system",
  "streamingEnabled": false,
  "confirmArchive": false,
  "notificationsEnabled": false
}`
	if err := os.WriteFile(filepath.Join(configDir, "settings.json"), []byte(legacySettingsJSON), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	// Legacy user:default rows: 5 retired UI prefs + 1 surviving Go setting.
	if err := app.store.SetUIState(settings.UserScope, map[string]string{
		"confirmArchive":       `false`,
		"confirmDelete":        `false`,
		"autoPinNewThreads":    `false`,
		"defaultThreadEnvMode": `"worktree"`,
		"projectSortMode":      `"manual"`,
		"backgroundGitFetch":   `false`,
	}); err != nil {
		t.Fatalf("seed user:default: %v", err)
	}

	// Legacy backend bucket: some device UI prefs + surviving notification pref + dead keys.
	if err := app.store.SetUIState(backendBucket, map[string]string{
		"fontSize":              `16`,
		"paneDensity":           `"compact"`,
		"activityRunWindowRows": `50`,
		"recentWorkspaces":      `["/tmp/old"]`,
		"activityRunDefault":    `"collapsed"`,
		"notifyQuietWhen":       `"never"`,
	}); err != nil {
		t.Fatalf("seed backend bucket: %v", err)
	}

	// Legacy paired phone bucket: its own UI prefs + surviving notification pref.
	if err := app.store.SetUIState(phoneBucket, map[string]string{
		"fontSize":               `14`,
		"lowPowerMode":           `true`,
		"usagePeriod":            `"week"`,
		"activityRunLiveDefault": `"collapsed"`,
		"notificationsEnabled":   `false`,
	}); err != nil {
		t.Fatalf("seed phone bucket: %v", err)
	}

	// Bucket that already has client:preferences must NOT be overwritten.
	existingBlob := `{"fontSize":20}`
	if err := app.store.SetUIState(preMigratedBucket, map[string]string{
		settings.ClientPreferencesUIStateKey: existingBlob,
		"fontSize":                           `11`,
	}); err != nil {
		t.Fatalf("seed pre-migrated bucket: %v", err)
	}

	if err := migrateClientPreferencesFromLegacy(configDir, app.store, backendBucket); err != nil {
		t.Fatalf("migrateClientPreferencesFromLegacy: %v", err)
	}

	// 1. Backend bucket folded user:default + bucket rows + settings.json fallback (bucket overrides settings.json).
	backendRows, err := app.store.GetUIState(backendBucket)
	if err != nil {
		t.Fatalf("read backend bucket: %v", err)
	}
	var backendPrefs map[string]any
	if err := json.Unmarshal([]byte(backendRows[settings.ClientPreferencesUIStateKey]), &backendPrefs); err != nil {
		t.Fatalf("unmarshal backend client:preferences (%q): %v", backendRows[settings.ClientPreferencesUIStateKey], err)
	}
	if backendPrefs["fontSize"] != float64(16) {
		t.Errorf("backend fontSize = %v, want 16 (bucket beats settings.json)", backendPrefs["fontSize"])
	}
	if backendPrefs["sansFont"] != "hack-nerd" || backendPrefs["monoFont"] != "system" {
		t.Errorf("backend fonts = (%v, %v), want (hack-nerd, system) from settings.json", backendPrefs["sansFont"], backendPrefs["monoFont"])
	}
	if backendPrefs["streamingEnabled"] != false {
		t.Errorf("backend streamingEnabled = %v, want false from settings.json", backendPrefs["streamingEnabled"])
	}
	if backendPrefs["paneDensity"] != "compact" || backendPrefs["activityRunWindowRows"] != float64(50) {
		t.Errorf("backend bucket prefs = %v", backendPrefs)
	}
	if backendPrefs["confirmArchive"] != false || backendPrefs["confirmDelete"] != false ||
		backendPrefs["autoPinNewThreads"] != false || backendPrefs["defaultThreadEnvMode"] != "worktree" ||
		backendPrefs["projectSortMode"] != "manual" {
		t.Errorf("backend missed retired user:default prefs: %v", backendPrefs)
	}
	// Surviving device setting stayed; migrated + dead rows were deleted.
	if backendRows["notifyQuietWhen"] != `"never"` {
		t.Errorf("backend notifyQuietWhen = %q, want surviving row", backendRows["notifyQuietWhen"])
	}
	for _, gone := range []string{"fontSize", "paneDensity", "activityRunWindowRows", "recentWorkspaces", "activityRunDefault"} {
		if _, exists := backendRows[gone]; exists {
			t.Errorf("backend stale key %q was not cleaned up", gone)
		}
	}

	// 2. Paired phone bucket folded user:default + its own rows (NOT backend's settings.json!).
	phoneRows, err := app.store.GetUIState(phoneBucket)
	if err != nil {
		t.Fatalf("read phone bucket: %v", err)
	}
	var phonePrefs map[string]any
	if err := json.Unmarshal([]byte(phoneRows[settings.ClientPreferencesUIStateKey]), &phonePrefs); err != nil {
		t.Fatalf("unmarshal phone client:preferences: %v", err)
	}
	if phonePrefs["fontSize"] != float64(14) || phonePrefs["lowPowerMode"] != true ||
		phonePrefs["usagePeriod"] != "week" || phonePrefs["activityRunLiveDefault"] != "collapsed" {
		t.Errorf("phone prefs = %v", phonePrefs)
	}
	if phonePrefs["confirmDelete"] != false || phonePrefs["projectSortMode"] != "manual" {
		t.Errorf("phone missed retired user:default prefs: %v", phonePrefs)
	}
	if _, leaked := phonePrefs["sansFont"]; leaked {
		t.Errorf("phone inherited backend settings.json sansFont: %v", phonePrefs)
	}
	if phoneRows["notificationsEnabled"] != `false` {
		t.Errorf("phone notificationsEnabled = %q, want surviving row", phoneRows["notificationsEnabled"])
	}

	// 3. Pre-migrated bucket kept its existing blob untouched and cleaned stale typed row.
	preRows, err := app.store.GetUIState(preMigratedBucket)
	if err != nil {
		t.Fatalf("read pre-migrated bucket: %v", err)
	}
	if preRows[settings.ClientPreferencesUIStateKey] != existingBlob {
		t.Errorf("pre-migrated blob = %q, want %q", preRows[settings.ClientPreferencesUIStateKey], existingBlob)
	}
	if _, exists := preRows["fontSize"]; exists {
		t.Errorf("pre-migrated stale fontSize was not cleaned up")
	}

	// 4. user:default kept surviving Go settings and removed the 5 retired UI keys.
	userRows, err := app.store.GetUIState(settings.UserScope)
	if err != nil {
		t.Fatalf("read user:default: %v", err)
	}
	if userRows["backgroundGitFetch"] != `false` {
		t.Errorf("user:default backgroundGitFetch = %q, want surviving row", userRows["backgroundGitFetch"])
	}
	for _, gone := range settings.LegacyClientPreferenceUserKeys {
		if _, exists := userRows[gone]; exists {
			t.Errorf("user:default stale key %q was not cleaned up", gone)
		}
	}

	// 5. Idempotency: running migration a second time leaves blobs unchanged
	// and succeeds without touching settings.json (even if settings.json is
	// replaced with unreadable bytes, proving the fast path skips it).
	if err := os.WriteFile(filepath.Join(configDir, "settings.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("overwrite settings.json: %v", err)
	}
	if err := migrateClientPreferencesFromLegacy(configDir, app.store, backendBucket); err != nil {
		t.Fatalf("second migration returned error despite already-migrated state: %v", err)
	}
	backendRows2, err := app.store.GetUIState(backendBucket)
	if err != nil {
		t.Fatalf("re-read backend bucket: %v", err)
	}
	if backendRows2[settings.ClientPreferencesUIStateKey] != backendRows[settings.ClientPreferencesUIStateKey] {
		t.Fatalf("second migration mutated backend blob")
	}

	// 6. Migration errors are surfaced (so app_startup.go reports them via bootPhaseFailed).
	badStore, err := store.New(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := badStore.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := migrateClientPreferencesFromLegacy(configDir, badStore, backendBucket); err == nil {
		t.Fatal("expected error from migration on closed store, got nil")
	}
}

// TestBootInitStoresMigratesV0022ClientPreferences exercises the real
// app.initStores boot path against a v0.0.22-shaped data directory (db +
// client-id.json + settings.json), proving the startup wiring in
// app_startup.go runs AttachTierStore and migrateClientPreferencesFromLegacy
// in order and surfaces the migrated preferences through GetClientPreferences.
func TestBootInitStoresMigratesV0022ClientPreferences(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	dbDir := filepath.Join(dataDir, "agent-overflow")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	clientID := EnsureClientIDIn(dbDir)
	if clientID == "" {
		t.Fatal("EnsureClientIDIn returned empty id")
	}
	if err := os.WriteFile(filepath.Join(dbDir, "settings.json"), []byte(`{
  "fontSize": 17,
  "sansFont": "hack-nerd",
  "monoFont": "system",
  "confirmDelete": false,
  "notificationsEnabled": false
}`), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	seedStore, err := store.New(filepath.Join(dbDir, databaseFileName))
	if err != nil {
		t.Fatalf("seed store.New: %v", err)
	}
	if err := seedStore.SetUIState(settings.UserScope, map[string]string{
		"projectSortMode": `"manual"`,
	}); err != nil {
		t.Fatalf("seed user:default: %v", err)
	}
	if err := seedStore.SetUIState("client:"+clientID, map[string]string{
		"paneDensity": `"spacious"`,
	}); err != nil {
		t.Fatalf("seed client bucket: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	app := NewApp()
	app.dataDirOverride = dataDir
	app.fileKeychainOverride = true
	_, st, err := app.initStores(context.Background())
	if err != nil {
		t.Fatalf("initStores: %v", err)
	}
	defer closeChecked(t, "store", st)
	if app.logger != nil {
		defer closeChecked(t, "logger", app.logger)
	}

	raw, err := app.GetClientPreferences(callerCtx(clientID))
	if err != nil {
		t.Fatalf("GetClientPreferences after boot: %v", err)
	}
	var prefs map[string]any
	if err := json.Unmarshal([]byte(raw), &prefs); err != nil {
		t.Fatalf("unmarshal booted client:preferences (%q): %v", raw, err)
	}
	if prefs["fontSize"] != float64(17) || prefs["sansFont"] != "hack-nerd" ||
		prefs["monoFont"] != "system" || prefs["paneDensity"] != "spacious" ||
		prefs["confirmDelete"] != false || prefs["projectSortMode"] != "manual" {
		t.Fatalf("booted client:preferences = %v, missing migrated v0.0.22 values", prefs)
	}
	// Surviving Go setting (notificationsEnabled: false) was seeded by AttachTierStore.
	gotSettings, err := app.GetSettings(callerCtx(clientID))
	if err != nil {
		t.Fatalf("GetSettings after boot: %v", err)
	}
	if gotSettings.NotificationsEnabled {
		t.Fatal("surviving TierDevice setting notificationsEnabled=false was lost on boot")
	}
}
