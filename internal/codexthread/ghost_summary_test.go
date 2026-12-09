package codexthread

import "testing"

func TestGhostSummary(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"empty falls back to standalone", "", "Session ended"},
		{"whitespace falls back to standalone", "   ", "Session ended"},
		{"appends suffix", "Editing src/foo.go", "Editing src/foo.go" + sessionEndedSuffix},
		{"trims leading and trailing whitespace", "  Editing src/foo.go  ", "Editing src/foo.go" + sessionEndedSuffix},
		// A second pass over its own result changes nothing.
		{"is idempotent", "Editing src/foo.go" + sessionEndedSuffix, "Editing src/foo.go" + sessionEndedSuffix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ghostSummary(tc.in); got != tc.want {
				t.Errorf("ghostSummary(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
