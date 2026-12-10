package threadtitle

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRepeatedIssueKey(t *testing.T) {
	tests := []struct {
		name  string
		texts []string
		want  string
	}{
		{name: "twice in one message", texts: []string{"ABC-123 shows red. Fix ABC-123."}, want: "ABC-123"},
		{name: "once in each of two messages", texts: []string{"look at ABC-123", "ABC-123 again"}, want: "ABC-123"},
		{name: "single mention", texts: []string{"look at ABC-123"}, want: ""},
		{name: "no key", texts: []string{"fix the notice color", "and the font"}, want: ""},
		{name: "two keys once each", texts: []string{"ABC-1 and XYZ-2"}, want: ""},
		{name: "most frequent wins", texts: []string{"XYZ-9 ABC-1", "ABC-1 XYZ-9 ABC-1"}, want: "ABC-1"},
		{name: "tie goes to first seen", texts: []string{"XYZ-9 ABC-1 ABC-1 XYZ-9"}, want: "XYZ-9"},
		{name: "lowercase is not a key", texts: []string{"abc-123 abc-123"}, want: ""},
		{name: "embedded in a word is not a key", texts: []string{"xABC-1 xABC-1"}, want: ""},
		{name: "digits in project part", texts: []string{"A1B-7 then A1B-7"}, want: "A1B-7"},
		{name: "empty", texts: nil, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := RepeatedIssueKey(test.texts); got != test.want {
				t.Fatalf("RepeatedIssueKey(%q) = %q, want %q", test.texts, got, test.want)
			}
		})
	}
}

func TestIssueKeyTitle(t *testing.T) {
	tests := []struct {
		name    string
		summary string
		want    string
	}{
		{name: "plain", summary: "Notice Color", want: "ABC-3333 - Notice Color"},
		{name: "drops a repeated key", summary: "ABC-3333: Notice Color", want: "ABC-3333 - Notice Color"},
		{name: "drops a repeated key and dash", summary: "ABC-3333 - Notice Color", want: "ABC-3333 - Notice Color"},
		{name: "keeps a longer key", summary: "ABC-33334 Notice", want: "ABC-3333 - ABC-33334 Notice"},
		{name: "empty summary", summary: "  ", want: "ABC-3333"},
		{name: "default summary", summary: Default, want: "ABC-3333"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := IssueKeyTitle("ABC-3333", test.summary); got != test.want {
				t.Fatalf("IssueKeyTitle = %q, want %q", got, test.want)
			}
		})
	}
}

func TestIssueKeyTitleCapsSummaryNotKey(t *testing.T) {
	got := IssueKeyTitle("ABC-3333", strings.Repeat("word ", 30))
	if !strings.HasPrefix(got, "ABC-3333 - ") || !strings.HasSuffix(got, "...") {
		t.Fatalf("IssueKeyTitle = %q, want key prefix and ellipsis", got)
	}
	if n := utf8.RuneCountInString(got); n > MaxRunes {
		t.Fatalf("IssueKeyTitle has %d runes, want at most %d", n, MaxRunes)
	}
}

func TestWithIssueKeyKeepsPrompt(t *testing.T) {
	got := WithIssueKey("BASE PROMPT", "ABC-123")
	if !strings.HasSuffix(got, "\n\nBASE PROMPT") || !strings.Contains(got, "issue ABC-123") {
		t.Fatalf("WithIssueKey = %q", got)
	}
}
