package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateRejectsInvalidEnumeratedValues(t *testing.T) {
	svc := NewService(t.TempDir())

	testCases := []struct {
		name  string
		patch map[string]any
	}{
		{
			name:  "timestampFormat",
			patch: map[string]any{"timestampFormat": "iso8601"},
		},
		{
			name:  "textGenerationProvider",
			patch: map[string]any{"textGenerationProvider": "anthropic"},
		},
		{
			name:  "activityRunLiveDefault",
			patch: map[string]any{"activityRunLiveDefault": "windowed"},
		},
		{
			name:  "textGenerationReasoningEffort",
			patch: map[string]any{"textGenerationReasoningEffort": "turbo"},
		},
		{
			name:  "defaultThreadEnvMode",
			patch: map[string]any{"defaultThreadEnvMode": "remote"},
		},
		{
			name:  "paneDensity",
			patch: map[string]any{"paneDensity": "wide"},
		},
		{
			name:  "composerMeterStyle",
			patch: map[string]any{"composerMeterStyle": "gauges"},
		},
		{
			name:  "composerMeterLabel",
			patch: map[string]any{"composerMeterLabel": "emoji"},
		},
		{
			name:  "worktreeBranchPrefixSlash",
			patch: map[string]any{"worktreeBranchPrefix": "ao/"},
		},
		{
			name:  "worktreeBranchPrefixEmpty",
			patch: map[string]any{"worktreeBranchPrefix": "   "},
		},
		{
			name:  "worktreeBranchPrefixDot",
			patch: map[string]any{"worktreeBranchPrefix": ".ao-"},
		},
		{
			name:  "sansFont",
			patch: map[string]any{"sansFont": "comicsans"},
		},
		{
			name:  "monoFont",
			patch: map[string]any{"monoFont": "wingdings"},
		},
		{
			name:  "fontSizeTooLow",
			patch: map[string]any{"fontSize": 5},
		},
		{
			name:  "fontSizeTooHigh",
			patch: map[string]any{"fontSize": MaxFontSize + 5},
		},
		{
			name:  "fontSizeJustBelowMin",
			patch: map[string]any{"fontSize": MinFontSize - 1},
		},
		{
			name:  "fontSizeJustAboveMax",
			patch: map[string]any{"fontSize": MaxFontSize + 1},
		},
		{
			name:  "retentionNegative",
			patch: map[string]any{"retention": map[string]any{"days": -5}},
		},
		{
			// Above MaxRetentionDays so the Duration math downstream stays
			// well-defined regardless of user input.
			name:  "retentionOverflowingDays",
			patch: map[string]any{"retention": map[string]any{"days": MaxRetentionDays + 1}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Update(tc.patch); err == nil {
				t.Fatalf("Update(%v) error = nil, want validation failure", tc.patch)
			}
		})
	}
}

func TestGetSanitizesInvalidLoadedValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	data := []byte(`{
  "timestampFormat": "iso8601",
  "sansFont": "comicsans",
  "monoFont": "wingdings",
  "claudeBinaryPath": " /custom/claude ",
  "codexBinaryPath": "   ",
  "defaultThreadEnvMode": "remote",
  "paneDensity": "wide",
  "composerMeterStyle": "gauges",
  "composerMeterLabel": "emoji",
  "worktreeBranchPrefix": "bad/prefix",
  "fontSize": 99,
  "recentWorkspaces": ["", " /tmp/one ", "/tmp/one", "/tmp/two"]
}
`)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	got := NewService(dir).Get()

	if got.TimestampFormat != DefaultSettings.TimestampFormat {
		t.Fatalf("TimestampFormat = %q, want %q", got.TimestampFormat, DefaultSettings.TimestampFormat)
	}
	if got.SansFont != DefaultSettings.SansFont {
		t.Fatalf("SansFont = %q, want %q", got.SansFont, DefaultSettings.SansFont)
	}
	if got.MonoFont != DefaultSettings.MonoFont {
		t.Fatalf("MonoFont = %q, want %q", got.MonoFont, DefaultSettings.MonoFont)
	}
	if got.ClaudeBinaryPath != "/custom/claude" {
		t.Fatalf("ClaudeBinaryPath = %q, want /custom/claude", got.ClaudeBinaryPath)
	}
	if got.CodexBinaryPath != DefaultSettings.CodexBinaryPath {
		t.Fatalf("CodexBinaryPath = %q, want %q", got.CodexBinaryPath, DefaultSettings.CodexBinaryPath)
	}
	if got.DefaultThreadEnvMode != DefaultSettings.DefaultThreadEnvMode {
		t.Fatalf("DefaultThreadEnvMode = %q, want %q", got.DefaultThreadEnvMode, DefaultSettings.DefaultThreadEnvMode)
	}
	if got.PaneDensity != DefaultSettings.PaneDensity {
		t.Fatalf("PaneDensity = %q, want %q", got.PaneDensity, DefaultSettings.PaneDensity)
	}
	if got.ComposerMeterStyle != DefaultSettings.ComposerMeterStyle {
		t.Fatalf("ComposerMeterStyle = %q, want %q", got.ComposerMeterStyle, DefaultSettings.ComposerMeterStyle)
	}
	if got.ComposerMeterLabel != DefaultSettings.ComposerMeterLabel {
		t.Fatalf("ComposerMeterLabel = %q, want %q", got.ComposerMeterLabel, DefaultSettings.ComposerMeterLabel)
	}
	if got.WorktreeBranchPrefix != DefaultSettings.WorktreeBranchPrefix {
		t.Fatalf("WorktreeBranchPrefix = %q, want %q", got.WorktreeBranchPrefix, DefaultSettings.WorktreeBranchPrefix)
	}
	if got.FontSize != DefaultSettings.FontSize {
		t.Fatalf("FontSize = %d, want %d", got.FontSize, DefaultSettings.FontSize)
	}
	if len(got.RecentWorkspaces) != 2 {
		t.Fatalf("len(RecentWorkspaces) = %d, want 2", len(got.RecentWorkspaces))
	}
	if got.RecentWorkspaces[0] != "/tmp/one" || got.RecentWorkspaces[1] != "/tmp/two" {
		t.Fatalf("RecentWorkspaces = %v, want [/tmp/one /tmp/two]", got.RecentWorkspaces)
	}
}

func TestUpdateNormalizesRecentWorkspaces(t *testing.T) {
	svc := NewService(t.TempDir())

	updated, err := svc.Update(map[string]any{
		"recentWorkspaces": []string{
			"",
			" /tmp/one ",
			"/tmp/one",
			"/tmp/two",
			"/tmp/three",
			"/tmp/four",
			"/tmp/five",
			"/tmp/six",
			"/tmp/seven",
			"/tmp/eight",
			"/tmp/nine",
			"/tmp/ten",
			"/tmp/eleven",
		},
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	if len(updated.RecentWorkspaces) != 10 {
		t.Fatalf("len(RecentWorkspaces) = %d, want 10", len(updated.RecentWorkspaces))
	}
	if updated.RecentWorkspaces[0] != "/tmp/one" {
		t.Fatalf("RecentWorkspaces[0] = %q, want /tmp/one", updated.RecentWorkspaces[0])
	}
	if updated.RecentWorkspaces[9] != "/tmp/ten" {
		t.Fatalf("RecentWorkspaces[9] = %q, want /tmp/ten", updated.RecentWorkspaces[9])
	}
}

func TestAddRecentWorkspaceIgnoresEmptyPaths(t *testing.T) {
	svc := NewService(t.TempDir())

	svc.AddRecentWorkspace("")
	svc.AddRecentWorkspace("   ")

	if got := svc.Get(); len(got.RecentWorkspaces) != 0 {
		t.Fatalf("RecentWorkspaces = %v, want empty list", got.RecentWorkspaces)
	}
}

func TestTextGenerationDefaultsAndRoundTrip(t *testing.T) {
	svc := NewService(t.TempDir())
	got := svc.Get()
	if got.TextGenerationProvider != "codex" {
		t.Fatalf("TextGenerationProvider default = %q, want codex", got.TextGenerationProvider)
	}
	if got.TextGenerationModel != "" {
		t.Fatalf("TextGenerationModel default = %q, want empty", got.TextGenerationModel)
	}
	if got.TextGenerationReasoningEffort != "low" {
		t.Fatalf("TextGenerationReasoningEffort default = %q, want low", got.TextGenerationReasoningEffort)
	}

	updated, err := svc.Update(map[string]any{
		"textGenerationProvider":        "claude",
		"textGenerationModel":           "  claude-haiku-4-5  ",
		"textGenerationReasoningEffort": "medium",
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.TextGenerationProvider != "claude" {
		t.Errorf("provider round-trip: got %q", updated.TextGenerationProvider)
	}
	if updated.TextGenerationModel != "claude-haiku-4-5" {
		t.Errorf("model trim: got %q", updated.TextGenerationModel)
	}
	if updated.TextGenerationReasoningEffort != "medium" {
		t.Errorf("effort round-trip: got %q", updated.TextGenerationReasoningEffort)
	}
}

func TestCommitMessageStyleDefaultsAndRoundTrip(t *testing.T) {
	svc := NewService(t.TempDir())
	got := svc.Get()
	if got.CommitMessageStyle != "conventional" {
		t.Fatalf("CommitMessageStyle default = %q, want conventional", got.CommitMessageStyle)
	}
	if got.CommitMessageStyleCustom != "" {
		t.Fatalf("CommitMessageStyleCustom default = %q, want empty", got.CommitMessageStyleCustom)
	}

	updated, err := svc.Update(map[string]any{
		"commitMessageStyle":       "custom",
		"commitMessageStyleCustom": "  Always use emoji prefixes.  ",
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.CommitMessageStyle != "custom" {
		t.Errorf("style round-trip: got %q", updated.CommitMessageStyle)
	}
	if updated.CommitMessageStyleCustom != "Always use emoji prefixes." {
		t.Errorf("custom trim: got %q", updated.CommitMessageStyleCustom)
	}

	if _, err := svc.Update(map[string]any{"commitMessageStyle": "haiku"}); err == nil {
		t.Fatal("unknown commitMessageStyle should be rejected")
	}
	if _, err := svc.Update(map[string]any{
		"commitMessageStyleCustom": strings.Repeat("x", maxCommitMessageStyleCustomLen+1),
	}); err == nil {
		t.Fatal("oversized commitMessageStyleCustom should be rejected")
	}
}

func TestTextGenerationReasoningEffortIsProviderSpecific(t *testing.T) {
	svc := NewService(t.TempDir())

	if _, err := svc.Update(map[string]any{
		"textGenerationProvider":        "codex",
		"textGenerationReasoningEffort": "minimal",
	}); err != nil {
		t.Fatalf("codex minimal effort should be valid: %v", err)
	}

	if _, err := svc.Update(map[string]any{
		"textGenerationProvider":        "codex",
		"textGenerationReasoningEffort": "max",
	}); err != nil {
		t.Fatalf("codex max effort should be valid: %v", err)
	}

	if _, err := svc.Update(map[string]any{
		"textGenerationProvider":        "codex",
		"textGenerationReasoningEffort": "ultra",
	}); err != nil {
		t.Fatalf("codex ultra effort should be valid: %v", err)
	}

	if _, err := svc.Update(map[string]any{
		"textGenerationProvider":        "claude",
		"textGenerationReasoningEffort": "max",
	}); err != nil {
		t.Fatalf("claude max effort should be valid: %v", err)
	}

	if _, err := svc.Update(map[string]any{
		"textGenerationProvider":        "claude",
		"textGenerationReasoningEffort": "minimal",
	}); err == nil {
		t.Fatal("claude minimal effort should be invalid")
	}

	if _, err := svc.Update(map[string]any{
		"textGenerationProvider":        "claude",
		"textGenerationReasoningEffort": "ultra",
	}); err == nil {
		t.Fatal("claude ultra effort should be invalid")
	}
}

func TestTextGenerationReasoningEffortErrorListsUltraForCodex(t *testing.T) {
	svc := NewService(t.TempDir())
	_, err := svc.Update(map[string]any{
		"textGenerationProvider":        "codex",
		"textGenerationReasoningEffort": "turbo",
	})
	if err == nil {
		t.Fatal("invalid Codex effort should fail")
	}
	if !strings.Contains(err.Error(), "ultra") {
		t.Fatalf("validation error = %q, want allowed values to include ultra", err)
	}
}

func TestTextGenerationSanitizesInvalidOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{
  "textGenerationProvider": "openai",
  "textGenerationReasoningEffort": "turbo"
}
`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got := NewService(dir).Get()
	if got.TextGenerationProvider != DefaultSettings.TextGenerationProvider {
		t.Errorf("provider = %q, want default %q", got.TextGenerationProvider, DefaultSettings.TextGenerationProvider)
	}
	if got.TextGenerationReasoningEffort != DefaultSettings.TextGenerationReasoningEffort {
		t.Errorf("effort = %q, want default %q", got.TextGenerationReasoningEffort, DefaultSettings.TextGenerationReasoningEffort)
	}
}

func TestWorkflowSettingsDefaultsAndValidation(t *testing.T) {
	got := NewService(t.TempDir()).Get()
	if got.WorkflowPaused {
		t.Fatalf("workflow defaults = paused:%t, want false", got.WorkflowPaused)
	}
	svc := NewService(t.TempDir())
	updated, err := svc.SetWorkflowPaused(true)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.WorkflowPaused {
		t.Fatalf("workflow settings update = %+v", updated)
	}
	// The generic patch refuses the key: one write path per key, and this
	// one's is WorkflowSetGlobalPause (docs/specs/remote-access.md §6).
	if _, err := svc.Update(map[string]any{"workflowPaused": true}); err == nil {
		t.Error("the generic patch wrote workflowPaused")
	}
	// A settings file written before the queue and the chat-enqueue MCP were
	// removed still loads: the dropped keys decode to nothing (the typed
	// struct no longer declares them) and the surviving flags take their
	// defaults. Unknown keys are preserved on disk by design — an older build
	// must not delete a newer one's settings — so this asserts on the decoded
	// value, not on the file.
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path,
		[]byte(`{"workflowQueueActive":false,"workflowConcurrency":99,"workflowChatEnqueue":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := NewService(dir)
	if loaded := legacy.Get(); loaded.WorkflowPaused != DefaultSettings.WorkflowPaused {
		t.Fatalf("legacy settings file yielded paused = %t, want %t", loaded.WorkflowPaused, DefaultSettings.WorkflowPaused)
	}
	if _, err := legacy.SetWorkflowPaused(true); err != nil {
		t.Fatalf("update over a legacy settings file: %v", err)
	}
	if reloaded := NewService(dir).Get(); !reloaded.WorkflowPaused {
		t.Fatalf("legacy settings file did not accept an update: %+v", reloaded)
	}
}

func TestRetentionUpdateRoundTrip(t *testing.T) {
	svc := NewService(t.TempDir())

	// Zero is legal (disables the sweep).
	got, err := svc.Update(map[string]any{
		"retention": map[string]any{"days": 0},
	})
	if err != nil {
		t.Fatalf("retention.days=0: %v", err)
	}
	if got.Retention.Days != 0 {
		t.Fatalf("retention.days=0 round-trip: got %d, want 0", got.Retention.Days)
	}

	// Custom positive value round-trips.
	got, err = svc.Update(map[string]any{
		"retention": map[string]any{"days": 7},
	})
	if err != nil {
		t.Fatalf("retention.days=7: %v", err)
	}
	if got.Retention.Days != 7 {
		t.Fatalf("retention.days=7 round-trip: got %d, want 7", got.Retention.Days)
	}
}

func TestRetentionClampsOnLoad(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int
	}{
		{name: "negative", raw: `{"retention": {"days": -3}}`, want: 0},
		{name: "overflowing", raw: `{"retention": {"days": 999999999}}`, want: MaxRetentionDays},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.raw), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if got := NewService(dir).Get(); got.Retention.Days != tc.want {
				t.Fatalf("Retention.Days = %d, want %d (clamped from %s)", got.Retention.Days, tc.want, tc.raw)
			}
		})
	}
}

func TestFontSizeUpdateRoundTrip(t *testing.T) {
	if MinFontSize != 8 || MaxFontSize != 26 {
		t.Fatalf("fontSize bounds = [%d, %d], want [8, 26]", MinFontSize, MaxFontSize)
	}
	svc := NewService(t.TempDir())

	got, err := svc.Update(map[string]any{"fontSize": 16})
	if err != nil {
		t.Fatalf("fontSize=16: %v", err)
	}
	if got.FontSize != 16 {
		t.Fatalf("fontSize=16 round-trip: got %d, want 16", got.FontSize)
	}

	got, err = svc.Update(map[string]any{"fontSize": MinFontSize})
	if err != nil {
		t.Fatalf("fontSize=%d: %v", MinFontSize, err)
	}
	if got.FontSize != MinFontSize {
		t.Fatalf("fontSize=%d round-trip: got %d, want %d", MinFontSize, got.FontSize, MinFontSize)
	}

	got, err = svc.Update(map[string]any{"fontSize": MaxFontSize})
	if err != nil {
		t.Fatalf("fontSize=%d: %v", MaxFontSize, err)
	}
	if got.FontSize != MaxFontSize {
		t.Fatalf("fontSize=%d round-trip: got %d, want %d", MaxFontSize, got.FontSize, MaxFontSize)
	}
}

func TestFontSizeSanitizesZeroOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"fontSize": 0}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got := NewService(dir).Get()
	if got.FontSize != DefaultSettings.FontSize {
		t.Fatalf("FontSize = %d, want %d (reset from 0)", got.FontSize, DefaultSettings.FontSize)
	}
}

// Retired gitlabSelfHostedHosts entries in legacy settings.json or persisted
// user-tier storage must load cleanly and preserve neighboring settings.
func TestRetiredGitLabSelfHostedHostsIgnoredOnLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	data := []byte(`{
  "gitlabSelfHostedHosts": ["gitlab.example.com"],
  "worktreeBranchPrefix": "team-"
}
`)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	svc := NewService(dir)
	if got := svc.Get(); got.WorktreeBranchPrefix != "team-" {
		t.Fatalf("legacy settings.json: WorktreeBranchPrefix = %q, want %q", got.WorktreeBranchPrefix, "team-")
	}

	store := newFakeTierStore()
	store.scopes[UserScope] = map[string]string{
		"gitlabSelfHostedHosts": `["gitlab.corp.test"]`,
		"confirmDelete":         `false`,
	}
	svc.AttachTierStore(store, testBackendBucket)
	got := svc.Get()
	if got.WorktreeBranchPrefix != "team-" || got.ConfirmDelete {
		t.Fatalf("user-tier load with retired key = (prefix=%q, confirmDelete=%v), want (\"team-\", false)", got.WorktreeBranchPrefix, got.ConfirmDelete)
	}

	// Sparse writes to settings.json must drop the retired key rather than republishing it.
	if _, err := svc.Update(map[string]any{"claudeBinaryPath": "/usr/local/bin/claude"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(written), "gitlabSelfHostedHosts") {
		t.Fatalf("sparse write republished retired gitlabSelfHostedHosts:\n%s", written)
	}
}

// browserChromiumPath is the headless engine's browser override. Empty is
// the normal value ("search PATH"); a relative one is refused at the write,
// because it would be resolved against the serve process's own PATH and the
// operator would silently get a different browser than the one they named.
func TestUpdateRequiresAnAbsoluteBrowserChromiumPath(t *testing.T) {
	svc := NewService(t.TempDir())

	if got := svc.Get().BrowserChromiumPath; got != "" {
		t.Fatalf("BrowserChromiumPath default = %q, want empty", got)
	}
	got, err := svc.Update(map[string]any{"browserChromiumPath": "  /opt/chromium/chrome  "})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if got.BrowserChromiumPath != "/opt/chromium/chrome" {
		t.Fatalf("BrowserChromiumPath = %q, want /opt/chromium/chrome", got.BrowserChromiumPath)
	}
	if _, err := svc.Update(map[string]any{"browserChromiumPath": "chromium"}); err == nil {
		t.Fatal("a bare program name was accepted as the browser override")
	}
	if _, err := svc.Update(map[string]any{"browserChromiumPath": ""}); err != nil {
		t.Fatalf("clearing the override failed: %v", err)
	}
	if got := svc.Get().BrowserChromiumPath; got != "" {
		t.Fatalf("BrowserChromiumPath = %q after clearing", got)
	}
}

func TestActivityRunSettingsRoundTrip(t *testing.T) {
	svc := NewService(t.TempDir())

	for _, mode := range []string{"collapsed", "expanded"} {
		got, err := svc.Update(map[string]any{"activityRunLiveDefault": mode})
		if err != nil {
			t.Fatalf("activityRunLiveDefault=%s: %v", mode, err)
		}
		if got.ActivityRunLiveDefault != mode {
			t.Fatalf("ActivityRunLiveDefault = %q, want %q", got.ActivityRunLiveDefault, mode)
		}
	}

	for _, rows := range []int{MinActivityRunWindowRows, 55, MaxActivityRunWindowRows} {
		got, err := svc.Update(map[string]any{"activityRunWindowRows": rows})
		if err != nil {
			t.Fatalf("activityRunWindowRows=%d: %v", rows, err)
		}
		if got.ActivityRunWindowRows != rows {
			t.Fatalf("ActivityRunWindowRows = %d, want %d", got.ActivityRunWindowRows, rows)
		}
	}
}

func TestActivityRunWindowRowsRejectsOutOfRange(t *testing.T) {
	svc := NewService(t.TempDir())

	for _, rows := range []int{0, MinActivityRunWindowRows - 1, MaxActivityRunWindowRows + 1} {
		if _, err := svc.Update(map[string]any{"activityRunWindowRows": rows}); err == nil {
			t.Fatalf("activityRunWindowRows=%d: expected error, got nil", rows)
		}
	}
}

// Hand-edited files clamp toward the nearest legal value rather than
// snapping back to the default: an out-of-range row count still expresses
// a direction, unlike an out-of-range font size.
func TestActivityRunWindowRowsClampsOnLoad(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{raw: `{"activityRunWindowRows": 5}`, want: MinActivityRunWindowRows},
		{raw: `{"activityRunWindowRows": 9999}`, want: MaxActivityRunWindowRows},
		{raw: `{"activityRunWindowRows": 0}`, want: MinActivityRunWindowRows},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.raw), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if got := NewService(dir).Get(); got.ActivityRunWindowRows != tc.want {
			t.Fatalf("%s: ActivityRunWindowRows = %d, want %d", tc.raw, got.ActivityRunWindowRows, tc.want)
		}
	}
}

func TestActivityRunLiveDefaultSanitizesOnLoad(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"activityRunLiveDefault": "windowed"}`)
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), raw, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := NewService(dir).Get(); got.ActivityRunLiveDefault != DefaultSettings.ActivityRunLiveDefault {
		t.Fatalf("ActivityRunLiveDefault = %q, want %q", got.ActivityRunLiveDefault, DefaultSettings.ActivityRunLiveDefault)
	}
}

func TestRetiredActivityRunDefaultIgnoredAndDroppedOnWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"activityRunDefault": "collapsed"}`), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	svc := NewService(dir)
	if got := svc.Get(); got.ActivityRunLiveDefault != "expanded" {
		t.Fatalf("ActivityRunLiveDefault = %q with retired activityRunDefault=collapsed, want %q", got.ActivityRunLiveDefault, "expanded")
	}
	if _, err := svc.Update(map[string]any{"timestampFormat": "24-hour"}); err != nil {
		t.Fatalf("update: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(raw), "activityRunDefault") {
		t.Fatalf("retired activityRunDefault republished after sparse write: %s", raw)
	}
}

// truncateRuneSafe is a length bound, not a UTF-8 repair pass. The rune
// boundary it protects is the CUT POINT; everything before it is stored
// bytes and has to survive, invalid or not — an earlier version stripped
// byte by byte until the whole prefix validated, which emptied any value
// carrying a single stray byte anywhere in it.
func TestTruncateRuneSafeCutsOnlyAtTheBoundary(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		maxBytes int
		want     string
	}{
		{name: "under the cap", in: "hello", maxBytes: 8, want: "hello"},
		{name: "ascii at the cap", in: "hello", maxBytes: 5, want: "hello"},
		{name: "ascii cut", in: "hello", maxBytes: 3, want: "hel"},
		// "é" is two bytes: cutting at 3 splits it, at 4 it is whole.
		{name: "two-byte rune split", in: "abé", maxBytes: 3, want: "ab"},
		{name: "two-byte rune whole", in: "abéc", maxBytes: 4, want: "abé"},
		// "😀" is four bytes — the widest split this has to back out of.
		{name: "four-byte rune split", in: "ab😀", maxBytes: 5, want: "ab"},
		{name: "four-byte rune whole", in: "ab😀c", maxBytes: 6, want: "ab😀"},
		{name: "cut lands on the next rune", in: "é😀", maxBytes: 2, want: "é"},
		// A stored value that is already invalid keeps its bytes: the cut
		// is a byte boundary here, so nothing is split by making it.
		{name: "invalid bytes survive", in: "a\xffb\xffc", maxBytes: 4, want: "a\xffb\xff"},
		{name: "invalid prefix, split tail", in: "\xffé", maxBytes: 2, want: "\xff"},
		{name: "empty", in: "", maxBytes: 4, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := truncateRuneSafe(tc.in, tc.maxBytes); got != tc.want {
				t.Fatalf("truncateRuneSafe(%q, %d) = %q, want %q", tc.in, tc.maxBytes, got, tc.want)
			}
		})
	}
}
