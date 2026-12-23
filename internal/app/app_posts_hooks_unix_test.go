//go:build unix

package app

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/triage"
)

// An agy main conversation's end whose fullyIdle is false pauses its posts
// turn only while a background agent of the thread runs: the end that
// follows the agent, within the same prompt as agy 1.5.32 runs the wake,
// is reminded once. With only a daemon command running, the end is
// reminded at once and the end after it is not. A missing fullyIdle is no
// pause. The pause is not the turn's check: a turn whose end after the
// wake brings no check is warned that the check did not arrive.
func TestAnAgyEndPausesForARunningSubagentOnly(t *testing.T) {
	t.Parallel()
	reminder := `{"decision":"continue","reason":` + quoteJSON(postsReminder) + `}`
	for name, tc := range map[string]struct {
		text   string
		gate   bool
		want   []string
		missed bool
	}{
		"a subagent runs":          {text: "hello, please launch a subagent", gate: true, want: []string{"", reminder}},
		"the last check is missed": {text: "hello, please launch a subagent, skip the last check", gate: true, want: []string{""}, missed: true},
		"only a daemon runs":       {text: "hello, please launch a daemon", gate: true, want: []string{reminder, ""}},
		"fullyIdle is unsaid":      {text: "hello, leave idle unsaid", want: []string{reminder}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAgyMemoryFixture(t)
			thread := f.thread(t, provider.RuntimeAuto)
			testAssistant(t, f.app, thread.ID)
			// The fake ends its turn once the launch it sent is a live
			// background row, as agy's next model call comes seconds
			// after it.
			gate := filepath.Join(f.state, "gate")
			if tc.gate {
				if err := syscall.Mkfifo(gate, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.sendThen(t, thread, tc.text, func() {
				if !tc.gate {
					return
				}
				waitfor.Until(t, "the live background launch", func() bool {
					n, err := f.app.store.CountLiveRunningBackgroundToolCalls(thread.ID)
					return err == nil && n > 0
				})
				if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
					t.Fatal(err)
				}
			})
			stops := readFakeAgyLines[fakeAgyStop](t, f.state, "stops.jsonl")
			if len(stops) != len(tc.want) {
				t.Fatalf("Stop runs %+v, want %d", stops, len(tc.want))
			}
			for i, want := range tc.want {
				if len(stops[i].Outputs) != 1 || stops[i].Outputs[0] != want {
					t.Fatalf("Stop run %d printed %q, want %q", i, stops[i].Outputs, want)
				}
			}
			// The fake never posts, so each turn ends flagged; the flag and
			// the warning are written after the turn's end.
			waitfor.Until(t, "the unposted flag", func() bool {
				stored, err := f.app.store.GetThread(thread.ID)
				return err == nil && stored.Attention != nil && stored.Attention.Reason == triage.UnpostedTurnReason
			})
			if tc.missed {
				waitfor.Until(t, "the missing-check warning", func() bool {
					return len(turnEndCheckWarnings(t, f.app, thread.ID)) > 0
				})
			}
			warnings := turnEndCheckWarnings(t, f.app, thread.ID)
			if tc.missed != (len(warnings) == 1) || len(warnings) > 1 {
				t.Fatalf("warnings %q, want one %v", warnings, tc.missed)
			}
			if tc.missed && !strings.HasPrefix(warnings[0], "Agent Overflow did not receive the turn-end check") {
				t.Fatalf("warning %q", warnings[0])
			}
		})
	}
}
