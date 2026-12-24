package settings

import (
	"maps"
	"testing"

	"agent-overflow/internal/provider/contextpolicy"
)

func TestContextPreferencesReplaceAndClear(t *testing.T) {
	dir := t.TempDir()
	s := NewService(dir)
	for _, want := range []map[string]contextpolicy.Preference{
		{"codex": {Window: "max"}, "claude/model": {Compact: "percent", Threshold: 35}},
		{"claude/model": {Compact: "percent", Threshold: 50}}, {}, {},
	} {
		if _, err := s.Update(map[string]any{"contextPreferences": want}); err != nil {
			t.Fatal(err)
		}
		s = NewService(dir)
		if got := s.Get().ContextPreferences; !maps.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	if _, err := s.Update(map[string]any{"contextPreferences": map[string]contextpolicy.Preference{"codex": {Compact: "percent", Threshold: 95}}}); err == nil {
		t.Fatal("accepted unsupported threshold")
	}
}
