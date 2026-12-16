package sessionswitch

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// Facts past every bound, in the character JSON escapes into six bytes,
// encode within MaxEncodedBytes once Bound ran, and so does the block built
// from them.
func TestBoundFactsEncodeWithinMaxEncodedBytes(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("<", 4*MaxTextBytes)
	asks := func() []Ask {
		out := make([]Ask, 2*MaxListed)
		for i := range out {
			out[i] = Ask{Token: long, ThreadID: long, Title: long, DueAt: 1 << 50}
		}
		return out
	}
	f := Facts{Reminders: asks(), Awaiting: asks(), OpenToYou: asks(), SettledUnanswered: asks(), BackgroundEnded: 1 << 30,
		Changes: strings.Repeat("<", 4*MaxChangesBytes)}
	for range 2 * MaxListed {
		f.Workers = append(f.Workers, Thread{ID: long, Title: long})
		f.Wakes = append(f.Wakes, Wake{Label: long, Kind: long})
		f.OpenTasks = append(f.OpenTasks, long)
	}
	f.Bound()
	encoded, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > MaxEncodedBytes {
		t.Fatalf("bound facts encode to %d bytes, over MaxEncodedBytes %d", len(encoded), MaxEncodedBytes)
	}
	block := Block(Opening{ThreadID: "t", From: Side{Provider: "claude"}, To: Side{Provider: "codex"}, Facts: f})
	if len(block) > MaxEncodedBytes {
		t.Fatalf("the block of bound facts is %d bytes, over MaxEncodedBytes %d", len(block), MaxEncodedBytes)
	}
	t.Logf("worst case: facts %d bytes encoded, block %d bytes", len(encoded), len(block))
	if len(f.Workers) != MaxListed || len(f.Awaiting) != MaxListed || len(f.Workers[0].Title) != MaxTextBytes ||
		len(f.Awaiting[0].Token) != MaxIDBytes || len(f.Changes) != MaxChangesBytes {
		t.Fatalf("Bound left %d workers, %d awaiting, a title of %d bytes, a token of %d, changes of %d bytes",
			len(f.Workers), len(f.Awaiting), len(f.Workers[0].Title), len(f.Awaiting[0].Token), len(f.Changes))
	}
}

// The block lists every fact it was given, in its own line, and names both
// sides of the switch and the turns before it.
func TestTheBlockStatesEveryFact(t *testing.T) {
	t.Parallel()
	block := Block(Opening{ThreadID: "thread-1", From: Side{Provider: "claude", Model: "opus"}, To: Side{Provider: "codex", Model: "gpt"}, LastTurn: 7, ThreadTools: true, Facts: Facts{
		Workers:           []Thread{{ID: "w1", Title: "Builder"}},
		Wakes:             []Wake{{Label: "board", Kind: "loop"}},
		Reminders:         []Ask{{Token: "r1", DueAt: 0}},
		Awaiting:          []Ask{{Token: "a1", ThreadID: "t2", Title: "Reviewer"}},
		OpenToYou:         []Ask{{Token: "o1", ThreadID: "t3"}},
		SettledUnanswered: []Ask{{Token: "s1", ThreadID: "t4", Title: "Lead"}},
		BackgroundEnded:   2,
		OpenTasks:         []string{"wire it"},
		Changes:           " M a.go\n?? b.go\n",
	}})
	for _, want := range []string{
		"This thread started a new session: claude opus -> codex gpt.",
		"\n- Workers: \"Builder\" (w1)",
		"\n- Loops and watches: \"board\" (loop)",
		"\n- Reminders: token r1 due 1970-01-01T00:00:00Z",
		"\n- Answers you are waiting for: token a1 from \"Reviewer\" (t2)",
		"\n- Requests to you still open: token o1 (t3)",
		"\n- Requests you had read, now settled unanswered: token s1 from \"Lead\" (t4)",
		"\n- Background tasks ended with the previous session: 2",
		"\n- Open tasks of the previous session: \"wire it\"",
		"\n- Changed files in the workspace:\n  \" M a.go\"\n  \"?? b.go\"",
		"(id thread-1, turns 0-7)",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("the block lacks %q:\n%s", want, block)
		}
	}
	if empty := Block(Opening{ThreadID: "t", From: Side{Provider: "claude"}, To: Side{Provider: "codex"}}); strings.Contains(empty, "Facts from Agent Overflow") {
		t.Errorf("a block with no facts has a facts heading:\n%s", empty)
	}
}

// A session without the thread tools is not pointed at them: the block
// says the earlier turns are in this thread, with their range, and no
// more.
func TestTheBlockNamesThreadToolsOnlyWhenTheSessionHasThem(t *testing.T) {
	t.Parallel()
	block := Block(Opening{ThreadID: "thread-1", From: Side{Provider: "claude"}, To: Side{Provider: "codex"}, LastTurn: 7})
	if !strings.HasSuffix(block, "\n\nEarlier turns are in this thread (turns 0-7).") {
		t.Errorf("the block without thread tools ends:\n%s", block)
	}
	for _, tool := range []string{"thread_show", "thread_search", "thread-1"} {
		if strings.Contains(block, tool) {
			t.Errorf("the block without thread tools names %q:\n%s", tool, block)
		}
	}
}

// The block is the switch's record and then the line on the earlier
// turns; the record reads nothing a send decides, so the same switch words
// it the same with or without the thread tools.
func TestTheBlockIsTheRecordAndTheEarlierTurns(t *testing.T) {
	t.Parallel()
	opening := Opening{ThreadID: "thread-1", From: Side{Provider: "claude"}, To: Side{Provider: "codex"}, LastTurn: 7,
		Facts: Facts{OpenTasks: []string{"wire the parser"}}}
	record := Record(opening)
	for _, tools := range []bool{false, true} {
		o := opening
		o.ThreadTools = tools
		if Record(o) != record {
			t.Errorf("the record with thread tools %v:\n%s\nwant:\n%s", tools, Record(o), record)
		}
		if block := Block(o); !strings.HasPrefix(block, record+"\n\nEarlier turns are in this thread (") {
			t.Errorf("the block with thread tools %v:\n%s\nwant the record, then the earlier turns", tools, block)
		}
	}
	if strings.Contains(record, "Earlier turns") || !strings.Contains(record, "wire the parser") {
		t.Errorf("the record:\n%s\nwant the facts and no line on the earlier turns", record)
	}
}

// Bound counts UTF-8 bytes and cuts on a rune boundary: a title of
// three-byte characters keeps at most MaxTextBytes bytes, all whole.
func TestBoundCutsMultibyteTextToItsByteBound(t *testing.T) {
	t.Parallel()
	title := strings.Repeat("競", MaxTextBytes)
	f := Facts{Workers: []Thread{{ID: strings.Repeat("競", MaxIDBytes), Title: title}}}
	f.Bound()
	got := f.Workers[0]
	if len(got.Title) > MaxTextBytes || len(got.Title) < MaxTextBytes-2 || !utf8.ValidString(got.Title) {
		t.Errorf("bound title is %d bytes, valid %v; want at most %d, whole runes", len(got.Title), utf8.ValidString(got.Title), MaxTextBytes)
	}
	if len(got.ID) > MaxIDBytes || !utf8.ValidString(got.ID) {
		t.Errorf("bound id is %d bytes, valid %v; want at most %d, whole runes", len(got.ID), utf8.ValidString(got.ID), MaxIDBytes)
	}
}

// Carry puts the one-time facts of an opening nobody took ahead of the
// new ones, each once, adds the background count, and leaves the facts of
// the current state as read.
func TestCarryMergesTheOneTimeFacts(t *testing.T) {
	t.Parallel()
	untaken := Facts{
		OpenTasks:         []string{"old task", "shared task"},
		SettledUnanswered: []Ask{{Token: "s1"}, {Token: "s2"}},
		BackgroundEnded:   2,
		Workers:           []Thread{{ID: "stale"}},
		Changes:           "stale",
	}
	f := Facts{
		OpenTasks:         []string{"shared task", "new task"},
		SettledUnanswered: []Ask{{Token: "s2"}, {Token: "s3"}},
		BackgroundEnded:   1,
		Workers:           []Thread{{ID: "w1"}},
		Changes:           " M a.go",
	}
	f.Carry(untaken)
	if want := []string{"old task", "shared task", "new task"}; !reflect.DeepEqual(f.OpenTasks, want) {
		t.Errorf("open tasks = %q, want %q", f.OpenTasks, want)
	}
	if want := []Ask{{Token: "s1"}, {Token: "s2"}, {Token: "s3"}}; !reflect.DeepEqual(f.SettledUnanswered, want) {
		t.Errorf("settled = %+v, want %+v", f.SettledUnanswered, want)
	}
	if f.BackgroundEnded != 3 {
		t.Errorf("background ended = %d, want 3", f.BackgroundEnded)
	}
	if !reflect.DeepEqual(f.Workers, []Thread{{ID: "w1"}}) || f.Changes != " M a.go" {
		t.Errorf("carry changed the current state: workers %+v, changes %q", f.Workers, f.Changes)
	}
}
