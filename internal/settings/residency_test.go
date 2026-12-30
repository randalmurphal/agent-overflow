package settings

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// fakeTierStore is the ui_state table, minus SQLite. This package stays
// dependency-free, so it cannot take internal/store even in a test.
type fakeTierStore struct {
	scopes   map[string]map[string]string
	readErr  error
	writeErr error
}

func newFakeTierStore() *fakeTierStore {
	return &fakeTierStore{scopes: map[string]map[string]string{}}
}

func (f *fakeTierStore) GetUIState(scope string) (map[string]string, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return maps.Clone(f.scopes[scope]), nil
}

func (f *fakeTierStore) SetUIState(scope string, entries map[string]string) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	if f.scopes[scope] == nil {
		f.scopes[scope] = map[string]string{}
	}
	maps.Copy(f.scopes[scope], entries)
	return nil
}

const testBackendBucket = "client:backend-screen"

// tieredService is a Service with residency wired: a settings.json in a temp
// dir, a fake ui_state behind it, and the backend machine's own bucket.
func tieredService(t *testing.T) (*Service, *fakeTierStore) {
	t.Helper()
	svc := NewService(t.TempDir())
	store := newFakeTierStore()
	svc.AttachTierStore(store, testBackendBucket)
	return svc, store
}

func fileObject(t *testing.T, svc *Service) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(svc.Path())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read settings file: %v", err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatalf("parse settings file: %v", err)
	}
	return object
}

// One patch, three destinations. The point of the whole wave: settings.json
// keeps only what configures this machine, the person's preferences land in
// the reserved user scope, and the screen's land in that screen's bucket.
func TestUpdateRoutesEachTierToItsOwnStorage(t *testing.T) {
	svc, store := tieredService(t)

	if _, err := svc.For("client:phone").Update(map[string]any{
		"retention":            map[string]any{"days": 7}, // host
		"backgroundGitFetch":   false,                     // user
		"notificationsEnabled": false,                     // device
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	file := fileObject(t, svc)
	if _, ok := file["retention"]; !ok {
		t.Fatalf("settings.json is missing the host key: %v", slices.Sorted(maps.Keys(file)))
	}
	for _, key := range []string{"backgroundGitFetch", "notificationsEnabled"} {
		if _, ok := file[key]; ok {
			t.Errorf("settings.json still holds the %s key", key)
		}
	}
	if got := store.scopes[UserScope]["backgroundGitFetch"]; got != "false" {
		t.Errorf("%s[backgroundGitFetch] = %q, want false", UserScope, got)
	}
	if got := store.scopes["client:phone"]["notificationsEnabled"]; got != "false" {
		t.Errorf("client:phone[notificationsEnabled] = %q, want false", got)
	}
	if _, leaked := store.scopes[testBackendBucket]["notificationsEnabled"]; leaked {
		t.Error("the phone's notificationsEnabled landed in the backend's own bucket")
	}
}

// The device tier is resolved per caller. Two screens, one backend, two
// notification modes: and one shared answer for everything else.
func TestDeviceTierResolvesPerCaller(t *testing.T) {
	svc, _ := tieredService(t)

	if _, err := svc.For("client:phone").Update(map[string]any{"notifyQuietWhen": NotifyQuietNever}); err != nil {
		t.Fatalf("phone Update: %v", err)
	}
	if _, err := svc.For("client:desk").Update(map[string]any{"notifyQuietWhen": NotifyQuietWhenThreadVisible, "backgroundGitFetch": false}); err != nil {
		t.Fatalf("desk Update: %v", err)
	}

	if got := svc.For("client:phone").Get().NotifyQuietWhen; got != NotifyQuietNever {
		t.Errorf("phone NotifyQuietWhen = %q, want %q", got, NotifyQuietNever)
	}
	if got := svc.For("client:desk").Get().NotifyQuietWhen; got != NotifyQuietWhenThreadVisible {
		t.Errorf("desk NotifyQuietWhen = %q, want %q", got, NotifyQuietWhenThreadVisible)
	}
	// A caller with no device of its own reads the default, because it has no
	// screen whose preference it could be asking for.
	if got := svc.Get().NotifyQuietWhen; got != DefaultSettings.NotifyQuietWhen {
		t.Errorf("bucket-less NotifyQuietWhen = %q, want the default %q", got, DefaultSettings.NotifyQuietWhen)
	}
	// The user tier is shared: one write, both callers see it.
	for _, bucket := range []string{"client:phone", "client:desk"} {
		if svc.For(bucket).Get().BackgroundGitFetch {
			t.Errorf("%s still sees backgroundGitFetch on", bucket)
		}
	}
}

// Validation is about the VALUE, not about where it is stored: every
// validator runs on the merged struct before any destination is chosen, so a
// device-tier key is refused exactly as a host-tier one is.
func TestValidatorsRunForEveryDestination(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		patch map[string]any
		scope string
		key   string
	}{
		{"device", map[string]any{"notifyQuietWhen": "bogus"}, "client:phone", "notifyQuietWhen"},
		{"user", map[string]any{"commitMessageStyle": "bogus"}, UserScope, "commitMessageStyle"},
		{"host", map[string]any{"retention": map[string]any{"days": -1}}, "", "retention"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			svc, store := tieredService(t)
			if _, err := svc.For("client:phone").Update(testCase.patch); err == nil {
				t.Fatalf("Update(%v) succeeded", testCase.patch)
			}
			if testCase.scope != "" {
				if _, written := store.scopes[testCase.scope][testCase.key]; written {
					t.Errorf("a refused value still reached %s", testCase.scope)
				}
			}
			if _, written := fileObject(t, svc)[testCase.key]; written {
				t.Errorf("a refused value still reached settings.json")
			}
		})
	}
}

// A file written before the residency split seeds the new scopes on attach:
// user values into the reserved scope, device values onto the BACKEND
// machine's own screen. Other devices start from the defaults.
func TestSeedingMovesFileValuesIntoTheirScopes(t *testing.T) {
	dir := t.TempDir()
	writeSettingsFile(t, dir, `{
		"retention": {"days": 7},
		"backgroundGitFetch": false,
		"notificationsEnabled": false,
		"notifyQuietWhen": "never"
	}`)

	svc := NewService(dir)
	store := newFakeTierStore()
	svc.AttachTierStore(store, testBackendBucket)

	if got := store.scopes[UserScope]["backgroundGitFetch"]; got != "false" {
		t.Errorf("%s[backgroundGitFetch] = %q, want false", UserScope, got)
	}
	if got := store.scopes[testBackendBucket]["notificationsEnabled"]; got != "false" {
		t.Errorf("%s[notificationsEnabled] = %q, want false", testBackendBucket, got)
	}
	if _, seeded := store.scopes[UserScope]["retention"]; seeded {
		t.Error("a host key was seeded into the user scope")
	}
	// The values are live through the ordinary read paths.
	if got := svc.Get().BackgroundGitFetch; got {
		t.Error("the seeded user value is not visible through Get")
	}
	if got := svc.For(testBackendBucket).Get().NotifyQuietWhen; got != NotifyQuietNever {
		t.Errorf("seeded NotifyQuietWhen = %q, want %q", got, NotifyQuietNever)
	}
	// A device that never paired starts from the defaults, not from this
	// machine's screen.
	if got := svc.For("client:phone").Get().NotificationsEnabled; got != DefaultSettings.NotificationsEnabled {
		t.Errorf("a fresh device's NotificationsEnabled = %v, want the default %v", got, DefaultSettings.NotificationsEnabled)
	}
}

// Seeding never overwrites. A row that exists is a key already migrated, and
// re-seeding one would resurrect the stale file value over whatever the user
// has since chosen: which is also what makes a second boot a no-op.
func TestSeedingNeverOverwritesAnExistingRow(t *testing.T) {
	dir := t.TempDir()
	writeSettingsFile(t, dir, `{"backgroundGitFetch": false, "notifyQuietWhen": "never"}`)

	store := newFakeTierStore()
	if err := store.SetUIState(UserScope, map[string]string{"backgroundGitFetch": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetUIState(testBackendBucket, map[string]string{"notifyQuietWhen": `"threadVisible"`}); err != nil {
		t.Fatal(err)
	}

	svc := NewService(dir)
	svc.AttachTierStore(store, testBackendBucket)

	if got := store.scopes[UserScope]["backgroundGitFetch"]; got != "true" {
		t.Errorf("%s[backgroundGitFetch] = %q, want the existing true", UserScope, got)
	}
	if got := store.scopes[testBackendBucket]["notifyQuietWhen"]; got != `"threadVisible"` {
		t.Errorf("%s[notifyQuietWhen] = %q, want the existing \"threadVisible\"", testBackendBucket, got)
	}
}

// A file value at its default is not seeded: there is nothing to carry over,
// and a row holding the default would pin a key the user never touched.
func TestSeedingSkipsValuesThatOnlyRestateADefault(t *testing.T) {
	dir := t.TempDir()
	writeSettingsFile(t, dir, fmt.Sprintf(`{"notifyQuietWhen": %q}`, DefaultSettings.NotifyQuietWhen))

	store := newFakeTierStore()
	NewService(dir).AttachTierStore(store, testBackendBucket)

	if _, seeded := store.scopes[testBackendBucket]["notifyQuietWhen"]; seeded {
		t.Errorf("a default-valued key was seeded: %v", store.scopes[testBackendBucket])
	}
}

// The moved keys leave settings.json on the next write that moves a host key.
// Until then they are inert: loadFromFile ignores a key that no longer lives
// there, so a stale copy can never outrank the row.
func TestMovedKeysLeaveTheFileOnTheNextHostWrite(t *testing.T) {
	dir := t.TempDir()
	writeSettingsFile(t, dir, `{"notifyQuietWhen": "never", "backgroundGitFetch": false}`)

	svc := NewService(dir)
	store := newFakeTierStore()
	svc.AttachTierStore(store, testBackendBucket)

	// Change the row out from under the stale file value.
	if _, err := svc.For(testBackendBucket).Update(map[string]any{"notifyQuietWhen": NotifyQuietWhenThreadVisible}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := svc.For(testBackendBucket).Get().NotifyQuietWhen; got != NotifyQuietWhenThreadVisible {
		t.Fatalf("NotifyQuietWhen = %q, want the row's %q rather than the file's never", got, NotifyQuietWhenThreadVisible)
	}

	if _, err := svc.Update(map[string]any{"retention": map[string]any{"days": 7}}); err != nil {
		t.Fatalf("host Update: %v", err)
	}
	file := fileObject(t, svc)
	for _, key := range []string{"notifyQuietWhen", "backgroundGitFetch"} {
		if _, ok := file[key]; ok {
			t.Errorf("settings.json still holds the moved key %s", key)
		}
	}
	if _, ok := file["retention"]; !ok {
		t.Error("settings.json lost the host key it was written for")
	}
}

// A device-tier save must not fsync settings.json. The file is untouched
// unless a key that still lives in it moved.
func TestADeviceOnlyWriteLeavesTheFileAlone(t *testing.T) {
	svc, _ := tieredService(t)
	if _, err := svc.Update(map[string]any{"retention": map[string]any{"days": 7}}); err != nil {
		t.Fatalf("host Update: %v", err)
	}
	before, err := os.Stat(svc.Path())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.For("client:phone").Update(map[string]any{"notificationsEnabled": false}); err != nil {
		t.Fatalf("device Update: %v", err)
	}
	after, err := os.Stat(svc.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() {
		t.Error("a device-tier write rewrote settings.json")
	}
}

// A write with no caller behind it still lands somewhere: the backend
// machine's own screen, rather than being dropped.
func TestABucketLessDeviceWriteLandsOnTheBackendScreen(t *testing.T) {
	svc, store := tieredService(t)
	if _, err := svc.Update(map[string]any{"notificationsEnabled": false}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if got := store.scopes[testBackendBucket]["notificationsEnabled"]; got != "false" {
		t.Errorf("%s[notificationsEnabled] = %q", testBackendBucket, got)
	}
}

// BackendScreen is the backend machine's own screen, not "the device tier,
// globally": the host-side notification sender presents on that screen, so
// it must read the preferences set THERE and no other device's.
func TestBackendScreenReadsTheBackendMachinesOwnBucket(t *testing.T) {
	svc, _ := tieredService(t)

	if _, err := svc.For(testBackendBucket).Update(map[string]any{
		"notifyFinished": false,
	}); err != nil {
		t.Fatalf("backend Update: %v", err)
	}
	if _, err := svc.For("client:phone").Update(map[string]any{
		"notifyNeedsYou": false,
	}); err != nil {
		t.Fatalf("phone Update: %v", err)
	}

	backend := svc.BackendScreen().Get()
	if backend.NotifyFinished {
		t.Error("BackendScreen ignored the preference set on the backend's own screen")
	}
	if !backend.NotifyNeedsYou {
		t.Error("BackendScreen adopted another device's preference")
	}
	// And the phone keeps its own answer, unaffected by the backend's.
	phone := svc.For("client:phone").Get()
	if !phone.NotifyFinished || phone.NotifyNeedsYou {
		t.Errorf("phone view = %+v, want only its own toggle off", phone)
	}
}

func TestLegacySevenKindMutesPreserveUntilCategorySaved(t *testing.T) {
	// Partial legacy mutes inside a multi-kind category must NOT silently drop
	// higher-priority alerts (e.g. muting app updates must not mute errors;
	// muting workflow attention must not mute tool approvals).
	partialCases := []struct {
		name      string
		legacyKey string
		stillOn   func(Settings) bool
	}{
		{"only workflow muted keeps needs-you on", "notifyWorkflowAttention", func(s Settings) bool { return s.NotifyNeedsYou }},
		{"only attention muted keeps needs-you on", "notifyThreadAttention", func(s Settings) bool { return s.NotifyNeedsYou }},
		{"only app-update muted keeps problems on", "notifyAppUpdate", func(s Settings) bool { return s.NotifyProblems }},
		{"only signed-out muted keeps problems on", "notifyProviderSignedOut", func(s Settings) bool { return s.NotifyProblems }},
	}
	for _, tc := range partialCases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store := tieredService(t)
			bucket := "device:partial-" + tc.legacyKey
			if err := store.SetUIState(bucket, map[string]string{tc.legacyKey: "false"}); err != nil {
				t.Fatalf("seed legacy ui_state: %v", err)
			}
			got := svc.For(bucket).Get()
			if !tc.stillOn(got) {
				t.Fatalf("partial legacy mute %q silently muted category: %+v", tc.legacyKey, got)
			}
		})
	}

	// Muting every legacy kind in a category preserves the mute until the user
	// writes under the new category key.
	fullCases := []struct {
		name       string
		legacyKeys []string
		checkOff   func(Settings) bool
		newKey     string
	}{
		{
			"finished",
			[]string{"notifyTurnComplete"},
			func(s Settings) bool { return !s.NotifyFinished },
			"notifyFinished",
		},
		{
			"needs-you",
			[]string{"notifyApprovalNeeded", "notifyThreadAttention", "notifyWorkflowAttention"},
			func(s Settings) bool { return !s.NotifyNeedsYou },
			"notifyNeedsYou",
		},
		{
			"problems",
			[]string{"notifyError", "notifyProviderSignedOut", "notifyAppUpdate"},
			func(s Settings) bool { return !s.NotifyProblems },
			"notifyProblems",
		},
	}
	for _, tc := range fullCases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store := tieredService(t)
			bucket := "device:legacy-" + tc.name
			rows := make(map[string]string, len(tc.legacyKeys))
			for _, k := range tc.legacyKeys {
				rows[k] = "false"
			}
			if err := store.SetUIState(bucket, rows); err != nil {
				t.Fatalf("seed legacy ui_state: %v", err)
			}
			got := svc.For(bucket).Get()
			if !tc.checkOff(got) {
				t.Fatalf("full legacy mute %q not preserved: %+v", tc.name, got)
			}
			if _, err := svc.For(bucket).Update(map[string]any{tc.newKey: true}); err != nil {
				t.Fatalf("update %s: %v", tc.newKey, err)
			}
			after := svc.For(bucket).Get()
			if tc.checkOff(after) {
				t.Fatalf("new key %s did not override legacy mute %q: %+v", tc.newKey, tc.name, after)
			}
		})
	}
}

// A service with no backend bucket (one built before AttachTierStore, which
// main.go and main_desktop.go both do) answers defaults rather than failing.
func TestBackendScreenWithoutAStoreAnswersDefaults(t *testing.T) {
	svc := NewService(t.TempDir())
	if got := svc.BackendScreen().Get(); !got.NotificationsEnabled || !got.NotifyProblems {
		t.Fatalf("store-less BackendScreen = %+v, want the defaults", got)
	}
}

// Every notification preference except the hidden-thread opt-in defaults ON.
// Notifications were unconditional before these keys existed, so a default of
// off would be a silent behaviour change for every existing install.
func TestNotificationPreferencesDefaultOnExceptTheHiddenThreadOptIn(t *testing.T) {
	for key, on := range map[string]bool{
		"notificationsEnabled": DefaultSettings.NotificationsEnabled,
		"notifyNeedsYou":       DefaultSettings.NotifyNeedsYou,
		"notifyFinished":       DefaultSettings.NotifyFinished,
		"notifyProblems":       DefaultSettings.NotifyProblems,
	} {
		if !on {
			t.Errorf("%s defaults off", key)
		}
		tier, ok := TierForKey(key)
		if !ok || tier != TierDevice {
			t.Errorf("%s is tier %q (known=%t), want %q: a notification interrupts a SCREEN",
				key, tier, ok, TierDevice)
		}
	}
	// The attended-screen picker defaults to "quiet while this window is
	// focused": a toast on the window being typed in says nothing new. Same
	// tier, same reason: it describes a screen.
	if DefaultSettings.NotifyQuietWhen != NotifyQuietWhenFocused {
		t.Errorf("notifyQuietWhen defaults to %q, want %q", DefaultSettings.NotifyQuietWhen, NotifyQuietWhenFocused)
	}
	if tier, ok := TierForKey("notifyQuietWhen"); !ok || tier != TierDevice {
		t.Errorf("notifyQuietWhen is tier %q (known=%t), want %q", tier, ok, TierDevice)
	}
	// The one OPT-IN: threads the sidebar does not list stay silent until a
	// screen asks to hear about them. Same tier, same reason. Absent from
	// DefaultSettings so the sparse host file never has to spell out "off".
	if DefaultSettings.NotifyHiddenThreads {
		t.Error("notifyHiddenThreads defaults on; a thread nobody can click in the sidebar is opt-in")
	}
	if tier, ok := TierForKey("notifyHiddenThreads"); !ok || tier != TierDevice {
		t.Errorf("notifyHiddenThreads is tier %q (known=%t), want %q", tier, ok, TierDevice)
	}
}

// A store-less Service is the pre-phase-4 one: main.go and main_desktop.go
// build one before the database exists, and every tier stays in the file.
func TestAStoreLessServiceKeepsEveryTierInTheFile(t *testing.T) {
	svc := NewService(t.TempDir())
	if _, err := svc.Update(map[string]any{"notificationsEnabled": false, "backgroundGitFetch": false}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	file := fileObject(t, svc)
	for _, key := range []string{"notificationsEnabled", "backgroundGitFetch"} {
		if _, ok := file[key]; !ok {
			t.Errorf("settings.json is missing %s", key)
		}
	}
	if got := svc.Get().NotificationsEnabled; got {
		t.Errorf("NotificationsEnabled = %v, want false", got)
	}
}

// One unreadable row costs that row, never the rest of the bucket.
func TestAnUnreadableRowDoesNotCostTheWholeBucket(t *testing.T) {
	svc, store := tieredService(t)
	if err := store.SetUIState("client:phone", map[string]string{
		"notificationsEnabled": `"not a bool"`,
		"notifyQuietWhen":      `"never"`,
	}); err != nil {
		t.Fatal(err)
	}
	got := svc.For("client:phone").Get()
	if got.NotifyQuietWhen != NotifyQuietNever {
		t.Errorf("NotifyQuietWhen = %q, want %q", got.NotifyQuietWhen, NotifyQuietNever)
	}
	if got.NotificationsEnabled != DefaultSettings.NotificationsEnabled {
		t.Errorf("NotificationsEnabled = %v, want the default %v", got.NotificationsEnabled, DefaultSettings.NotificationsEnabled)
	}
}

// A bucket that cannot be read renders on defaults rather than failing the
// read that asked.
func TestAnUnreadableBucketFallsBackToDefaults(t *testing.T) {
	svc, store := tieredService(t)
	store.readErr = fmt.Errorf("ui_state is unavailable")
	if got := svc.For("client:phone").Get().NotifyQuietWhen; got != DefaultSettings.NotifyQuietWhen {
		t.Errorf("NotifyQuietWhen = %q, want the default %q", got, DefaultSettings.NotifyQuietWhen)
	}
}

func writeSettingsFile(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A wipe that reaches ui_state around this service (the harness reset) must
// not leave the cached user tier standing.
func TestInvalidateTierCacheRereadsTheUserTier(t *testing.T) {
	svc, store := tieredService(t)
	if _, err := svc.Update(map[string]any{"backgroundGitFetch": false}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// A wipe the service never heard about.
	delete(store.scopes[UserScope], "backgroundGitFetch")
	if svc.Get().BackgroundGitFetch {
		t.Fatal("the cache was not holding the user value to begin with")
	}
	svc.InvalidateTierCache()
	if !svc.Get().BackgroundGitFetch {
		t.Fatal("the user tier did not reload after its row was dropped")
	}
}

// commitStyleLeftTheDevice is a synthetic retiered-keys table for a move of
// commitMessageStyle from the device tier to the user tier, where it lives.
var commitStyleLeftTheDevice = map[string]Tier{"commitMessageStyle": TierDevice}

// A key that CHANGED tier is a key whose value is sitting in the wrong home.
// Without the promotion the read below answers the default, which the user
// reads as the app having forgotten what they chose.
func TestARetieredKeyIsPromotedOutOfTheScreenThatWroteIt(t *testing.T) {
	svc, store := tieredService(t)
	const screen = "client:the-screen-that-wrote-it"
	if err := store.SetUIState(screen, map[string]string{"commitMessageStyle": `"repo"`}); err != nil {
		t.Fatalf("seed the old device row: %v", err)
	}

	svc.promoteKeys(screen, commitStyleLeftTheDevice)
	got := svc.For(screen).Get()
	if got.CommitMessageStyle != "repo" {
		t.Fatalf("CommitMessageStyle = %q, want the value the screen still held", got.CommitMessageStyle)
	}
	if value := store.scopes[UserScope]["commitMessageStyle"]; value != `"repo"` {
		t.Fatalf("user scope row = %q, want the promoted value", value)
	}
	// The old row is left where it is: applyRows filters by tier, so it is
	// inert, and deleting it would lose the value on a downgrade.
	if value := store.scopes[screen]["commitMessageStyle"]; value != `"repo"` {
		t.Fatalf("old device row = %q, want it left alone", value)
	}
}

// Promotion is a one-shot for a value nobody has restated. A choice made
// AFTER the move outranks one made before it.
func TestPromotingARetieredKeyNeverOverwritesItsNewHome(t *testing.T) {
	svc, store := tieredService(t)
	const screen = "client:stale-screen"
	if err := store.SetUIState(screen, map[string]string{"commitMessageStyle": `"repo"`}); err != nil {
		t.Fatalf("seed the old device row: %v", err)
	}
	if err := store.SetUIState(UserScope, map[string]string{"commitMessageStyle": `"custom"`}); err != nil {
		t.Fatalf("seed the user row: %v", err)
	}

	svc.promoteKeys(screen, commitStyleLeftTheDevice)
	got := svc.For(screen).Get()
	if got.CommitMessageStyle != "custom" {
		t.Fatalf("CommitMessageStyle = %q, want the value already in its new home", got.CommitMessageStyle)
	}
	if value := store.scopes[UserScope]["commitMessageStyle"]; value != `"custom"` {
		t.Fatalf("user scope row = %q, want it untouched", value)
	}
}

// The point of the move: once promoted, the value follows the person to a
// screen that never wrote it, which is exactly what the device tier could
// not do.
func TestAPromotedKeyReachesEveryOtherScreen(t *testing.T) {
	svc, store := tieredService(t)
	const first = "client:first-screen"
	if err := store.SetUIState(first, map[string]string{"commitMessageStyle": `"repo"`}); err != nil {
		t.Fatalf("seed the old device row: %v", err)
	}
	svc.promoteKeys(first, commitStyleLeftTheDevice)
	if got := svc.For(first).Get(); got.CommitMessageStyle != "repo" {
		t.Fatalf("first screen read %q", got.CommitMessageStyle)
	}

	if got := svc.For("device:a-phone").Get(); got.CommitMessageStyle != "repo" {
		t.Fatalf("second screen read %q, want the promoted value", got.CommitMessageStyle)
	}
}

// A store read that fails must not fabricate a promotion, and must not fail
// the read that asked. Same posture as overlayScope and seedTiers.
func TestAnUnreadableBucketPromotesNothing(t *testing.T) {
	svc, store := tieredService(t)
	store.readErr = fmt.Errorf("bucket unreadable")

	svc.promoteKeys("client:unreadable", commitStyleLeftTheDevice)
	got := svc.For("client:unreadable").Get()
	if got.CommitMessageStyle != DefaultSettings.CommitMessageStyle {
		t.Fatalf("CommitMessageStyle = %q, want the default", got.CommitMessageStyle)
	}
	if _, ok := store.scopes[UserScope]["commitMessageStyle"]; ok {
		t.Fatal("an unreadable bucket wrote a user row anyway")
	}
}

// The table cannot outlive what it describes. A row naming a key that never
// moved (or that moved back) is a store read every process pays for nothing,
// and a row for an unclassified key would promote into no home at all.
func TestEveryRetieredKeyActuallyLeftTheTierItNames(t *testing.T) {
	for key, was := range retieredKeys {
		now, ok := TierForKey(key)
		if !ok {
			t.Errorf("retiered key %q is not classified in tierByKey", key)
			continue
		}
		if now == was {
			t.Errorf("retiered key %q still names tier %s; delete the row", key, was)
		}
		if scopeForTier(was, testBackendBucket) == "" {
			t.Errorf("retiered key %q came from tier %s, which has no ui_state scope to read", key, was)
		}
		if scopeForTier(now, testBackendBucket) == "" {
			t.Errorf("retiered key %q moved to tier %s, which has no ui_state scope to write", key, now)
		}
	}
}

// settings.json is absent for the whole life of an install whose owner has
// only ever changed preferences: mutate does not rewrite the file for a
// write that moved nothing resident in it. The user tier lives in the store,
// so an unreadable file must say nothing about it.
func TestTheUserTierIsReadWithNoSettingsFile(t *testing.T) {
	svc, store := tieredService(t)
	if _, err := os.Stat(svc.Path()); !os.IsNotExist(err) {
		t.Fatalf("fixture wrote a settings file: %v", err)
	}
	if err := store.SetUIState(UserScope, map[string]string{"backgroundGitFetch": `false`}); err != nil {
		t.Fatalf("seed the user row: %v", err)
	}

	if got := svc.Get(); got.BackgroundGitFetch {
		t.Fatal("BackgroundGitFetch = true; the user tier was ignored because the file is absent")
	}
}

// Same argument one exit over: a file preserved as corrupt is a file this
// process could not read, which is not a statement about the store.
func TestTheUserTierSurvivesACorruptSettingsFile(t *testing.T) {
	svc, store := tieredService(t)
	if err := os.WriteFile(svc.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write a corrupt settings file: %v", err)
	}
	if err := store.SetUIState(UserScope, map[string]string{"backgroundGitFetch": `false`}); err != nil {
		t.Fatalf("seed the user row: %v", err)
	}

	if got := svc.Get(); got.BackgroundGitFetch {
		t.Fatal("BackgroundGitFetch = true; the user tier was dropped with the corrupt file")
	}
}
