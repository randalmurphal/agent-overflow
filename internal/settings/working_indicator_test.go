package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The label axis is the inverse of ClaudeTUIEnabled: its default is true,
// which holds for upgrading users because the value is in DefaultSettings.
// Turning it off is the non-default value, so writeSparse persists false and
// drops true.
func TestWorkingLabelsEnabledDefaultsOnAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"claudeEnabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if !DefaultSettings.WorkingLabelsEnabled {
		t.Fatal("DefaultSettings.WorkingLabelsEnabled = false; an absent key would read as off for upgrading users")
	}
	svc := NewService(dir)
	if !svc.Get().WorkingLabelsEnabled {
		t.Fatal("WorkingLabelsEnabled = false for a file without the key, want true")
	}

	updated, err := svc.Update(map[string]any{"spinnerVerbsEnabled": false})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.WorkingLabelsEnabled {
		t.Fatal("WorkingLabelsEnabled = true after disabling")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fileMap map[string]any
	if err := json.Unmarshal(data, &fileMap); err != nil {
		t.Fatal(err)
	}
	if fileMap["spinnerVerbsEnabled"] != false {
		t.Fatalf("settings file = %s, want spinnerVerbsEnabled:false persisted", data)
	}
	if NewService(dir).Get().WorkingLabelsEnabled {
		t.Fatal("reloaded WorkingLabelsEnabled = true, want false")
	}
}

// The animation axis is opt-in, so its default is the zero value and it stays
// out of DefaultSettings so writeSparse keeps true.
func TestWorkingAnimationsEnabledDefaultsOffAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	if DefaultSettings.WorkingAnimationsEnabled {
		t.Fatal("DefaultSettings.WorkingAnimationsEnabled = true; animations are opt-in")
	}
	svc := NewService(dir)
	if svc.Get().WorkingAnimationsEnabled {
		t.Fatal("WorkingAnimationsEnabled = true on a fresh install")
	}
	if _, err := svc.Update(map[string]any{"spinnerAnimationsEnabled": true}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !NewService(dir).Get().WorkingAnimationsEnabled {
		t.Fatal("reloaded WorkingAnimationsEnabled = false, want true to survive sparse write")
	}
}

func TestWorkingCompactionAnimationDefaultsAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	if DefaultSettings.WorkingCompactionAnimation != "" {
		t.Fatalf("default compaction animation = %q, want empty", DefaultSettings.WorkingCompactionAnimation)
	}
	svc := NewService(dir)
	if got := svc.Get().WorkingCompactionAnimation; got != "" {
		t.Fatalf("fresh install compaction animation = %q, want empty", got)
	}

	updated, err := svc.Update(map[string]any{"spinnerCompactionAnimation": "  "})
	if err != nil {
		t.Fatalf("Update(empty): %v", err)
	}
	if updated.WorkingCompactionAnimation != "" {
		t.Fatalf("empty selection = %q, want empty", updated.WorkingCompactionAnimation)
	}

	if updated, err = svc.Update(map[string]any{"spinnerCompactionAnimation": WorkingCompactionAnimationNone}); err != nil {
		t.Fatalf("Update(none): %v", err)
	}
	if updated.WorkingCompactionAnimation != WorkingCompactionAnimationNone {
		t.Fatalf("compaction animation = %q, want %q", updated.WorkingCompactionAnimation, WorkingCompactionAnimationNone)
	}
	if got := NewService(dir).Get().WorkingCompactionAnimation; got != WorkingCompactionAnimationNone {
		t.Fatalf("reloaded compaction animation = %q, want %q", got, WorkingCompactionAnimationNone)
	}

	if updated, err = svc.Update(map[string]any{"spinnerCompactionAnimation": "cat-typing-2"}); err != nil {
		t.Fatalf("Update(unknown id): %v", err)
	}
	if updated.WorkingCompactionAnimation != "cat-typing-2" {
		t.Fatalf("compaction animation = %q, want the id kept", updated.WorkingCompactionAnimation)
	}

	for _, bad := range []string{"Robo Papers", "robo_papers", "-orb", strings.Repeat("a", 65), "../escape"} {
		if _, err := svc.Update(map[string]any{"spinnerCompactionAnimation": bad}); err == nil {
			t.Fatalf("Update(%q) accepted a non-id", bad)
		}
	}
}

func TestWorkingCustomLabelsValidationAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{
		"spinnerCustomVerbs": []any{"  Reticulating  ", "", "   ", "Let me cook", "Reticulating"},
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	want := []string{"Reticulating", "Let me cook"}
	if len(updated.WorkingCustomLabels) != len(want) {
		t.Fatalf("labels = %q, want trimmed, empties dropped, deduped: %q", updated.WorkingCustomLabels, want)
	}
	for index, label := range want {
		if updated.WorkingCustomLabels[index] != label {
			t.Fatalf("labels = %q, want %q", updated.WorkingCustomLabels, want)
		}
	}
	if reloaded := NewService(dir).Get().WorkingCustomLabels; len(reloaded) != len(want) || reloaded[0] != want[0] {
		t.Fatalf("reloaded labels = %q, want %q", reloaded, want)
	}

	tooLong := strings.Repeat("é", MaxWorkingLabelRunes+1)
	if _, err := svc.Update(map[string]any{"spinnerCustomVerbs": []any{tooLong}}); err == nil {
		t.Fatalf("a %d-rune label was accepted", MaxWorkingLabelRunes+1)
	}
	atTheCap := strings.Repeat("é", MaxWorkingLabelRunes)
	if _, err := svc.Update(map[string]any{"spinnerCustomVerbs": []any{atTheCap}}); err != nil {
		t.Fatalf("a %d-rune label was rejected: %v", MaxWorkingLabelRunes, err)
	}
	if _, err := svc.Update(map[string]any{"spinnerCustomVerbs": []any{"two\nlines"}}); err == nil {
		t.Fatal("a label containing a newline was accepted")
	}

	overflowing := make([]any, MaxWorkingCustomLabels+1)
	for index := range overflowing {
		overflowing[index] = "label"
	}
	if _, err := svc.Update(map[string]any{"spinnerCustomVerbs": overflowing}); err == nil {
		t.Fatalf("a %d-entry label list was accepted", MaxWorkingCustomLabels+1)
	}
}

func TestWorkingDisabledAnimationsValidationAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	svc := NewService(dir)

	updated, err := svc.Update(map[string]any{
		"spinnerDisabledAnimations": []any{" robo-papers ", "orb", "robo-papers"},
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(updated.WorkingDisabledAnimations) != 2 {
		t.Fatalf("disabled animations = %q, want trimmed and deduped", updated.WorkingDisabledAnimations)
	}
	if reloaded := NewService(dir).Get().WorkingDisabledAnimations; len(reloaded) != 2 {
		t.Fatalf("reloaded disabled animations = %q, want 2", reloaded)
	}

	for _, bad := range []string{"Robo Papers", "", "-orb", strings.Repeat("a", 65)} {
		if _, err := svc.Update(map[string]any{"spinnerDisabledAnimations": []any{bad}}); err == nil {
			t.Fatalf("Update(%q) accepted a non-id", bad)
		}
	}
	overflowing := make([]any, MaxWorkingDisabledAnimations+1)
	for index := range overflowing {
		overflowing[index] = "orb"
	}
	if _, err := svc.Update(map[string]any{"spinnerDisabledAnimations": overflowing}); err == nil {
		t.Fatalf("a %d-entry exclusion list was accepted", MaxWorkingDisabledAnimations+1)
	}
}

// The load path is lenient where the write path is strict: a hand-edited file
// with one bad entry keeps the rest instead of losing the list.
func TestWorkingIndicatorListsSanitizeOnLoadInsteadOfFailing(t *testing.T) {
	dir := t.TempDir()
	body := `{
	  "spinnerCustomVerbs": ["Reticulating", "  ", "bro\nken", "Let me cook"],
	  "spinnerDisabledAnimations": ["orb", "Not An Id", "robo-papers"],
	  "spinnerCompactionAnimation": "Not An Id"
	}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded := NewService(dir).Get()
	if len(loaded.WorkingCustomLabels) != 2 {
		t.Fatalf("labels = %q, want the two valid entries", loaded.WorkingCustomLabels)
	}
	if len(loaded.WorkingDisabledAnimations) != 2 {
		t.Fatalf("disabled animations = %q, want the two valid ids", loaded.WorkingDisabledAnimations)
	}
	if loaded.WorkingCompactionAnimation != DefaultSettings.WorkingCompactionAnimation {
		t.Fatalf("compaction animation = %q, want the default after an invalid value", loaded.WorkingCompactionAnimation)
	}
	if len(sanitizeWorkingCustomLabels("spinnerCustomVerbs", makeWorkingLabels(MaxWorkingCustomLabels+5))) != MaxWorkingCustomLabels {
		t.Fatal("the load path did not cap the label list")
	}
}

func makeWorkingLabels(count int) []string {
	labels := make([]string, count)
	for index := range labels {
		labels[index] = "label-" + string(rune('a'+index%26)) + string(rune('a'+index/26))
	}
	return labels
}
