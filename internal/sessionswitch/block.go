// Package sessionswitch holds what a session switch tells the thread's next
// provider session: the facts Agent Overflow read at the switch, which the
// boundary row stores, and the opening block built from them. The block's
// words live in this file alone. It also holds the next session a draft
// stages for its send (Choice).
package sessionswitch

import (
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/untrustedtext"
)

// The bounds of Facts (Bound). The block is read by a model on its first
// turn, and a longer list says "many" no better.
const (
	// MaxListed bounds each list.
	MaxListed = 20
	// MaxTextBytes bounds each title, label and task.
	MaxTextBytes = 120
	// MaxIDBytes bounds each token, thread id and wake kind, which Agent
	// Overflow makes (a UUID is 36 bytes).
	MaxIDBytes = 64
	// MaxChangesBytes bounds the workspace's changes, as its reader does
	// (git.PromptStatusLimit).
	MaxChangesBytes = 4_000
	// MaxEncodedBytes bounds Facts encoded as JSON once Bound ran, and the
	// block built from them: every list full, every text and id at its
	// bound in a character JSON escapes into six bytes encodes to about
	// 208 KB, and its block is about 113 KB.
	// TestBoundFactsEncodeWithinMaxEncodedBytes holds it.
	MaxEncodedBytes = 256 << 10
)

// Facts are the thread's work as Agent Overflow knew it at a switch. The
// boundary row keeps them as written, so the block a resend builds is the
// block the first send built.
type Facts struct {
	Workers   []Thread `json:"workers,omitempty"`
	Wakes     []Wake   `json:"wakes,omitempty"`
	Reminders []Ask    `json:"reminders,omitempty"`
	// Awaiting are the requests the thread made whose answers have not
	// arrived; they arrive in this thread.
	Awaiting []Ask `json:"awaiting,omitempty"`
	// OpenToYou are requests to the thread still open after the switch: the
	// new session answers them with their tokens.
	OpenToYou []Ask `json:"openToYou,omitempty"`
	// SettledUnanswered are requests the previous session had read and not
	// answered, which the switch settled; their senders were told.
	SettledUnanswered []Ask `json:"settledUnanswered,omitempty"`
	// BackgroundEnded counts the background tasks the switch killed.
	BackgroundEnded int      `json:"backgroundEnded,omitempty"`
	OpenTasks       []string `json:"openTasks,omitempty"`
	// Changes is the workspace's `git status --short`, bounded by its
	// reader (git.PromptStatusLimit).
	Changes string `json:"changes,omitempty"`
}

// Bound clips f to the bounds above, in UTF-8 bytes cut on a rune boundary
// (stringsx.ClipRunes): each list to MaxListed, each text to MaxTextBytes,
// each id to MaxIDBytes, the changes to MaxChangesBytes.
func (f *Facts) Bound() {
	text := func(s string) string { return stringsx.ClipRunes(s, MaxTextBytes) }
	id := func(s string) string { return stringsx.ClipRunes(s, MaxIDBytes) }
	f.Workers = f.Workers[:min(len(f.Workers), MaxListed)]
	for i := range f.Workers {
		f.Workers[i].ID, f.Workers[i].Title = id(f.Workers[i].ID), text(f.Workers[i].Title)
	}
	f.Wakes = f.Wakes[:min(len(f.Wakes), MaxListed)]
	for i := range f.Wakes {
		f.Wakes[i].Label, f.Wakes[i].Kind = text(f.Wakes[i].Label), id(f.Wakes[i].Kind)
	}
	for _, asks := range []*[]Ask{&f.Reminders, &f.Awaiting, &f.OpenToYou, &f.SettledUnanswered} {
		*asks = (*asks)[:min(len(*asks), MaxListed)]
		for i := range *asks {
			a := &(*asks)[i]
			a.Token, a.ThreadID, a.Title = id(a.Token), id(a.ThreadID), text(a.Title)
		}
	}
	f.OpenTasks = f.OpenTasks[:min(len(f.OpenTasks), MaxListed)]
	for i := range f.OpenTasks {
		f.OpenTasks[i] = text(f.OpenTasks[i])
	}
	f.Changes = stringsx.ClipRunes(f.Changes, MaxChangesBytes)
}

// Carry adds to f the one-time facts of an opening no kept turn of its
// session took, untaken, ahead of f's own: the open tasks and the settled
// requests f does not already list, and the background tasks ended. The
// facts of the thread's current state f already holds as read now. Bound
// caps the result.
func (f *Facts) Carry(untaken Facts) {
	f.OpenTasks = carried(untaken.OpenTasks, f.OpenTasks, func(task string) string { return task })
	f.SettledUnanswered = carried(untaken.SettledUnanswered, f.SettledUnanswered, func(a Ask) string { return a.Token })
	f.BackgroundEnded += untaken.BackgroundEnded
}

// carried is before followed by each of after whose key before lacks.
func carried[T any](before, after []T, key func(T) string) []T {
	if len(before) == 0 {
		return after
	}
	seen := make(map[string]bool, len(before))
	out := make([]T, 0, len(before)+len(after))
	for _, item := range before {
		seen[key(item)] = true
		out = append(out, item)
	}
	for _, item := range after {
		if !seen[key(item)] {
			out = append(out, item)
		}
	}
	return out
}

// Thread names a thread.
type Thread struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Wake is a loop or a watch.
type Wake struct {
	Label string `json:"label"`
	Kind  string `json:"kind"`
}

// Ask is a request by its token and the other thread, or a reminder by its
// token and due time.
type Ask struct {
	Token    string `json:"token"`
	ThreadID string `json:"threadId,omitempty"`
	Title    string `json:"title,omitempty"`
	DueAt    int64  `json:"dueAt,omitempty"`
}

// Side is one side of a switch.
type Side struct {
	Provider string
	Model    string
}

// Opening is what the block is built from: the thread, both sides of the
// switch, the last turn before the boundary turn, the facts, and whether
// the session has the thread tools that read the earlier turns
// (thread_show and thread_search).
type Opening struct {
	ThreadID    string
	From, To    Side
	LastTurn    int
	Facts       Facts
	ThreadTools bool
}

// Block is the opening block of the session a switch started, which its
// first message carries ahead of the user's text: the switch's Record, then
// where the earlier turns are, which names the thread tools only while the
// session has them (o.ThreadTools), so a send words it from the thread's
// settings now.
func Block(o Opening) string {
	if o.ThreadTools {
		return Record(o) + fmt.Sprintf("\n\nEarlier turns are in this thread (id %s, turns 0-%d): read them with thread_show (window around, or all with to_file) or thread_search when you need them.",
			o.ThreadID, o.LastTurn)
	}
	return Record(o) + fmt.Sprintf("\n\nEarlier turns are in this thread (turns 0-%d).", o.LastTurn)
}

// Record is the part of the block the switch alone decides: both sides and
// the facts it stored. It reads neither o.ThreadID nor o.ThreadTools, so
// the same switch words it the same on every read; a session row's divider
// shows it.
func Record(o Opening) string {
	var b strings.Builder
	fmt.Fprintf(&b, "This thread started a new session: %s -> %s. You have not seen the earlier turns; they are background, and the user's message below sets the work.",
		side(o.From), side(o.To))
	f := o.Facts
	var facts strings.Builder
	list(&facts, "Workers", f.Workers, func(t Thread) string { return fmt.Sprintf("%s (%s)", untrustedtext.Field(t.Title), t.ID) })
	list(&facts, "Loops and watches", f.Wakes, func(w Wake) string { return fmt.Sprintf("%s (%s)", untrustedtext.Field(w.Label), w.Kind) })
	list(&facts, "Reminders", f.Reminders, func(a Ask) string {
		return fmt.Sprintf("token %s due %s", a.Token, time.UnixMilli(a.DueAt).UTC().Format(time.RFC3339))
	})
	list(&facts, "Answers you are waiting for", f.Awaiting, ask)
	list(&facts, "Requests to you still open", f.OpenToYou, ask)
	list(&facts, "Requests you had read, now settled unanswered", f.SettledUnanswered, ask)
	if f.BackgroundEnded > 0 {
		fmt.Fprintf(&facts, "\n- Background tasks ended with the previous session: %d", f.BackgroundEnded)
	}
	list(&facts, "Open tasks of the previous session", f.OpenTasks, untrustedtext.Field)
	if f.Changes != "" {
		facts.WriteString("\n- Changed files in the workspace:")
		for line := range strings.SplitSeq(f.Changes, "\n") {
			if line != "" {
				facts.WriteString("\n  " + untrustedtext.Field(line))
			}
		}
	}
	if facts.Len() > 0 {
		b.WriteString("\n\nFacts from Agent Overflow at the switch:")
		b.WriteString(facts.String())
	}
	return b.String()
}

func side(s Side) string {
	if s.Model == "" {
		return s.Provider
	}
	return s.Provider + " " + s.Model
}

func ask(a Ask) string {
	if a.Title == "" {
		return fmt.Sprintf("token %s (%s)", a.Token, a.ThreadID)
	}
	return fmt.Sprintf("token %s from %s (%s)", a.Token, untrustedtext.Field(a.Title), a.ThreadID)
}

func list[T any](b *strings.Builder, name string, items []T, line func(T) string) {
	if len(items) == 0 {
		return
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = line(item)
	}
	fmt.Fprintf(b, "\n- %s: %s", name, strings.Join(parts, ", "))
}
