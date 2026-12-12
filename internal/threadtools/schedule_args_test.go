package threadtools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// scheduleRefusal is how one input is refused: exactly message, or, for a
// refusal the shared argument decoder writes, a message containing
// fragment.
type scheduleRefusal struct {
	message  string
	fragment string
}

func refused(message string) *scheduleRefusal { return &scheduleRefusal{message: message} }

// decodeRefused is the shared argument decoder's refusal of field.
func decodeRefused(field string) *scheduleRefusal {
	return &scheduleRefusal{fragment: `"` + field + `"`}
}

// notAnObject is the shared argument decoder's refusal of arguments that
// are not one JSON object.
var notAnObject = &scheduleRefusal{fragment: "must be a JSON object"}

// check reports how err differs from the refusal, "" when it matches.
func (want *scheduleRefusal) check(err error) string {
	if err == nil {
		return "accepted"
	}
	code, message := publicMessage(err)
	switch {
	case code != CodeInvalidRequest:
		return fmt.Sprintf("refusal code %s (%q)", code, message)
	case want.message != "" && message != want.message:
		return fmt.Sprintf("refusal %q, want %q", message, want.message)
	case want.message == "" && !strings.Contains(message, want.fragment):
		return fmt.Sprintf("refusal %q does not contain %q", message, want.fragment)
	}
	return ""
}

// scheduleApp is the fake app with what the acceptance table also needs:
// a loop's next fire as the app reports it, refusals from the app, and the
// stops that reached it.
type scheduleApp struct {
	*fakeApp
	nextFire  int64
	remindErr error
	loopErr   error
	stops     []string
}

func newScheduleApp() *scheduleApp { return &scheduleApp{fakeApp: newFakeApp("Laptop")} }

func (a *scheduleApp) Remind(ctx context.Context, caller Caller, call RemindCall) (RequestAck, error) {
	if a.remindErr != nil {
		return RequestAck{}, a.remindErr
	}
	return a.fakeApp.Remind(ctx, caller, call)
}

func (a *scheduleApp) Loop(ctx context.Context, caller Caller, call LoopCall) (WakeState, error) {
	if a.loopErr != nil {
		return WakeState{}, a.loopErr
	}
	state, err := a.fakeApp.Loop(ctx, caller, call)
	state.NextFireAt = a.nextFire
	return state, err
}

func (a *scheduleApp) CancelWake(ctx context.Context, caller Caller, label, kind string) (WakeState, bool, error) {
	a.stops = append(a.stops, label+"/"+kind)
	return a.fakeApp.CancelWake(ctx, caller, label, kind)
}

// wantFields reports each of want's fields that result does not carry.
func wantFields(t *testing.T, what string, result, want map[string]any) {
	t.Helper()
	for key, value := range want {
		if result[key] != value {
			t.Errorf("%s: %s = %#v, want %#v", what, key, result[key], value)
		}
	}
}

// TestScheduleToolArgumentAcceptance is the acceptance table for
// thread_remind: every input either reaches the app as exactly one call
// with these values, a one-shot reminder or a loop, or is
// refused, and a refused input reaches nothing. A schedule field the call
// names must hold a value: explicit zero, empty, blank and null are
// refused beside the absent field they would otherwise pass for.
func TestScheduleToolArgumentAcceptance(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	at := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC).UnixMilli()
	longNote := strings.Repeat("n", MaxNoteRunes)
	tooLongNote := strings.Repeat("n", MaxNoteRunes+1)
	// Two bytes a rune, padded: the limits count runes after the trim.
	wideNote := strings.Repeat("é", MaxNoteRunes)
	tooWideNote := strings.Repeat("é", MaxNoteRunes+1)
	wideLabel := strings.Repeat("é", MaxWakeLabelRunes)
	tooWideLabel := strings.Repeat("é", MaxWakeLabelRunes+1)
	tooLongLabel := strings.Repeat("l", MaxWakeLabelRunes+1)

	const (
		exactlyOne0   = "Pass exactly one of after_seconds or at, to wake once, or every_seconds, to start a loop. This call passed 0."
		exactlyOne2   = "Pass exactly one of after_seconds or at, to wake once, or every_seconds, to start a loop. This call passed 2."
		exactlyOne3   = "Pass exactly one of after_seconds or at, to wake once, or every_seconds, to start a loop. This call passed 3."
		afterEmpty    = "after_seconds cannot be 0 or null; leave it out instead."
		atEmpty       = "at cannot be empty or null; leave it out instead."
		everyEmpty    = "every_seconds cannot be 0 or null; leave it out instead."
		remindNote    = "note is required: it is what the reminder tells you when it fires."
		noteTooLong   = "note must be at most 16000 characters."
		afterPositive = "after_seconds must be a positive number of seconds from now."
		atFormat      = "at must be an RFC 3339 timestamp with an offset, for example 2026-09-19T14:30:00Z."
		labelRequired = "label is required with every_seconds: it names the loop in thread_status and thread_cancel."
		labelOneShot  = "label names a loop and goes with every_seconds; a one-shot reminder is stopped by its token."
		labelTooLong  = "label must be at most 80 characters."
		everyRange    = "every_seconds must be between 60 and 2592000 (30 days): each fire is a turn."
	)

	type outcome struct {
		once  *RemindCall
		every *LoopCall
	}
	once := func(dueAt int64, note string) outcome {
		return outcome{once: &RemindCall{DueAtUnixMs: dueAt, Note: note}}
	}
	every := func(label, note string, seconds int) outcome {
		return outcome{every: &LoopCall{Label: label, Note: note, EverySeconds: seconds}}
	}
	remind := []struct {
		args    string
		refusal *scheduleRefusal
		want    outcome
	}{
		{args: `{"after_seconds":600,"note":"check"}`, want: once(now.Add(10*time.Minute).UnixMilli(), "check")},
		{args: `{"after_seconds":1,"note":"check"}`, want: once(now.Add(time.Second).UnixMilli(), "check")},
		{args: `{"at":"2026-09-20T09:00:00Z","note":"check"}`, want: once(at, "check")},
		{args: `{"at":"  2026-09-20T09:00:00Z  ","note":"check"}`, want: once(at, "check")},
		{args: `{"at":"2026-09-20T11:00:00+02:00","note":"check"}`, want: once(at, "check")},
		// A fractional time keeps its milliseconds; the reply shows whole
		// seconds.
		{args: `{"at":"2026-09-19T12:00:00.5Z","note":"check"}`, want: once(now.UnixMilli()+500, "check")},
		// A time already past and the epoch reach the app, which judges
		// the due time; the tool only parses it.
		{args: `{"at":"2020-01-01T00:00:00Z","note":"check"}`, want: once(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), "check")},
		{args: `{"at":"1970-01-01T00:00:00Z","note":"check"}`, want: once(0, "check")},
		// A relative time past the duration range wraps into the past;
		// the app judges it as it judges any due time.
		{args: `{"after_seconds":9300000000,"note":"check"}`, want: once(-7356924873710, "check")},
		{args: `{"after_seconds":60,"note":"  padded  "}`, want: once(now.Add(time.Minute).UnixMilli(), "padded")},
		{args: `{"after_seconds":60,"note":"` + longNote + `"}`, want: once(now.Add(time.Minute).UnixMilli(), longNote)},
		{args: `{"after_seconds":60,"note":"  ` + wideNote + `  "}`, want: once(now.Add(time.Minute).UnixMilli(), wideNote)},

		{args: `{"every_seconds":60,"label":"l","note":"n"}`, want: every("l", "n", 60)},
		{args: `{"every_seconds":60,"label":"  l  ","note":"  n  "}`, want: every("l", "n", 60)},
		{args: `{"every_seconds":2592000,"label":"l","note":"n"}`, want: every("l", "n", 2592000)},
		{args: `{"every_seconds":60,"label":"  ` + wideLabel + `  ","note":"n"}`, want: every(wideLabel, "n", 60)},
		{args: `{"every_seconds":60,"label":"l","note":"` + longNote + `"}`, want: every("l", longNote, 60)},
		{args: `{"every_seconds":60,"label":"l","note":"  ` + wideNote + `  "}`, want: every("l", wideNote, 60)},

		// A named schedule field that holds nothing is refused, even
		// beside another field that would choose a schedule.
		{args: `{"after_seconds":0,"note":"check"}`, refusal: refused(afterEmpty)},
		{args: `{"after_seconds":null,"note":"check"}`, refusal: refused(afterEmpty)},
		{args: `{"at":"","note":"check"}`, refusal: refused(atEmpty)},
		{args: `{"at":"   ","note":"check"}`, refusal: refused(atEmpty)},
		{args: `{"at":null,"note":"check"}`, refusal: refused(atEmpty)},
		{args: `{"every_seconds":0,"label":"l","note":"n"}`, refusal: refused(everyEmpty)},
		{args: `{"every_seconds":null,"label":"l","note":"n"}`, refusal: refused(everyEmpty)},
		{args: `{"after_seconds":0,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: refused(afterEmpty)},
		{args: `{"after_seconds":null,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: refused(afterEmpty)},
		{args: `{"after_seconds":60,"at":"","note":"check"}`, refusal: refused(atEmpty)},
		{args: `{"after_seconds":60,"at":"   ","note":"check"}`, refusal: refused(atEmpty)},
		{args: `{"after_seconds":60,"every_seconds":0,"note":"check"}`, refusal: refused(everyEmpty)},
		{args: `{"after_seconds":null,"at":null,"note":"check"}`, refusal: refused(afterEmpty)},
		// The empty fields are checked before the count.
		{args: `{"after_seconds":60,"at":"","every_seconds":60,"label":"l","note":"n"}`, refusal: refused(atEmpty)},

		{args: `{"note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"label":"l","note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"after_seconds":60,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: refused(exactlyOne2)},
		{args: `{"after_seconds":60,"at":"tomorrow","note":"check"}`, refusal: refused(exactlyOne2)},
		{args: `{"after_seconds":-5,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: refused(exactlyOne2)},
		{args: `{"after_seconds":60,"every_seconds":60,"label":"l","note":"n"}`, refusal: refused(exactlyOne2)},
		{args: `{"at":"2026-09-20T09:00:00Z","every_seconds":60,"label":"l","note":"n"}`, refusal: refused(exactlyOne2)},
		{args: `{"after_seconds":60,"at":"2026-09-20T09:00:00Z","every_seconds":60,"label":"l","note":"n"}`, refusal: refused(exactlyOne3)},
		// The decoder matches a field's key without case, and presence comes
		// from that one match.
		{args: `{"note":"check","AT":"2027-01-01T00:00:00Z","every_seconds":60,"label":"board"}`, refusal: refused(exactlyOne2)},
		{args: `{"note":"check","AFTER_SECONDS":60}`, want: once(now.Add(time.Minute).UnixMilli(), "check")},
		{args: `{"note":"check","after_seconds":60,"LABEL":"board"}`, refusal: refused(labelOneShot)},
		{args: `{"after_seconds":-5,"note":"check"}`, refusal: refused(afterPositive)},
		{args: `{"at":"tomorrow","note":"check"}`, refusal: refused(atFormat)},
		{args: `{"at":"2026-09-20T09:00:00","note":"check"}`, refusal: refused(atFormat)},

		// The label goes with every_seconds and only with it.
		{args: `{"every_seconds":60,"note":"n"}`, refusal: refused(labelRequired)},
		{args: `{"every_seconds":60,"label":"","note":"n"}`, refusal: refused(labelRequired)},
		{args: `{"every_seconds":60,"label":"   ","note":"n"}`, refusal: refused(labelRequired)},
		{args: `{"every_seconds":60,"label":null,"note":"n"}`, refusal: refused(labelRequired)},
		{args: `{"every_seconds":60,"label":"` + tooLongLabel + `","note":"n"}`, refusal: refused(labelTooLong)},
		{args: `{"every_seconds":60,"label":"  ` + tooWideLabel + `  ","note":"n"}`, refusal: refused(labelTooLong)},
		{args: `{"after_seconds":60,"label":"l","note":"check"}`, refusal: refused(labelOneShot)},
		{args: `{"after_seconds":60,"label":"","note":"check"}`, refusal: refused(labelOneShot)},
		{args: `{"at":"2026-09-20T09:00:00Z","label":null,"note":"check"}`, refusal: refused(labelOneShot)},
		// The label is checked before the interval.
		{args: `{"every_seconds":5,"note":"n"}`, refusal: refused(labelRequired)},
		{args: `{"every_seconds":59,"label":"l","note":"n"}`, refusal: refused(everyRange)},
		{args: `{"every_seconds":2592001,"label":"l","note":"n"}`, refusal: refused(everyRange)},
		{args: `{"every_seconds":-60,"label":"l","note":"n"}`, refusal: refused(everyRange)},

		{args: `{}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":""}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":"   "}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":null}`, refusal: refused(remindNote)},
		{args: `{"every_seconds":60,"label":"l"}`, refusal: refused(remindNote)},
		// The note is checked before the schedule.
		{args: `{"after_seconds":0,"note":""}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"at":"tomorrow","note":""}`, refusal: refused(remindNote)},
		{args: `{"every_seconds":0,"label":"","note":""}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":"` + tooLongNote + `"}`, refusal: refused(noteTooLong)},
		{args: `{"after_seconds":0,"note":"` + tooLongNote + `"}`, refusal: refused(noteTooLong)},
		{args: `{"after_seconds":60,"note":"  ` + tooWideNote + `  "}`, refusal: refused(noteTooLong)},
		{args: `{"every_seconds":0,"label":"l","note":"  ` + tooWideNote + `  "}`, refusal: refused(noteTooLong)},
		// The decoder refuses before any field is checked.
		{args: `{"after_seconds":"60","note":"check"}`, refusal: decodeRefused("after_seconds")},
		{args: `{"after_seconds":1.5,"note":"check"}`, refusal: decodeRefused("after_seconds")},
		{args: `{"at":20260920,"note":"check"}`, refusal: decodeRefused("at")},
		{args: `{"after_seconds":"60","note":""}`, refusal: decodeRefused("after_seconds")},
		{args: `{"every_seconds":"60","label":"l","note":"n"}`, refusal: decodeRefused("every_seconds")},
		{args: `{"every_seconds":60,"label":5,"note":"n"}`, refusal: decodeRefused("label")},
		{args: `{"every_seconds":60,"label":"l","note":"n","stop":true}`, refusal: decodeRefused("stop")},
		{args: `["after_seconds",60]`, refusal: notAnObject},
	}
	for _, tc := range remind {
		app := newScheduleApp()
		app.ack = RequestAck{RequestState: RequestState{Token: "tok-r", Kind: "remind", State: RequestAccepted}, Outcome: OutcomeBackgrounded}
		server := New(app)
		server.now = func() time.Time { return now }
		_, err := server.Call(context.Background(), localCaller(), "thread_remind", json.RawMessage(tc.args))
		if tc.refusal != nil {
			if problem := tc.refusal.check(err); problem != "" {
				t.Errorf("thread_remind %s: %s", clip(tc.args), problem)
			}
			if len(app.rem) != 0 || len(app.loops) != 0 {
				t.Errorf("thread_remind %s: a refused call reached the app: %s %s", clip(tc.args), clip(app.rem), clip(app.loops))
			}
			continue
		}
		if err != nil {
			t.Errorf("thread_remind %s: refused %v, want accepted", clip(tc.args), err)
			continue
		}
		switch {
		case tc.want.once != nil && (len(app.rem) != 1 || app.rem[0] != *tc.want.once || len(app.loops) != 0):
			t.Errorf("thread_remind %s: app got %s and %s, want one reminder %s", clip(tc.args), clip(app.rem), clip(app.loops), clip(*tc.want.once))
		case tc.want.every != nil && (len(app.loops) != 1 || app.loops[0] != *tc.want.every || len(app.rem) != 0):
			t.Errorf("thread_remind %s: app got %s and %s, want one loop %s", clip(tc.args), clip(app.rem), clip(app.loops), clip(*tc.want.every))
		}
	}

	// What an accepted call tells the model: the acknowledgement as the
	// app gave it, the due time and how to stop it.
	results := []struct {
		args string
		want map[string]any
	}{
		{`{"after_seconds":600,"note":"check"}`, map[string]any{
			"token": "tok-9", "kind": "remind", "state": "accepted", "outcome": "backgrounded", "notify": true, "revision": float64(7),
			"next_fire": "2026-09-19T12:10:00Z",
			"note":      "This thread will wake with that note at 2026-09-19T12:10:00Z (in 10m0s; server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-9.",
		}},
		{`{"at":"2020-01-01T00:00:00Z","note":"check"}`, map[string]any{
			"next_fire": "2020-01-01T00:00:00Z",
			"note":      "This thread will wake with that note at 2020-01-01T00:00:00Z (server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-9.",
		}},
		{`{"at":"2026-09-19T12:00:00.5Z","note":"check"}`, map[string]any{
			"next_fire": "2026-09-19T12:00:00Z",
			"note":      "This thread will wake with that note at 2026-09-19T12:00:00Z (server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-9.",
		}},
		{`{"every_seconds":3600,"label":"board","note":"check"}`, map[string]any{
			"kind": "loop", "label": "board", "state": "armed", "next_fire": "2026-09-19T13:00:00Z", "every_seconds": float64(3600),
			"note": `Loop "board" fires next at 2026-09-19T13:00:00Z and every 3600 seconds after, each fire a message in this thread. End your turn: the fire starts a new one. Stop it with thread_cancel label "board".`,
		}},
	}
	for _, tc := range results {
		app := newScheduleApp()
		app.nextFire = now.Add(time.Hour).UnixMilli()
		// No kind: the reply names it from the tool.
		app.ack = RequestAck{RequestState: RequestState{Token: "tok-9", State: RequestAccepted, Notify: true, Revision: 7}, Outcome: OutcomeBackgrounded}
		server := New(app)
		server.now = func() time.Time { return now }
		wantFields(t, "thread_remind "+tc.args, call(t, server, localCaller(), "thread_remind", tc.args), tc.want)
	}

	// A refusal from the app reaches the model as the app wrote it.
	for _, args := range []string{
		`{"after_seconds":60,"note":"check"}`,
		`{"every_seconds":60,"label":"l","note":"n"}`,
	} {
		app := newScheduleApp()
		app.remindErr = publicf(CodeInvalidRequest, "This thread is paused.")
		app.loopErr = app.remindErr
		if message := callErr(t, New(app), localCaller(), "thread_remind", args, CodeInvalidRequest); message != "This thread is paused." {
			t.Errorf("thread_remind %s: the app's refusal reached the model as %q", args, message)
		}
	}

	// A forwarded loop is refused before it reaches the app:
	// it schedules the calling thread on its own computer.
	app := newScheduleApp()
	_, err := New(app).CallForwarded(context.Background(), localCaller(), "thread_remind", json.RawMessage(`{"every_seconds":60,"label":"l","note":"n"}`))
	if problem := refused("A loop schedules the calling thread on its own computer and is not forwarded.").check(err); problem != "" {
		t.Errorf("forwarded loop: %s", problem)
	}
	if len(app.loops) != 0 {
		t.Errorf("a forwarded loop reached the app: %s", clip(app.loops))
	}

	// thread_loop is retired: a call to it is an unknown tool's refusal
	// and reaches nothing.
	app = newScheduleApp()
	_, err = New(app).Call(context.Background(), localCaller(), "thread_loop", json.RawMessage(`{"label":"l","note":"n","every_seconds":60}`))
	if problem := (&scheduleRefusal{fragment: `There is no tool named "thread_loop".`}).check(err); problem != "" {
		t.Errorf("thread_loop: %s", problem)
	}
	if len(app.loops) != 0 || len(app.stops) != 0 {
		t.Errorf("a thread_loop call reached the app: %s %v", clip(app.loops), app.stops)
	}
}

// TestALoopFromThreadRemindIsListedAndStoppedAsALoop: a loop that
// thread_remind registered is a loop wherever an agent reads it: the
// listing, the registration's result and thread_cancel's result. A watch
// keeps its kind, and thread_watch stop never stops a loop.
func TestALoopFromThreadRemindIsListedAndStoppedAsALoop(t *testing.T) {
	t.Parallel()
	app := newScheduleApp()
	app.wakes = []WakeState{{Kind: KindLoop, Label: "board", State: "armed"}, {Kind: KindWatch, Label: "feed", State: "armed"}}
	server := New(app)

	listing := call(t, server, localCaller(), "thread_status", `{}`)
	wakes, _ := listing["wakes"].([]any)
	var kinds []string
	for _, wake := range wakes {
		row, _ := wake.(map[string]any)
		kinds = append(kinds, fmt.Sprint(row["label"], "/", row["kind"]))
	}
	if got := strings.Join(kinds, ","); got != "board/loop,feed/watch" {
		t.Errorf("thread_status lists %q, want board/loop,feed/watch", got)
	}

	wantFields(t, "register", call(t, server, localCaller(), "thread_remind", `{"every_seconds":60,"label":"next","note":"n"}`),
		map[string]any{"kind": "loop", "label": "next"})

	for _, tc := range []struct {
		tool, args string
		want       map[string]any
	}{
		{"thread_cancel", `{"label":"board"}`, map[string]any{
			"label": "board", "kind": "loop", "state": "cancelled", "effect": EffectWakeCancelled,
			"note": "It will not fire or run again. A wake it already queued still arrives.",
		}},
		{"thread_cancel", `{"label":"feed"}`, map[string]any{"label": "feed", "kind": "watch", "state": "cancelled"}},
		{"thread_cancel", `{"label":"gone"}`, map[string]any{
			"label": "gone", "kind": nil, "state": "none", "effect": EffectNothing,
			"note": `This thread has no live loop or watch named "gone"; nothing was stopped. thread_status lists what it has.`,
		}},
	} {
		wantFields(t, tc.tool+" "+tc.args, call(t, server, localCaller(), tc.tool, tc.args), tc.want)
	}
	if got := strings.Join(app.stops, ","); got != "board/,feed/,gone/" {
		t.Errorf("stops %q, want each by label alone", got)
	}

	// thread_watch stop names only a watch: a loop under the label is not
	// stopped.
	app = newScheduleApp()
	app.wakes = []WakeState{{Kind: KindLoop, Label: "board", State: "armed"}}
	wantFields(t, "thread_watch stop", call(t, New(app), localCaller(), "thread_watch", `{"label":"board","stop":true}`), map[string]any{
		"label": "board", "kind": "watch", "state": "none",
		"note": `This thread has no live watch named "board"; nothing was stopped. thread_status lists what it has.`,
	})
	if app.wakes[0].State != "armed" {
		t.Error("thread_watch stop cancelled a loop")
	}
	if problem := refused("label is required: it names the loop or watch in thread_status and thread_cancel.").check(
		callErrRaw(New(app), "thread_watch", `{"label":"  ","stop":true}`)); problem != "" {
		t.Errorf("thread_watch with a blank label: %s", problem)
	}
}

// callErrRaw is the error one call returns, nil when it was accepted.
func callErrRaw(server *Server, tool, args string) error {
	_, err := server.Call(context.Background(), localCaller(), tool, json.RawMessage(args))
	return err
}

// TestRemindReadsTheClockOnceAScheduleIsChosen pins when thread_remind
// reads the server clock: never for a call refused before its schedule is
// chosen or for a loop, and once after a one-shot is chosen, whether or
// not that schedule then parses. The due time and the reply both come from
// that one reading.
func TestRemindReadsTheClockOnceAScheduleIsChosen(t *testing.T) {
	t.Parallel()
	first := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	const accepted = `{"after_seconds":600,"note":"check"}`
	for _, tc := range []struct {
		args     string
		reads    int
		accepted bool
	}{
		{args: `{"after_seconds":"60","note":"check"}`},
		{args: `{"after_seconds":60}`},
		{args: `{"after_seconds":60,"note":"` + strings.Repeat("n", MaxNoteRunes+1) + `"}`},
		{args: `{"note":"check"}`},
		{args: `{"after_seconds":60,"at":"2026-09-20T09:00:00Z","note":"check"}`},
		{args: `{"at":"","note":"check"}`},
		{args: `{"after_seconds":60,"label":"l","note":"check"}`},
		// A loop has no due time to resolve.
		{args: `{"every_seconds":60,"label":"l","note":"check"}`, accepted: true},
		{args: `{"at":"tomorrow","note":"check"}`, reads: 1},
		{args: `{"after_seconds":-5,"note":"check"}`, reads: 1},
		{args: `{"at":"2026-09-20T09:00:00Z","note":"check"}`, reads: 1, accepted: true},
		{args: accepted, reads: 1, accepted: true},
	} {
		app := newScheduleApp()
		app.ack = RequestAck{RequestState: RequestState{Token: "tok-c", Kind: "remind", State: RequestAccepted}, Outcome: OutcomeBackgrounded}
		server := New(app)
		reads := 0
		// Each read is an hour after the one before, so a second read
		// would show in the due time or the reply.
		server.now = func() time.Time {
			reads++
			return first.Add(time.Duration(reads-1) * time.Hour)
		}
		result, err := server.Call(context.Background(), localCaller(), "thread_remind", json.RawMessage(tc.args))
		if (err == nil) != tc.accepted {
			t.Errorf("thread_remind %s: error %v, want accepted %v", clip(tc.args), err, tc.accepted)
		}
		if reads != tc.reads {
			t.Errorf("thread_remind %s: the clock was read %d times, want %d", clip(tc.args), reads, tc.reads)
		}
		if tc.args != accepted || err != nil {
			continue
		}
		reply, ok := result.(ackResult)
		if !ok {
			t.Fatalf("thread_remind %s: reply %T, want ackResult", clip(tc.args), result)
		}
		if len(app.rem) != 1 || app.rem[0].DueAtUnixMs != first.Add(10*time.Minute).UnixMilli() ||
			!strings.Contains(reply.Note, "(in 10m0s; server now 2026-09-19T12:00:00Z)") {
			t.Errorf("thread_remind %s: due %s, reply %q; want both from the one reading", clip(tc.args), clip(app.rem), reply.Note)
		}
	}
}

// clip keeps a failure line readable when an input carries a long note.
func clip(value any) string {
	text := fmt.Sprint(value)
	if len(text) > 160 {
		return text[:160] + "…"
	}
	return text
}
