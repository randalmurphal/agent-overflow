package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
)

func TestGetReturnsDefaultsOnMissingFile(t *testing.T) {
	svc := NewService(t.TempDir())
	got := svc.Get()

	if got.TimestampFormat != "locale" {
		t.Errorf("TimestampFormat = %q, want %q", got.TimestampFormat, "locale")
	}
	if got.StreamingEnabled != true {
		t.Error("StreamingEnabled = false, want true")
	}
	if got.ClaudeEnabled != true {
		t.Error("ClaudeEnabled = false, want true")
	}
	if got.CodexEnabled != true {
		t.Error("CodexEnabled = false, want true")
	}
	if got.AutoPinNewThreads != true {
		t.Error("AutoPinNewThreads = false, want true")
	}
	if !got.BrowserEnabled || !got.BrowserPersistSiteData {
		t.Errorf("browser defaults = enabled:%v persistence:%v, want both true", got.BrowserEnabled, got.BrowserPersistSiteData)
	}
	if got.BrowserAllowOutsideWorkspace {
		t.Error("BrowserAllowOutsideWorkspace = true, want false")
	}
	if got.DefaultThreadEnvMode != "local" {
		t.Errorf("DefaultThreadEnvMode = %q, want %q", got.DefaultThreadEnvMode, "local")
	}
	if got.WorktreeBranchPrefix != "ao-" {
		t.Errorf("WorktreeBranchPrefix = %q, want %q", got.WorktreeBranchPrefix, "ao-")
	}
	if got.RecentWorkspaces != nil {
		t.Errorf("RecentWorkspaces = %v, want nil", got.RecentWorkspaces)
	}
	if got.ObservabilityTracingEnabled {
		t.Error("ObservabilityTracingEnabled = true, want false by default")
	}
	if got.ObservabilityEventLogEnabled {
		t.Error("ObservabilityEventLogEnabled = true, want false by default")
	}
	if got.ObservabilityOtlpEndpoint != "" {
		t.Errorf("ObservabilityOtlpEndpoint = %q, want empty by default", got.ObservabilityOtlpEndpoint)
	}
	if got.ProjectSortMode != "lastActivity" {
		t.Errorf("ProjectSortMode = %q, want %q", got.ProjectSortMode, "lastActivity")
	}
	if got.Retention.Days != 30 {
		t.Errorf("Retention.Days default = %d, want 30", got.Retention.Days)
	}
	if got.FontSize != 13 {
		t.Errorf("FontSize default = %d, want 13", got.FontSize)
	}
	if got.GitLabSelfHostedHosts != nil {
		t.Errorf("GitLabSelfHostedHosts default = %v, want nil", got.GitLabSelfHostedHosts)
	}
	if got.ActivityRunDefault != "collapsed" {
		t.Errorf("ActivityRunDefault default = %q, want %q", got.ActivityRunDefault, "collapsed")
	}
	if got.ActivityRunWindowRows != 30 {
		t.Errorf("ActivityRunWindowRows default = %d, want 30", got.ActivityRunWindowRows)
	}
}

func TestMalformedJSONPreservesOriginalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	rawCorrupt := []byte("{this is broken")
	if err := os.WriteFile(path, rawCorrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	got := NewService(dir).Get()
	if got.TimestampFormat != "locale" {
		t.Errorf("TimestampFormat = %q, want %q", got.TimestampFormat, "locale")
	}
	if got.StreamingEnabled != true {
		t.Error("StreamingEnabled = false, want true")
	}
	if got.ConfirmDelete != true {
		t.Error("ConfirmDelete = false, want true")
	}

	// The original settings.json must be moved aside, not silently
	// dropped. Find a sibling matching settings.json.corrupt-* and
	// confirm it carries the bytes we wrote.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var preservedPath string
	for _, ent := range entries {
		name := ent.Name()
		if name == "settings.json" || ent.IsDir() {
			continue
		}
		if len(name) > len("settings.json.corrupt-") && name[:len("settings.json.corrupt-")] == "settings.json.corrupt-" {
			preservedPath = filepath.Join(dir, name)
			break
		}
	}
	if preservedPath == "" {
		t.Fatalf("expected a settings.json.corrupt-* file in %s; got %d entries", dir, len(entries))
	}
	preserved, err := os.ReadFile(preservedPath)
	if err != nil {
		t.Fatalf("read preserved corrupt file: %v", err)
	}
	if string(preserved) != string(rawCorrupt) {
		t.Errorf("preserved corrupt file = %q, want %q", preserved, rawCorrupt)
	}
	// settings.json itself should now be absent (we moved it aside)
	// until the next writeSparse re-creates it.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("settings.json still present after corruption-aside; expected ENOENT, got %v", err)
	}
}

func TestUpdatePersistsAndSparseSerializes(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{"timestampFormat": "24-hour"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.TimestampFormat != "24-hour" {
		t.Errorf("TimestampFormat = %q, want %q", updated.TimestampFormat, "24-hour")
	}
	// All other fields should still be defaults.
	if updated.StreamingEnabled != true {
		t.Error("StreamingEnabled = false, want true")
	}
	if updated.ConfirmArchive != true {
		t.Error("ConfirmArchive = false, want true")
	}
	if updated.ClaudeBinaryPath != "claude" {
		t.Errorf("ClaudeBinaryPath = %q, want %q", updated.ClaudeBinaryPath, "claude")
	}

	// Read the file directly to verify sparse serialization.
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}

	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}

	// "timestampFormat" is the user-set value; "$schemaVersion" is stamped on
	// every write so a future loader can branch on a missing/older
	// version. Two entries total — anything else means a sparse-write
	// regression that's writing default-valued fields.
	if len(fileMap) != 2 {
		t.Errorf("file contains %d keys, want 2 (theme + $schemaVersion); contents: %s", len(fileMap), string(data))
	}
	if fileMap["timestampFormat"] != "24-hour" {
		t.Errorf("file timestampFormat = %v, want %q", fileMap["timestampFormat"], "24-hour")
	}
	// SchemaVersion stamped at write time. The literal value matches
	// CurrentSchemaVersion; if the version bumps we update both.
	if got, _ := fileMap["$schemaVersion"].(float64); int(got) != CurrentSchemaVersion {
		t.Errorf("file $schemaVersion = %v, want %d", fileMap["$schemaVersion"], CurrentSchemaVersion)
	}

	// A fresh service reads the same state back from the file.
	got := NewService(dir).Get()
	if got.TimestampFormat != "24-hour" {
		t.Errorf("re-read TimestampFormat = %q, want %q", got.TimestampFormat, "24-hour")
	}
	if got.StreamingEnabled != true {
		t.Error("re-read StreamingEnabled = false, want true")
	}
}

// TestNetworkSettingsBindAllRoundTripAndSparseDefault confirms the
// The LAN-bind toggle persists through SetNetwork, the one write path
// for the "network" key: the file omits the key when it equals the
// default, and a fresh service reload yields the same in-memory value.
// Update refuses the key outright — network exposure rides the
// step-up-annotated SetNetworkSettings RPC, and a generic patch must
// not carry the same change past that requirement.
func TestNetworkSettingsBindAllRoundTripAndSparseDefault(t *testing.T) {
	remotetest.Require(t)
	dir := t.TempDir()
	svc := NewService(dir)

	if _, err := svc.Update(map[string]any{"network": map[string]any{"bindAll": true}}); err == nil {
		t.Fatal("Update accepted the network key, want refusal")
	}
	if svc.Get().Network.BindAll {
		t.Fatal("refused Update still flipped Network.BindAll")
	}

	updated, err := svc.SetNetwork(NetworkSettings{BindAll: true})
	if err != nil {
		t.Fatalf("SetNetwork(bindAll=true) error = %v", err)
	}
	if !updated.Network.BindAll {
		t.Fatal("Network.BindAll = false, want true")
	}

	reloaded := NewService(dir).Get()
	if !reloaded.Network.BindAll {
		t.Fatal("reloaded Network.BindAll = false, want true")
	}

	// Toggle back to default; file must omit the network key entirely
	// since the zero-valued struct equals DefaultSettings.Network.
	updated, err = svc.SetNetwork(NetworkSettings{BindAll: false})
	if err != nil {
		t.Fatalf("SetNetwork(bindAll=false) error = %v", err)
	}
	if updated.Network.BindAll {
		t.Fatal("Network.BindAll = true, want false")
	}

	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}
	if _, ok := fileMap["network"]; ok {
		t.Fatalf("settings file = %s, want network omitted when default", string(data))
	}
}

// TestWindowGeometryRoundTripAndSparseDefault confirms the desktop window
// placement persists like every other nested setting: Update writes the
// patch, a fresh service reload yields the same placement, and the file omits
// the key once it equals the (never-saved) default again.
func TestWindowGeometryRoundTripAndSparseDefault(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{"window": map[string]any{
		"x": 120, "y": 80, "width": 1100, "height": 720, "maximized": true, "valid": true,
	}})
	if err != nil {
		t.Fatalf("Update(window) error = %v", err)
	}
	if updated.Window.X != 120 || updated.Window.Width != 1100 || !updated.Window.Maximized || !updated.Window.Valid {
		t.Fatalf("Window = %+v, want x=120 w=1100 maximized valid", updated.Window)
	}

	reloaded := NewService(dir).Get()
	if reloaded.Window.X != 120 || reloaded.Window.Height != 720 || !reloaded.Window.Valid {
		t.Fatalf("reloaded Window = %+v, want persisted placement", reloaded.Window)
	}

	// Reset to the zero (never-saved) placement; the file must omit the
	// window key entirely since it now equals DefaultSettings.Window.
	if _, err := svc.Update(map[string]any{"window": map[string]any{}}); err != nil {
		t.Fatalf("Update(window reset) error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}
	if _, ok := fileMap["window"]; ok {
		t.Fatalf("settings file = %s, want window omitted when default", string(data))
	}
}

// A bool toggle persists like every other setting, whichever way its default
// points: the non-default value survives a reload and lands in the file, and
// the default disappears from the file again. A default-true bool written the
// naive way (omitempty, or a sparse diff against the zero value) silently
// re-enables itself on the next load.
func TestBoolTogglesRoundTripAndSparseDefault(t *testing.T) {
	for _, tc := range []struct {
		key string
		def bool
	}{
		{key: "collapseDiffPreviews", def: true},
		{key: "lowPowerMode", def: false},
		{key: "backgroundGitFetch", def: true},
	} {
		t.Run(tc.key, func(t *testing.T) {
			dir := t.TempDir()
			svc := NewService(dir)
			expect := func(label string, got Settings, want bool) {
				t.Helper()
				if value, err := rowValue(got, tc.key); err != nil || value != strconv.FormatBool(want) {
					t.Fatalf("%s %s = %q, %v; want %v", label, tc.key, value, err, want)
				}
			}
			readFile := func() map[string]any {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
				if err != nil {
					t.Fatalf("ReadFile() error = %v", err)
				}
				var fileMap map[string]any
				if err := json.Unmarshal(data, &fileMap); err != nil {
					t.Fatalf("unmarshal settings file: %v", err)
				}
				return fileMap
			}

			expect("fresh", svc.Get(), tc.def)
			for _, want := range []bool{!tc.def, tc.def} {
				updated, err := svc.Update(map[string]any{tc.key: want})
				if err != nil {
					t.Fatalf("Update(%s=%v) error = %v", tc.key, want, err)
				}
				expect("updated", updated, want)
				expect("reloaded", NewService(dir).Get(), want)
				got, persisted := readFile()[tc.key]
				if want == tc.def && persisted {
					t.Fatalf("settings file carries %s=%v, want it omitted at the default", tc.key, got)
				}
				if want != tc.def && got != want {
					t.Fatalf("settings file %s = %v, want %v persisted", tc.key, got, want)
				}
			}
		})
	}
}

// ClaudeTUIEnabled is the one enable flag whose default is FALSE (see the
// field comment). This pins the inversion from both ends: a settings file
// written before the field existed must load as hidden, and an explicit
// enable must survive a reload rather than being sparsed away.
func TestClaudeTUIEnabledDefaultsOffAndRoundTrips(t *testing.T) {
	dir := t.TempDir()

	// A file that predates the field — every existing user's file — must
	// leave claude-tui hidden.
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"claudeEnabled":true,"codexEnabled":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewService(dir)
	if svc.Get().ClaudeTUIEnabled {
		t.Fatal("ClaudeTUIEnabled = true for a file without the key, want false")
	}
	if !DefaultSettings.ClaudeEnabled || !DefaultSettings.CodexEnabled {
		t.Fatal("ClaudeEnabled/CodexEnabled defaults changed; the claude-tui inversion comment assumes they stay true")
	}
	if DefaultSettings.ClaudeTUIEnabled {
		t.Fatal("DefaultSettings.ClaudeTUIEnabled = true, want false (2026-08-18 user decision)")
	}

	updated, err := svc.Update(map[string]any{"claudeTuiEnabled": true})
	if err != nil {
		t.Fatalf("Update(claudeTuiEnabled=true) error = %v", err)
	}
	if !updated.ClaudeTUIEnabled {
		t.Fatal("ClaudeTUIEnabled = false after enabling, want true")
	}

	// The enable is the non-default value, so writeSparse must persist it.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}
	if fileMap["claudeTuiEnabled"] != true {
		t.Fatalf("settings file = %s, want claudeTuiEnabled:true persisted", string(data))
	}
	if !NewService(dir).Get().ClaudeTUIEnabled {
		t.Fatal("reloaded ClaudeTUIEnabled = false, want true")
	}

	if _, err := svc.Update(map[string]any{"claudeTuiEnabled": false}); err != nil {
		t.Fatalf("Update(claudeTuiEnabled=false) error = %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	fileMap = nil
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}
	if _, ok := fileMap["claudeTuiEnabled"]; ok {
		t.Fatalf("settings file = %s, want claudeTuiEnabled omitted when back at its default", string(data))
	}
	if NewService(dir).Get().ClaudeTUIEnabled {
		t.Fatal("reloaded ClaudeTUIEnabled = true after disabling, want false")
	}
}

func TestGetReloadsWhenFileChangesOnDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	svc := NewService(dir)

	if got := svc.Get(); got.TimestampFormat != "locale" {
		t.Fatalf("initial TimestampFormat = %q, want %q", got.TimestampFormat, "locale")
	}

	data := []byte("{\n  \"timestampFormat\": \"24-hour\"\n}\n")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatalf("Chtimes() error = %v", err)
	}

	got := svc.Get()
	if got.TimestampFormat != "24-hour" {
		t.Fatalf("TimestampFormat after external edit = %q, want %q", got.TimestampFormat, "24-hour")
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	var wg sync.WaitGroup
	const readers = 20
	const writers = 10

	// Spin up readers.
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				got := svc.Get()
				// Just verify no panic and we get a valid timestamp format.
				if got.TimestampFormat == "" {
					t.Error("Get returned empty timestamp format")
				}
			}
		}()
	}

	// Spin up writers.
	formats := []string{"24-hour", "12-hour", "locale"}
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 20 {
				format := formats[(i+j)%len(formats)]
				_, err := svc.Update(map[string]any{"timestampFormat": format})
				if err != nil {
					t.Errorf("Update failed: %v", err)
				}
			}
		}()
	}

	wg.Wait()

	// Final read should return a valid settings object.
	final := svc.Get()
	if final.TimestampFormat == "" {
		t.Error("final Get returned empty timestamp format")
	}
}

func TestAddRecentWorkspaceDeduplicatesAndCaps(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	// Add 12 workspaces.
	for i := range 12 {
		svc.AddRecentWorkspace(filepath.Join("/projects", string(rune('a'+i))))
	}

	got := svc.Get()
	if len(got.RecentWorkspaces) != 10 {
		t.Fatalf("RecentWorkspaces length = %d, want 10", len(got.RecentWorkspaces))
	}

	// Most recent should be the last added (index 11 -> 'l').
	if got.RecentWorkspaces[0] != filepath.Join("/projects", "l") {
		t.Errorf("first workspace = %q, want %q", got.RecentWorkspaces[0], filepath.Join("/projects", "l"))
	}

	// Oldest surviving should be index 2 -> 'c' (a and b were evicted).
	if got.RecentWorkspaces[9] != filepath.Join("/projects", "c") {
		t.Errorf("last workspace = %q, want %q", got.RecentWorkspaces[9], filepath.Join("/projects", "c"))
	}

	// Add a duplicate that's already in the list (e.g., 'f' at index 6 from original).
	svc.AddRecentWorkspace(filepath.Join("/projects", "f"))
	got = svc.Get()

	if len(got.RecentWorkspaces) != 10 {
		t.Fatalf("after dedup, RecentWorkspaces length = %d, want 10", len(got.RecentWorkspaces))
	}
	if got.RecentWorkspaces[0] != filepath.Join("/projects", "f") {
		t.Errorf("after dedup, first = %q, want %q", got.RecentWorkspaces[0], filepath.Join("/projects", "f"))
	}

	// Verify no duplicates.
	seen := make(map[string]bool)
	for _, ws := range got.RecentWorkspaces {
		if seen[ws] {
			t.Errorf("duplicate workspace: %q", ws)
		}
		seen[ws] = true
	}
}

func TestPathAccessor(t *testing.T) {
	dir := "/some/config/dir"
	svc := NewService(dir)
	want := filepath.Join(dir, "settings.json")
	if svc.Path() != want {
		t.Errorf("Path() = %q, want %q", svc.Path(), want)
	}
}

func TestBlankBinaryPathsSerializeAsDefaults(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{
		"claudeBinaryPath": "   ",
		"codexBinaryPath":  "",
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if updated.ClaudeBinaryPath != DefaultSettings.ClaudeBinaryPath {
		t.Fatalf("ClaudeBinaryPath = %q, want %q", updated.ClaudeBinaryPath, DefaultSettings.ClaudeBinaryPath)
	}
	if updated.CodexBinaryPath != DefaultSettings.CodexBinaryPath {
		t.Fatalf("CodexBinaryPath = %q, want %q", updated.CodexBinaryPath, DefaultSettings.CodexBinaryPath)
	}

	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}

	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}
	// SchemaVersion is the only key that should land — every user-set
	// value validated to the default and was sparse-omitted, but the
	// version stamp goes on every write.
	if len(fileMap) != 1 {
		t.Fatalf("settings file = %s, want only $schemaVersion", string(data))
	}
	if got, _ := fileMap["$schemaVersion"].(float64); int(got) != CurrentSchemaVersion {
		t.Fatalf("settings file = %s, want $schemaVersion = %d", string(data), CurrentSchemaVersion)
	}
}

func TestRetiredChatDefaultSettingsAreDropped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	raw := []byte(`{
  "defaultProvider": "codex",
  "defaultModelClaude": "claude-sonnet-4-6",
  "defaultModelCodex": "gpt-5.4",
  "defaultRuntimeMode": "approval-required",
  "modelContextWindows": {"claude-sonnet-4-6": 200000},
  "theme": "light",
  "unknownFutureSetting": {"keep": true}
}`)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{"timestampFormat": "24-hour"})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if updated.TimestampFormat != "24-hour" {
		t.Fatalf("TimestampFormat = %q, want 24-hour", updated.TimestampFormat)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal settings file: %v", err)
	}
	for _, key := range []string{
		"defaultProvider",
		"defaultModelClaude",
		"defaultModelCodex",
		"defaultRuntimeMode",
		"modelContextWindows",
		// "theme" moved to <configDir>/themes/appearance.json. It is
		// consumed once on the boot path and dropped here, which is exactly
		// why initThemeDirectory has to run before any Update — and why a
		// boot that could not seed keeps the value in process memory
		// (theme.Service.bootPending).
		"theme",
	} {
		if _, ok := fileMap[key]; ok {
			t.Fatalf("retired key %q survived in settings file: %s", key, string(data))
		}
	}
	if _, ok := fileMap["unknownFutureSetting"]; !ok {
		t.Fatalf("unknown future setting was dropped: %s", string(data))
	}
}

func TestObservabilitySettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{
		"observabilityTracingEnabled":  true,
		"observabilityOtlpEndpoint":    "  localhost:4317  ",
		"observabilityEventLogEnabled": true,
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if !updated.ObservabilityTracingEnabled {
		t.Error("ObservabilityTracingEnabled = false, want true")
	}
	if !updated.ObservabilityEventLogEnabled {
		t.Error("ObservabilityEventLogEnabled = false, want true")
	}
	if updated.ObservabilityOtlpEndpoint != "localhost:4317" {
		t.Errorf("ObservabilityOtlpEndpoint = %q, want %q (trimmed)", updated.ObservabilityOtlpEndpoint, "localhost:4317")
	}

	// Reload from disk to ensure persistence survives service restart.
	svc2 := NewService(dir)
	reloaded := svc2.Get()
	if !reloaded.ObservabilityTracingEnabled {
		t.Error("After reload: tracing enabled should persist")
	}
	if reloaded.ObservabilityOtlpEndpoint != "localhost:4317" {
		t.Errorf("After reload: endpoint = %q, want %q", reloaded.ObservabilityOtlpEndpoint, "localhost:4317")
	}
	if !reloaded.ObservabilityEventLogEnabled {
		t.Error("After reload: event log enabled should persist")
	}
}

// TestUpdatePreservesUnknownFields ensures that fields the Settings struct
// doesn't know about (forward-compat or downgrade scenarios) survive an
// Update call. Without unknown-field preservation, the round-trip through
// json.Marshal(Settings) drops anything not mapped to a struct field.
func TestUpdatePreservesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")

	// Seed the file with known + unknown fields of varied types.
	initial := map[string]any{
		"timestampFormat":   "locale",
		"futureFlag":        true,
		"futureString":      "hello",
		"futureNumber":      42,
		"futureObject":      map[string]any{"nested": "value", "count": 7},
		"futureArray":       []any{"a", "b", "c"},
		"futureNullLiteral": nil,
	}
	raw, err := json.MarshalIndent(initial, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService(dir)
	// Updating an unrelated known field must not drop the unknowns.
	if _, err := svc.Update(map[string]any{"timestampFormat": "24-hour"}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var fileMap map[string]any
	if err := json.Unmarshal(after, &fileMap); err != nil {
		t.Fatalf("unmarshal after update: %v", err)
	}

	// Known field should reflect the update.
	if fileMap["timestampFormat"] != "24-hour" {
		t.Errorf("theme = %v, want %q", fileMap["timestampFormat"], "24-hour")
	}

	// All unknowns must round-trip.
	if v, ok := fileMap["futureFlag"].(bool); !ok || v != true {
		t.Errorf("futureFlag = %v (%T), want true", fileMap["futureFlag"], fileMap["futureFlag"])
	}
	if v, ok := fileMap["futureString"].(string); !ok || v != "hello" {
		t.Errorf("futureString = %v, want %q", fileMap["futureString"], "hello")
	}
	// JSON decoded numbers land as float64 in a map[string]any.
	if v, ok := fileMap["futureNumber"].(float64); !ok || v != 42 {
		t.Errorf("futureNumber = %v, want 42", fileMap["futureNumber"])
	}
	obj, ok := fileMap["futureObject"].(map[string]any)
	if !ok {
		t.Fatalf("futureObject = %v (%T), want map", fileMap["futureObject"], fileMap["futureObject"])
	}
	if obj["nested"] != "value" {
		t.Errorf("futureObject.nested = %v, want %q", obj["nested"], "value")
	}
	if obj["count"] != float64(7) {
		t.Errorf("futureObject.count = %v, want 7", obj["count"])
	}
	arr, ok := fileMap["futureArray"].([]any)
	if !ok || len(arr) != 3 {
		t.Fatalf("futureArray = %v (%T)", fileMap["futureArray"], fileMap["futureArray"])
	}
	if arr[0] != "a" || arr[1] != "b" || arr[2] != "c" {
		t.Errorf("futureArray = %v, want [a b c]", arr)
	}
	// Null must be present as a key; it survives as nil in map[string]any.
	if _, present := fileMap["futureNullLiteral"]; !present {
		t.Errorf("futureNullLiteral key missing")
	}
}

// TestAddRecentWorkspacePreservesUnknownFields guards the other writer on
// the service. Adding a workspace path must not drop unknowns either, since
// it goes through writeSparse.
func TestAddRecentWorkspacePreservesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")

	initial := map[string]any{
		"futureFlag": true,
	}
	raw, err := json.MarshalIndent(initial, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService(dir)
	svc.AddRecentWorkspace("/tmp/workspace")

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(after, &fileMap); err != nil {
		t.Fatalf("unmarshal after add: %v", err)
	}
	if v, ok := fileMap["futureFlag"].(bool); !ok || v != true {
		t.Errorf("futureFlag = %v (%T), want true", fileMap["futureFlag"], fileMap["futureFlag"])
	}
}

func TestObservabilityOtlpEndpointBlankSerializesAsDefault(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{
		"observabilityOtlpEndpoint": "   ",
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	// Whitespace trims to empty, which matches the default, so the field
	// should not appear in the sparse file.
	if updated.ObservabilityOtlpEndpoint != "" {
		t.Errorf("trimmed endpoint = %q, want empty", updated.ObservabilityOtlpEndpoint)
	}

	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, present := fileMap["observabilityOtlpEndpoint"]; present {
		t.Errorf("file contains observabilityOtlpEndpoint when it should be sparse-omitted: %s", string(data))
	}
}

// TestLoad_AcceptsAnySchemaVersion documents the compat guarantee
// in both directions. A file from an older build that pre-dates schema
// versioning, and one from a future build (higher schema version), both load
// with whatever fields the current struct knows about rather than refusing
// or resetting the file. captureUnknownFields preserves any future keys for
// a re-write.
func TestLoad_AcceptsAnySchemaVersion(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{name: "unversioned", raw: `{"timestampFormat":"24-hour"}`},
		{name: "forward version", raw: `{"$schemaVersion":99,"timestampFormat":"24-hour"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := NewService(dir).Get(); got.TimestampFormat != "24-hour" {
				t.Fatalf("TimestampFormat = %q, want 24-hour (loader rejected %s file?)", got.TimestampFormat, tc.name)
			}
		})
	}
}

func TestProjectSortModeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{
		"projectSortMode": "manual",
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if updated.ProjectSortMode != "manual" {
		t.Errorf("ProjectSortMode = %q, want %q", updated.ProjectSortMode, "manual")
	}

	reloaded := NewService(dir).Get()
	if reloaded.ProjectSortMode != "manual" {
		t.Errorf("reloaded ProjectSortMode = %q, want %q", reloaded.ProjectSortMode, "manual")
	}

	// Resetting to default should sparse-omit the key.
	updated, err = svc.Update(map[string]any{
		"projectSortMode": "lastActivity",
	})
	if err != nil {
		t.Fatalf("Update(reset) error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := fileMap["projectSortMode"]; ok {
		t.Errorf("file still contains projectSortMode when default; contents: %s", string(data))
	}
}

func TestProjectSortModeValidation(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	_, err := svc.Update(map[string]any{"projectSortMode": "bogus"})
	if err == nil {
		t.Fatal("expected error for invalid projectSortMode, got nil")
	}

	for _, mode := range []string{"lastActivity", "createdAt", "manual"} {
		_, err := svc.Update(map[string]any{"projectSortMode": mode})
		if err != nil {
			t.Errorf("Update(projectSortMode=%q) error = %v", mode, err)
		}
	}
}

// TestUsagePeriodRoundTripAndValidation — the usage period persists in
// Go settings (not webview localStorage: the transport binds an
// ephemeral port, so the webview origin — and its localStorage —
// changes every launch). Round-trip, reject-invalid, and sanitize-on-
// load must all hold or the selection silently resets to the default.
func TestUsagePeriodRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	if got := svc.Get().UsagePeriod; got != "month" {
		t.Fatalf("default UsagePeriod = %q, want month", got)
	}

	for _, period := range []string{"day", "week", "all", "month"} {
		if _, err := svc.Update(map[string]any{"usagePeriod": period}); err != nil {
			t.Errorf("Update(usagePeriod=%q) error = %v", period, err)
		}
	}
	if _, err := svc.Update(map[string]any{"usagePeriod": "week"}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if reloaded := NewService(dir).Get().UsagePeriod; reloaded != "week" {
		t.Errorf("reloaded UsagePeriod = %q, want week", reloaded)
	}

	if _, err := svc.Update(map[string]any{"usagePeriod": "30d"}); err == nil {
		t.Fatal("expected error for invalid usagePeriod (legacy rolling value), got nil")
	}

	// Load path: dirty JSON sanitizes back to the default.
	raw := `{"usagePeriod":"bogus"}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if loaded := NewService(dir).Get().UsagePeriod; loaded != "month" {
		t.Errorf("sanitized UsagePeriod = %q, want month", loaded)
	}
}

func TestHiddenModelsRoundTripAndSanitization(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	// Write path: dedup, trim, drop empty; both provider lists persist.
	updated, err := svc.Update(map[string]any{
		"claudeHiddenModels": []any{"", " claude-opus-4-5 ", "claude-opus-4-5", "claude-haiku-4-5"},
		"codexHiddenModels":  []any{"gpt-5.2"},
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if len(updated.ClaudeHiddenModels) != 2 ||
		updated.ClaudeHiddenModels[0] != "claude-opus-4-5" ||
		updated.ClaudeHiddenModels[1] != "claude-haiku-4-5" {
		t.Errorf("write-path sanitize: ClaudeHiddenModels = %v, want [claude-opus-4-5 claude-haiku-4-5]", updated.ClaudeHiddenModels)
	}
	if len(updated.CodexHiddenModels) != 1 || updated.CodexHiddenModels[0] != "gpt-5.2" {
		t.Errorf("CodexHiddenModels = %v, want [gpt-5.2]", updated.CodexHiddenModels)
	}

	reloaded := NewService(dir).Get()
	if len(reloaded.ClaudeHiddenModels) != 2 || len(reloaded.CodexHiddenModels) != 1 {
		t.Errorf("reloaded hidden models = %v / %v, want 2 / 1 entries",
			reloaded.ClaudeHiddenModels, reloaded.CodexHiddenModels)
	}

	// Load path: dirty JSON sanitizes on Get().
	raw := `{"claudeHiddenModels":["","  claude-opus-4-5  ","claude-opus-4-5"]}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	loaded := NewService(dir).Get()
	if len(loaded.ClaudeHiddenModels) != 1 || loaded.ClaudeHiddenModels[0] != "claude-opus-4-5" {
		t.Errorf("load-path sanitize: ClaudeHiddenModels = %v, want [claude-opus-4-5]", loaded.ClaudeHiddenModels)
	}

	// Emptying the lists sparse-omits the keys.
	if _, err := svc.Update(map[string]any{
		"claudeHiddenModels": []any{},
		"codexHiddenModels":  []any{},
	}); err != nil {
		t.Fatalf("Update(reset) error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := fileMap["claudeHiddenModels"]; ok {
		t.Errorf("file still contains claudeHiddenModels when empty; contents: %s", string(data))
	}
	if _, ok := fileMap["codexHiddenModels"]; ok {
		t.Errorf("file still contains codexHiddenModels when empty; contents: %s", string(data))
	}
}

func TestHiddenModelsRejectsOversizedList(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	oversized := make([]any, MaxHiddenModels+1)
	for i := range oversized {
		oversized[i] = "model-" + strconv.Itoa(i)
	}
	// The write path must reject rather than silently truncate — only
	// the load path caps quietly (a mangled file shouldn't brick Get).
	_, err := svc.Update(map[string]any{"claudeHiddenModels": oversized})
	if err == nil {
		t.Fatal("expected error for oversized claudeHiddenModels, got nil")
	}
	if !strings.Contains(err.Error(), "claudeHiddenModels") {
		t.Fatalf("error = %v, want mention of claudeHiddenModels", err)
	}
	if got := NewService(dir).Get().ClaudeHiddenModels; got != nil {
		t.Fatalf("ClaudeHiddenModels = %v, want nil after rejected update", got)
	}
}

func TestHiddenModelsForProvider(t *testing.T) {
	s := Settings{
		ClaudeHiddenModels: []string{"claude-opus-4-5"},
		CodexHiddenModels:  []string{"gpt-5.2"},
	}
	// claude-tui shares the claude list — one binary, one catalog.
	for _, providerName := range []string{"claude", "claude-tui"} {
		got := s.HiddenModelsForProvider(providerName)
		if len(got) != 1 || got[0] != "claude-opus-4-5" {
			t.Errorf("HiddenModelsForProvider(%q) = %v, want [claude-opus-4-5]", providerName, got)
		}
	}
	if got := s.HiddenModelsForProvider("codex"); len(got) != 1 || got[0] != "gpt-5.2" {
		t.Errorf("HiddenModelsForProvider(codex) = %v, want [gpt-5.2]", got)
	}
	if got := s.HiddenModelsForProvider("unknown"); got != nil {
		t.Errorf("HiddenModelsForProvider(unknown) = %v, want nil", got)
	}
}

// Experimental flags default off for every install that never opted in: a file
// without the keys reads false, and opting in and back out survives a reload.
// Before AttachTierStore the user tier is file-backed, as it is here.
func TestExperimentalFlagsDefaultOffAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"claudeEnabled":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewService(dir)
	got := svc.Get()
	if got.AssistantsEnabled {
		t.Fatal("AssistantsEnabled = true for a file without the key, want false")
	}
	if got.IssueTrackersEnabled {
		t.Fatal("IssueTrackersEnabled = true for a file without the key, want false")
	}
	for _, key := range []string{"assistantsEnabled", "issueTrackersEnabled"} {
		if tier, ok := TierForKey(key); !ok || tier != TierUser {
			t.Fatalf("%s tier = (%q, %v), want (user, true)", key, tier, ok)
		}
	}
	if _, err := svc.Update(map[string]any{"assistantsEnabled": true, "issueTrackersEnabled": true}); err != nil {
		t.Fatalf("Update(experimental=true) error = %v", err)
	}
	reloaded := NewService(dir).Get()
	if !reloaded.AssistantsEnabled || !reloaded.IssueTrackersEnabled {
		t.Fatalf("reloaded experimental flags = (%v, %v), want (true, true)", reloaded.AssistantsEnabled, reloaded.IssueTrackersEnabled)
	}
	if _, err := svc.Update(map[string]any{"assistantsEnabled": false, "issueTrackersEnabled": false}); err != nil {
		t.Fatalf("Update(experimental=false) error = %v", err)
	}
	reloaded = NewService(dir).Get()
	if reloaded.AssistantsEnabled || reloaded.IssueTrackersEnabled {
		t.Fatalf("reloaded experimental flags after turning off = (%v, %v), want (false, false)", reloaded.AssistantsEnabled, reloaded.IssueTrackersEnabled)
	}
}
