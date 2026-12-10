package threadtitleapp

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/store"
	"agent-overflow/internal/threadtitle"
)

type issueKeyHarness struct {
	database *fakeStore
	events   *recordedEvents
	service  *Service
	calls    atomic.Int32
	mu       sync.Mutex
	prompts  []string
}

func newIssueKeyHarness(thread store.Thread, on bool) *issueKeyHarness {
	h := &issueKeyHarness{database: newFakeStore(thread), events: &recordedEvents{}}
	h.service = New(Config{
		Store: h.database,
		Generate: func(_ store.Thread, prompt string, _ []string) (string, error) {
			h.calls.Add(1)
			h.mu.Lock()
			h.prompts = append(h.prompts, prompt)
			h.mu.Unlock()
			return "Notice Color", nil
		},
		Applied:        h.events.applied,
		Completed:      h.events.completed,
		Logf:           func(string, ...any) {},
		IssueKeyTitles: func() bool { return on },
	})
	return h
}

func (h *issueKeyHarness) addUserMessage(threadID, text string) {
	h.database.mu.Lock()
	defer h.database.mu.Unlock()
	h.database.items[threadID] = append(h.database.items[threadID], store.Item{
		ID: text, ThreadID: threadID, Kind: "user_text", Role: "user", Summary: text,
	})
}

func (h *issueKeyHarness) title(t *testing.T, threadID string) string {
	t.Helper()
	thread, err := h.database.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	return thread.Title
}

func (h *issueKeyHarness) lastPrompt() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prompts[len(h.prompts)-1]
}

// send stores the message and runs Auto with the thread as it is now.
func (h *issueKeyHarness) send(t *testing.T, threadID, text string, completions int) {
	t.Helper()
	h.addUserMessage(threadID, text)
	thread, _ := h.database.GetThread(threadID)
	h.service.Auto(thread, text, nil, completions > 1)
	h.events.waitFor(t, completions)
}

func TestAutoIssueKeyRepeatedInFirstMessage(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), true)
	h.send(t, "t1", "ABC-123 notice is red. See ABC-123 screenshot.", 1)

	if got := h.title(t, "t1"); got != "ABC-123 - Notice Color" {
		t.Fatalf("title = %q", got)
	}
	if !strings.Contains(h.lastPrompt(), "issue ABC-123") {
		t.Fatalf("prompt lacks the issue rule: %q", h.lastPrompt())
	}
}

func TestAutoIssueKeyOffKeepsNormalTitle(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), false)
	h.send(t, "t1", "ABC-123 notice is red. See ABC-123 screenshot.", 1)

	if got := h.title(t, "t1"); got != "Notice Color" {
		t.Fatalf("title = %q", got)
	}
	if strings.Contains(h.lastPrompt(), "issue ABC-123") {
		t.Fatalf("prompt has the issue rule with the setting off")
	}
}

func TestAutoIssueKeySingleMentionKeepsNormalTitle(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), true)
	h.send(t, "t1", "ABC-123 notice is red", 1)

	if got := h.title(t, "t1"); got != "Notice Color" {
		t.Fatalf("title = %q", got)
	}
}

func TestAutoIssueKeyAddedOnSecondMessage(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), true)
	h.send(t, "t1", "ABC-123 notice is red", 1)
	h.send(t, "t1", "ABC-123 also on the settings page", 2)

	if got := h.title(t, "t1"); got != "ABC-123 - Notice Color" {
		t.Fatalf("title = %q", got)
	}
	if n := h.calls.Load(); n != 2 {
		t.Fatalf("generator calls = %d, want 2", n)
	}
}

func TestAutoIssueKeyLaterSendWithoutKeyLeavesTitle(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), true)
	h.send(t, "t1", "notice is red", 1)
	h.send(t, "t1", "also on the settings page", 2)

	if n := h.calls.Load(); n != 1 {
		t.Fatalf("generator calls = %d, want 1", n)
	}
	if got := h.title(t, "t1"); got != "Notice Color" {
		t.Fatalf("title = %q", got)
	}
}

func TestAutoIssueKeyNeverOverridesUserRename(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), true)
	h.send(t, "t1", "ABC-123 notice is red", 1)
	h.database.rename("t1", "My own name")
	h.addUserMessage("t1", "ABC-123 again")
	thread, _ := h.database.GetThread("t1")
	h.service.Auto(thread, "ABC-123 again", nil, true)

	if n := h.calls.Load(); n != 1 {
		t.Fatalf("generator calls = %d, want 1", n)
	}
	if got := h.title(t, "t1"); got != "My own name" {
		t.Fatalf("title = %q", got)
	}
}

func TestAutoIssueKeyOnlyInFirstMessages(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), true)
	h.send(t, "t1", "notice is red", 1)
	h.send(t, "t1", "still red", 2)
	h.send(t, "t1", "ABC-123 tracks it", 3)
	h.addUserMessage("t1", "ABC-123 again")
	thread, _ := h.database.GetThread("t1")
	h.service.Auto(thread, "ABC-123 again", nil, true)

	if n := h.calls.Load(); n != 1 {
		t.Fatalf("generator calls = %d, want 1", n)
	}
	if got := h.title(t, "t1"); got != "Notice Color" {
		t.Fatalf("title = %q", got)
	}
}

func TestRegenerateKeepsIssueKey(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", "ABC-123 - Old"), true)
	h.addUserMessage("t1", "ABC-123 notice is red")
	h.addUserMessage("t1", "ABC-123 also on settings")
	if err := h.service.Regenerate("t1"); err != nil {
		t.Fatal(err)
	}
	h.events.waitFor(t, 1)

	if got := h.title(t, "t1"); got != "ABC-123 - Notice Color" {
		t.Fatalf("title = %q", got)
	}
}

func TestAutoIssueKeyOffNeverRetitles(t *testing.T) {
	h := newIssueKeyHarness(testThread("t1", threadtitle.Default), false)
	h.send(t, "t1", "ABC-123 notice is red", 1)
	h.addUserMessage("t1", "ABC-123 again")
	thread, _ := h.database.GetThread("t1")
	h.service.Auto(thread, "ABC-123 again", nil, true)

	if n := h.calls.Load(); n != 1 {
		t.Fatalf("generator calls = %d, want 1", n)
	}
}
