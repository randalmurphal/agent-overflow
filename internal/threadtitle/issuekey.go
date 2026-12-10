package threadtitle

import (
	"regexp"
	"strings"

	"agent-overflow/internal/textgen"
)

// IssueKeyMessages is how many of a thread's first user messages are
// searched for a repeated issue key.
const IssueKeyMessages = 3

var issueKeyPattern = regexp.MustCompile(`\b[A-Z][A-Z0-9]+-[0-9]+\b`)

const issueKeySeparator = " - "

const issueKeyInstructions = `This thread is about issue %KEY%. The title will be shown as "%KEY% - <your title>".
Title only the issue's subject: 2-5 words, fewer than 30 characters, without the key itself.`

// RepeatedIssueKey returns the issue key (like ABC-123) named most often
// across texts, or "" when no key appears at least twice. A tie goes to
// the key seen first.
func RepeatedIssueKey(texts []string) string {
	counts := map[string]int{}
	best, bestCount := "", 1
	for _, text := range texts {
		for _, key := range issueKeyPattern.FindAllString(text, -1) {
			counts[key]++
		}
	}
	for _, text := range texts {
		for _, key := range issueKeyPattern.FindAllString(text, -1) {
			if counts[key] > bestCount {
				best, bestCount = key, counts[key]
			}
		}
	}
	return best
}

// WithIssueKey prefixes prompt with the rule that names key as the
// thread's subject.
func WithIssueKey(prompt, key string) string {
	return strings.ReplaceAll(issueKeyInstructions, "%KEY%", key) + "\n\n" + prompt
}

// IssueKeyTitle formats "<KEY> - <summary>" within MaxRunes, never
// cutting the key. A summary that repeats the key drops it; an unusable
// one leaves the key alone.
func IssueKeyTitle(key, summary string) string {
	summary = strings.TrimSpace(summary)
	if found := issueKeyPattern.FindStringIndex(summary); found != nil && found[0] == 0 && summary[:found[1]] == key {
		summary = strings.TrimLeft(summary[found[1]:], "-:–— ")
	}
	if summary == "" || summary == Default {
		return key
	}
	prefix := key + issueKeySeparator
	room := MaxRunes - len([]rune(prefix))
	if room < 4 {
		return key
	}
	return prefix + textgen.CapRunesWithEllipsis(summary, room)
}
