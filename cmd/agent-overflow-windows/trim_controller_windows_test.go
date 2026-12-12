//go:build windows

package main

// The trim controller on the real webview: the launcher's own wiring
// (attachTrimController, the same window events) with short delays, its log
// lines written through log.Printf as in production, and every native call
// and window event observed by the harness so each line can be checked
// against the request it reports.

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

const (
	controllerLowDelay     = 2 * time.Second
	controllerSuspendDelay = 2 * time.Second
)

type observedCall struct {
	Seq   int       `json:"order"`
	Kind  string    `json:"kind"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Err   string    `json:"err,omitempty"`
}

type observedEvent struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// recordingActions is wailsWebviewTrimActions with each native request
// timed. The controller serializes requests under its applyMu, so calls are
// recorded in request order.
type recordingActions struct {
	inner wailsWebviewTrimActions
	mu    sync.Mutex
	calls []observedCall
}

func (r *recordingActions) record(kind string, start time.Time, err error) {
	end := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	c := observedCall{Seq: len(r.calls) + 1, Kind: kind, Start: start, End: end}
	if err != nil {
		c.Err = err.Error()
	}
	r.calls = append(r.calls, c)
}

func (r *recordingActions) SuspendWebview() {
	s := time.Now()
	r.inner.SuspendWebview()
	r.record("suspend", s, nil)
}

func (r *recordingActions) ResumeWebview() {
	s := time.Now()
	r.inner.ResumeWebview()
	r.record("resume", s, nil)
}

func (r *recordingActions) SetMemoryUsageTargetLevel(low bool) error {
	s := time.Now()
	err := r.inner.SetMemoryUsageTargetLevel(low)
	kind := "NORMAL"
	if low {
		kind = "LOW"
	}
	r.record(kind, s, err)
	return err
}

func (r *recordingActions) IsFocused() bool   { return r.inner.IsFocused() }
func (r *recordingActions) IsMinimised() bool { return r.inner.IsMinimised() }

func (r *recordingActions) count(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c.Kind == kind {
			n++
		}
	}
	return n
}

func (r *recordingActions) snapshot() []observedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]observedCall(nil), r.calls...)
}

var trimLineRE = regexp.MustCompile(`^(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}) webview trim: #(\d+) (asked for LOW memory target|asked for NORMAL memory target|asked to suspend|asked to resume) at (\S+?)(, failed: .*)?$`)

var trimLineKinds = map[string]string{
	"asked for LOW memory target":    "LOW",
	"asked for NORMAL memory target": "NORMAL",
	"asked to suspend":               "suspend",
	"asked to resume":                "resume",
}

type trimLine struct {
	Raw      string    `json:"raw"`
	FileLine int       `json:"fileLine"`
	Seq      int       `json:"seq"`
	Kind     string    `json:"kind"`
	Stamp    time.Time `json:"stamp"`
	Prefix   time.Time `json:"prefix"`
	Failed   string    `json:"failed,omitempty"`
	// StampMinusCallStartMs is the stamp minus the harness's time at the
	// start of the matching native call; the stamp is truncated to the
	// millisecond, so a stamp taken just before the call reads 0 to -1 ms.
	StampMinusCallStartMs float64 `json:"stampMinusCallStartMs"`
	CallDurationMs        float64 `json:"callDurationMs"`
	Trigger               string  `json:"trigger"`
	StampMinusTriggerMs   float64 `json:"stampMinusTriggerMs"`
	PrefixMinusStampMs    float64 `json:"prefixMinusStampMs"`
	MatchesCall           bool    `json:"matchesCall"`
}

type controllerReport struct {
	Reps           int             `json:"reps"`
	DurationMs     float64         `json:"durationMs"`
	Steps          []observedEvent `json:"harnessSteps"`
	Events         []observedEvent `json:"windowEvents"`
	Calls          []observedCall  `json:"nativeCalls"`
	Lines          []trimLine      `json:"lines"`
	Counts         map[string]int  `json:"lineCounts"`
	CallCounts     map[string]int  `json:"callCounts"`
	SeqContiguous  bool            `json:"seqContiguousFrom1"`
	FileInSeqOrder bool            `json:"fileOrderMatchesSeq"`
	Problems       []string        `json:"problems"`
}

// runControllerSequence drives the controller through unfocus (LOW), focus
// (NORMAL), minimise (suspend) and restore (resume) reps times.
func runControllerSequence(t *testing.T, p *probe, out string, reps int) {
	logPath := filepath.Join(out, "launcher.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(io.MultiWriter(os.Stderr, logFile))
	log.SetFlags(log.LstdFlags) // the launcher never changes the default flags
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		_ = logFile.Close()
	}()

	rec := &recordingActions{inner: wailsWebviewTrimActions{w: p.main}}
	var evMu sync.Mutex
	var winEvents []observedEvent
	for name, ev := range map[string]events.WindowEventType{
		"WindowMinimise":    events.Windows.WindowMinimise,
		"WindowUnMinimise":  events.Windows.WindowUnMinimise,
		"WindowInactive":    events.Windows.WindowInactive,
		"WindowActive":      events.Windows.WindowActive,
		"WindowClickActive": events.Windows.WindowClickActive,
	} {
		name := name
		p.main.OnWindowEvent(ev, func(*application.WindowEvent) {
			at := time.Now()
			evMu.Lock()
			winEvents = append(winEvents, observedEvent{Name: name, At: at})
			evMu.Unlock()
		})
	}
	var steps []observedEvent
	step := func(name string, f func()) {
		steps = append(steps, observedEvent{Name: name, At: time.Now()})
		f()
	}
	var problems []string
	waitCall := func(kind string, n int, within time.Duration, why string) {
		deadline := time.Now().Add(within)
		for rec.count(kind) < n {
			if time.Now().After(deadline) {
				problems = append(problems, fmt.Sprintf("no %s request within %s after %s (have %d, want %d)", kind, within, why, rec.count(kind), n))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Start focused and at NORMAL so the first unfocus arms LOW.
	p.main.Focus()
	time.Sleep(time.Second)
	started := time.Now()
	stop := attachTrimController(p.main, rec, controllerSuspendDelay, controllerLowDelay, log.Printf)
	for rep := 1; rep <= reps; rep++ {
		step(fmt.Sprintf("rep%d unfocus", rep), func() { p.thief.Focus() })
		waitCall("LOW", rep, controllerLowDelay+8*time.Second, fmt.Sprintf("rep %d unfocus", rep))
		time.Sleep(time.Second)
		step(fmt.Sprintf("rep%d focus", rep), func() { p.main.Focus() })
		waitCall("NORMAL", rep, 5*time.Second, fmt.Sprintf("rep %d focus", rep))
		time.Sleep(time.Second)
		step(fmt.Sprintf("rep%d minimise", rep), func() { p.main.Minimise() })
		waitCall("suspend", rep, controllerSuspendDelay+8*time.Second, fmt.Sprintf("rep %d minimise", rep))
		time.Sleep(time.Second)
		step(fmt.Sprintf("rep%d unminimise", rep), func() { p.main.UnMinimise() })
		waitCall("resume", rep, 5*time.Second, fmt.Sprintf("rep %d unminimise", rep))
		time.Sleep(1500 * time.Millisecond)
		step(fmt.Sprintf("rep%d settled focused=%v", rep, p.main.IsFocused()), func() {})
	}
	stop()
	elapsed := time.Since(started)
	time.Sleep(500 * time.Millisecond) // timers already stopped; let in-flight lines land
	if err := logFile.Sync(); err != nil {
		t.Errorf("sync launcher.log: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	evMu.Lock()
	report := controllerReport{Reps: reps, DurationMs: float64(elapsed.Milliseconds()), Steps: steps, Events: append([]observedEvent(nil), winEvents...),
		Calls: rec.snapshot(), Counts: map[string]int{}, CallCounts: map[string]int{}}
	evMu.Unlock()
	sort.Slice(report.Events, func(i, j int) bool { return report.Events[i].At.Before(report.Events[j].At) })
	for _, c := range report.Calls {
		report.CallCounts[c.Kind]++
	}
	for i, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimRight(l, "\r")
		if !strings.Contains(l, "webview trim: ") {
			continue
		}
		m := trimLineRE.FindStringSubmatch(l)
		if m == nil {
			problems = append(problems, "unparsed trim line: "+l)
			continue
		}
		seq, _ := strconv.Atoi(m[2])
		stamp, err := time.Parse("2006-01-02T15:04:05.000Z07:00", m[4])
		if err != nil {
			problems = append(problems, fmt.Sprintf("bad stamp in %q: %v", l, err))
		}
		prefix, err := time.ParseInLocation("2006/01/02 15:04:05", m[1], time.Local)
		if err != nil {
			problems = append(problems, fmt.Sprintf("bad prefix in %q: %v", l, err))
		}
		line := trimLine{Raw: l, FileLine: i + 1, Seq: seq, Kind: trimLineKinds[m[3]], Stamp: stamp, Prefix: prefix,
			Failed: strings.TrimPrefix(m[5], ", failed: ")}
		line.PrefixMinusStampMs = float64(prefix.Sub(stamp).Microseconds()) / 1000
		report.Counts[line.Kind]++
		report.Lines = append(report.Lines, line)
	}

	report.FileInSeqOrder = true
	for i := 1; i < len(report.Lines); i++ {
		if report.Lines[i].Seq <= report.Lines[i-1].Seq {
			report.FileInSeqOrder = false
		}
	}
	bySeq := append([]trimLine(nil), report.Lines...)
	sort.Slice(bySeq, func(i, j int) bool { return bySeq[i].Seq < bySeq[j].Seq })
	report.SeqContiguous = true
	for i, l := range bySeq {
		if l.Seq != i+1 {
			report.SeqContiguous = false
			problems = append(problems, fmt.Sprintf("sequence gap or duplicate: position %d holds #%d", i+1, l.Seq))
			break
		}
	}
	if len(bySeq) != len(report.Calls) {
		problems = append(problems, fmt.Sprintf("%d trim lines for %d native requests the harness observed", len(bySeq), len(report.Calls)))
	}
	triggerFor := map[string][]string{
		"LOW":     {"WindowInactive"},
		"NORMAL":  {"WindowActive", "WindowClickActive", "WindowUnMinimise"},
		"suspend": {"WindowMinimise"},
		"resume":  {"WindowUnMinimise"},
	}
	for i := range bySeq {
		l := &bySeq[i]
		if i >= len(report.Calls) {
			problems = append(problems, fmt.Sprintf("line #%d has no observed native request", l.Seq))
			continue
		}
		c := report.Calls[i]
		l.MatchesCall = c.Kind == l.Kind && (c.Err == "") == (l.Failed == "")
		if !l.MatchesCall {
			problems = append(problems, fmt.Sprintf("line #%d says %s (failed %q) but request %d was %s (err %q)", l.Seq, l.Kind, l.Failed, c.Seq, c.Kind, c.Err))
		}
		l.StampMinusCallStartMs = float64(l.Stamp.Sub(c.Start).Microseconds()) / 1000
		l.CallDurationMs = float64(c.End.Sub(c.Start).Microseconds()) / 1000
		var trig *observedEvent
		for j := range report.Events {
			e := &report.Events[j]
			if e.At.After(c.Start) {
				break
			}
			for _, name := range triggerFor[l.Kind] {
				if e.Name == name {
					trig = e
				}
			}
		}
		if trig != nil {
			l.Trigger = trig.Name
			l.StampMinusTriggerMs = float64(l.Stamp.Sub(trig.At).Microseconds()) / 1000
		}
	}
	report.Lines = bySeq
	report.Problems = problems
	writeJSON(t, filepath.Join(out, "controller-report.json"), report)

	var b strings.Builder
	fmt.Fprintf(&b, "# Trim controller on the real webview\n\n%d repetitions in %.1f s; delays LOW %s, suspend %s.\n\n", reps, elapsed.Seconds(), controllerLowDelay, controllerSuspendDelay)
	fmt.Fprintf(&b, "- line counts %v; native requests observed %v\n- sequence numbers contiguous from 1: %v; file order matches sequence order: %v\n- problems: %d\n\n", report.Counts, report.CallCounts, report.SeqContiguous, report.FileInSeqOrder, len(problems))
	for _, pr := range problems {
		fmt.Fprintf(&b, "  - %s\n", pr)
	}
	b.WriteString("| # | kind | stamp | stamp − call start ms | call ms | trigger | stamp − trigger ms | prefix − stamp ms | matches |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, l := range report.Lines {
		fmt.Fprintf(&b, "| %d | %s | %s | %.3f | %.3f | %s | %.1f | %.1f | %v |\n", l.Seq, l.Kind, l.Stamp.Format("15:04:05.000"), l.StampMinusCallStartMs, l.CallDurationMs, l.Trigger, l.StampMinusTriggerMs, l.PrefixMinusStampMs, l.MatchesCall)
	}
	b.WriteString("\n## Log lines, verbatim\n\n```\n")
	for _, l := range report.Lines {
		b.WriteString(l.Raw + "\n")
	}
	b.WriteString("```\n\n## Harness steps and window events\n\n")
	all := append(append([]observedEvent(nil), report.Steps...), report.Events...)
	sort.Slice(all, func(i, j int) bool { return all[i].At.Before(all[j].At) })
	for _, e := range all {
		fmt.Fprintf(&b, "- %s %s\n", e.At.UTC().Format("15:04:05.000000"), e.Name)
	}
	if err := os.WriteFile(filepath.Join(out, "controller-report.md"), []byte(b.String()), 0o644); err != nil {
		t.Errorf("write controller-report.md: %v", err)
	}
	t.Logf("controller report:\n%s", b.String())
	js, _ := json.Marshal(report.Calls)
	t.Logf("native calls: %s", js)
	for _, pr := range problems {
		t.Errorf("trim controller: %s", pr)
	}
}
