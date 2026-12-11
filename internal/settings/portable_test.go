package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEveryUserKeyIsReviewedForPortability(t *testing.T) {
	for key, tier := range tierByKey {
		_, excluded := notPortable[key]
		portable := IsPortable(key)
		if tier != TierUser {
			if portable || excluded {
				t.Errorf("%s is %s tier; only user-tier keys are reviewed for copying", key, tier)
			}
			continue
		}
		if portable == excluded {
			t.Errorf("user-tier key %s must be either portable or listed in notPortable with a reason (portable=%v excluded=%v)", key, portable, excluded)
		}
	}
	for _, key := range portableKeys {
		if tierByKey[key] != TierUser {
			t.Errorf("portable key %s is not a user-tier key", key)
		}
	}
}

func TestPortableExcludesPrivateAndMachineKeys(t *testing.T) {
	s := copyDefaults()
	s.CommitMessageStyle = "conventional"
	s.CommitMessageStyleCustom = "private prose"
	s.Editor = EditorSettings{Preference: "/opt/secret/editor"}
	got, err := Portable(s)
	if err != nil {
		t.Fatal(err)
	}
	for key := range got.Values {
		if !IsPortable(key) {
			t.Errorf("exported non-portable key %s", key)
		}
	}
	for _, key := range []string{"editor", "commitMessageStyleCustom", "agentNotes", "agentProfiles", "claudePromptOverrides", "claudeCustomEnv", "network", "backgroundGitFetch"} {
		if _, ok := got.Values[key]; ok {
			t.Errorf("exported %s", key)
		}
	}
	if got.Values["commitMessageStyle"] != "conventional" {
		t.Fatalf("commitMessageStyle = %v", got.Values["commitMessageStyle"])
	}
	if got.Values["claudeOutputStyle"] != "" || got.Values["claudeTodoRemindersDisabled"] != false {
		t.Fatalf("omitempty zero values must still be exported: %v %v", got.Values["claudeOutputStyle"], got.Values["claudeTodoRemindersDisabled"])
	}
}

func TestPortableWithholdsCustomCommitStyle(t *testing.T) {
	s := copyDefaults()
	s.CommitMessageStyle = "custom"
	s.CommitMessageStyleCustom = "write haiku"
	got, err := Portable(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Values["commitMessageStyle"]; ok {
		t.Fatal("a custom commit style was exported without its text")
	}
	if len(got.Withheld) != 1 || got.Withheld[0] != "commitMessageStyle" {
		t.Fatalf("withheld = %v", got.Withheld)
	}
}

func TestPortablePatchRefusesKnownNonPortableKeys(t *testing.T) {
	for _, key := range []string{"editor", "network", "claudeCustomEnv", "agentProfiles", "commitMessageStyleCustom", "notificationsEnabled"} {
		_, _, err := PortablePatch(map[string]any{"agentGuideEnabled": true, key: "x"})
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s: err = %v, want a refusal naming it", key, err)
		}
	}
}

func TestPortablePatchSkipsKeysThisReleaseLacks(t *testing.T) {
	patch, skipped, err := PortablePatch(map[string]any{"agentGuideEnabled": false, "someFutureKey": 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 1 || patch["agentGuideEnabled"] != false {
		t.Fatalf("patch = %v", patch)
	}
	if len(skipped) != 1 || skipped[0] != "someFutureKey" {
		t.Fatalf("skipped = %v", skipped)
	}
}

func TestPortablePatchRefusesNullAndUnbounded(t *testing.T) {
	if _, _, err := PortablePatch(map[string]any{"agentGuideEnabled": nil}); err == nil {
		t.Fatal("a null value would reset the key")
	}
	big := map[string]any{}
	for i := range maxPortableValues + 1 {
		big[strings.Repeat("k", i%40+1)+string(rune('a'+i%26))+string(rune('a'+i/26))] = 1
	}
	if _, _, err := PortablePatch(big); err == nil {
		t.Fatal("an unbounded copy was accepted")
	}
	if _, _, err := PortablePatch(map[string]any{strings.Repeat("x", maxPortableKeyLen+1): 1}); err == nil {
		t.Fatal("an unbounded key name was accepted")
	}
}

func TestPortableRoundTripAppliesThroughValidation(t *testing.T) {
	src := copyDefaults()
	src.TextGenerationProvider = "claude"
	src.TextGenerationReasoningEffort = "high"
	src.ClaudeAutoCompactStandardPercent = 70
	src.AccountAutoSwitchThreshold = 80
	exported, err := Portable(src)
	if err != nil {
		t.Fatal(err)
	}
	patch, skipped, err := PortablePatch(exported.Values)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("patch: %v skipped=%v", err, skipped)
	}
	merged, err := applyPatch(copyDefaults(), patch)
	if err != nil {
		t.Fatal(err)
	}
	merged, err = validateSettings(merged)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if merged.TextGenerationProvider != "claude" || merged.TextGenerationReasoningEffort != "high" || merged.ClaudeAutoCompactStandardPercent != 70 || merged.AccountAutoSwitchThreshold != 80 {
		t.Fatalf("round trip lost values: %+v", merged)
	}
}

// Every portable key that omitempty can leave out of the projection has a
// wire zero, so a destination's non-zero value is still replaced by the
// source's zero; its zero is the field's own.
func TestEveryOmitemptyPortableKeyHasItsZero(t *testing.T) {
	fields := reflect.TypeFor[Settings]()
	for i := range fields.NumField() {
		field := fields.Field(i)
		name, opts, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !IsPortable(name) || !strings.Contains(opts, "omitempty") {
			continue
		}
		zero := zeroPortableValue(name)
		if zero == nil {
			t.Errorf("%s is omitempty and portable but has no wire zero", name)
			continue
		}
		want, err := json.Marshal(reflect.Zero(field.Type).Interface())
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(zero); string(got) != string(want) {
			t.Errorf("%s zero = %s, want %s", name, got, want)
		}
	}
}

// testdata/portable_keys.json is the allowlist as the frontend's tests read
// it (stores/computerSetup.svelte.test.ts pins PREFERENCE_LABELS to it), so a
// new portable key cannot reach the setup preview without a label.
func TestPortableKeysMatchTheFrontendList(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "portable_keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if got := PortableKeys(); !slices.Equal(got, want) {
		t.Fatalf("PortableKeys() = %v, testdata/portable_keys.json = %v; update the file and the frontend labels with the allowlist", got, want)
	}
}
