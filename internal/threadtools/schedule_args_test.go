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
// thread_remind and thread_loop: every input either reaches the app as
// exactly one call with these values or is refused, and a refused input
// reaches nothing. Explicit zero, empty, blank and null values sit beside
// absent ones, because the schedule fields tell "not passed" from "passed"
// only by their value. The interval floor and ceiling are
// TestWakeIntervalsAreRefusedAtTheTool's.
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
		exactlyOne0   = "Pass exactly one of after_seconds or at. This call passed 0."
		exactlyOne2   = "Pass exactly one of after_seconds or at. This call passed 2."
		remindNote    = "note is required: it is what the reminder tells you when it fires."
		noteTooLong   = "note must be at most 16000 characters."
		afterPositive = "after_seconds must be a positive number of seconds from now."
		atFormat      = "at must be an RFC 3339 timestamp with an offset, for example 2026-09-19T14:30:00Z."
		labelRequired = "label is required: it names the loop or watch in thread_status and thread_cancel."
		labelTooLong  = "label must be at most 80 characters."
		stopOnlyLabel = "stop takes only the label."
		loopNote      = "note is required: it is what each fire tells you."
		everyRequired = "every_seconds is required: it is how often the loop fires."
		everyRange    = "every_seconds must be between 60 and 2592000 (30 days): each fire is a turn."
	)

	remind := []struct {
		args    string
		refusal *scheduleRefusal
		want    RemindCall
	}{
		{args: `{"after_seconds":600,"note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(10 * time.Minute).UnixMilli(), Note: "check"}},
		{args: `{"after_seconds":1,"note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Second).UnixMilli(), Note: "check"}},
		{args: `{"at":"2026-09-20T09:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"at":"  2026-09-20T09:00:00Z  ","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"at":"2026-09-20T11:00:00+02:00","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		// A fractional time keeps its milliseconds; the reply shows whole
		// seconds.
		{args: `{"at":"2026-09-19T12:00:00.5Z","note":"check"}`, want: RemindCall{DueAtUnixMs: now.UnixMilli() + 500, Note: "check"}},
		// A time already past and the epoch reach the app, which judges
		// the due time; the tool only parses it.
		{args: `{"at":"2020-01-01T00:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), Note: "check"}},
		{args: `{"at":"1970-01-01T00:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: 0, Note: "check"}},
		// A relative time past the duration range wraps into the past;
		// the app judges it as it judges any due time.
		{args: `{"after_seconds":9300000000,"note":"check"}`, want: RemindCall{DueAtUnixMs: -7356924873710, Note: "check"}},
		// Zero and empty count as not passed, so the other field decides.
		{args: `{"after_seconds":0,"at":"2026-09-20T09:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"after_seconds":60,"at":"","note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: "check"}},
		{args: `{"after_seconds":60,"at":"   ","note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: "check"}},
		{args: `{"after_seconds":null,"at":"2026-09-20T09:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"after_seconds":60,"note":"  padded  "}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: "padded"}},
		{args: `{"after_seconds":60,"note":"` + longNote + `"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: longNote}},
		{args: `{"after_seconds":60,"note":"  ` + wideNote + `  "}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: wideNote}},

		{args: `{"note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"after_seconds":0,"note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"at":"","note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"at":"   ","note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"after_seconds":0,"at":"","note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"after_seconds":null,"at":null,"note":"check"}`, refusal: refused(exactlyOne0)},
		{args: `{"after_seconds":60,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: refused(exactlyOne2)},
		{args: `{"after_seconds":60,"at":"tomorrow","note":"check"}`, refusal: refused(exactlyOne2)},
		{args: `{"after_seconds":-5,"note":"check"}`, refusal: refused(afterPositive)},
		{args: `{"after_seconds":-5,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: refused(exactlyOne2)},
		{args: `{"at":"tomorrow","note":"check"}`, refusal: refused(atFormat)},
		{args: `{"at":"2026-09-20T09:00:00","note":"check"}`, refusal: refused(atFormat)},
		{args: `{}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":""}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":"   "}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":null}`, refusal: refused(remindNote)},
		// The note is checked before the schedule.
		{args: `{"after_seconds":0,"note":""}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"at":"tomorrow","note":""}`, refusal: refused(remindNote)},
		{args: `{"after_seconds":60,"note":"` + tooLongNote + `"}`, refusal: refused(noteTooLong)},
		{args: `{"after_seconds":0,"note":"` + tooLongNote + `"}`, refusal: refused(noteTooLong)},
		{args: `{"after_seconds":60,"note":"  ` + tooWideNote + `  "}`, refusal: refused(noteTooLong)},
		// The decoder refuses before any field is checked.
		{args: `{"after_seconds":"60","note":"check"}`, refusal: decodeRefused("after_seconds")},
		{args: `{"after_seconds":1.5,"note":"check"}`, refusal: decodeRefused("after_seconds")},
		{args: `{"at":20260920,"note":"check"}`, refusal: decodeRefused("at")},
		{args: `{"after_seconds":"60","note":""}`, refusal: decodeRefused("after_seconds")},
		{args: `{"every_seconds":60,"note":"check"}`, refusal: decodeRefused("every_seconds")},
		{args: `{"label":"l","after_seconds":60,"note":"check"}`, refusal: decodeRefused("label")},
		{args: `{"after_seconds":60,"note":"check","stop":true}`, refusal: decodeRefused("stop")},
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
			if len(app.rem) != 0 {
				t.Errorf("thread_remind %s: a refused call reached the app: %s", clip(tc.args), clip(app.rem))
			}
			continue
		}
		if err != nil {
			t.Errorf("thread_remind %s: refused %v, want accepted", clip(tc.args), err)
			continue
		}
		if len(app.rem) != 1 || app.rem[0] != tc.want {
			t.Errorf("thread_remind %s: app got %s, want one call %s", clip(tc.args), clip(app.rem), clip(tc.want))
		}
	}

	// What an accepted call tells the model: the acknowledgement as the
	// app gave it, the due time and how to stop it.
	results := []struct {
		tool, args string
		want       map[string]any
	}{
		{"thread_remind", `{"after_seconds":600,"note":"check"}`, map[string]any{
			"token": "tok-9", "kind": "remind", "state": "accepted", "outcome": "backgrounded", "notify": true, "revision": float64(7),
			"next_fire": "2026-09-19T12:10:00Z",
			"note":      "This thread will wake with that note at 2026-09-19T12:10:00Z (in 10m0s; server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-9.",
		}},
		{"thread_remind", `{"at":"2020-01-01T00:00:00Z","note":"check"}`, map[string]any{
			"next_fire": "2020-01-01T00:00:00Z",
			"note":      "This thread will wake with that note at 2020-01-01T00:00:00Z (server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-9.",
		}},
		{"thread_remind", `{"at":"2026-09-19T12:00:00.5Z","note":"check"}`, map[string]any{
			"next_fire": "2026-09-19T12:00:00Z",
			"note":      "This thread will wake with that note at 2026-09-19T12:00:00Z (server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-9.",
		}},
		{"thread_loop", `{"label":"board","note":"check","every_seconds":3600}`, map[string]any{
			"kind": "loop", "label": "board", "state": "armed", "next_fire": "2026-09-19T13:00:00Z", "every_seconds": float64(3600),
			"note": `Loop "board" fires next at 2026-09-19T13:00:00Z and every 3600 seconds after, each fire a message in this thread. End your turn: the fire starts a new one. Stop it with thread_cancel label "board" or thread_loop stop.`,
		}},
	}
	for _, tc := range results {
		app := newScheduleApp()
		app.nextFire = now.Add(time.Hour).UnixMilli()
		// No kind: the reply names it from the tool.
		app.ack = RequestAck{RequestState: RequestState{Token: "tok-9", State: RequestAccepted, Notify: true, Revision: 7}, Outcome: OutcomeBackgrounded}
		server := New(app)
		server.now = func() time.Time { return now }
		wantFields(t, tc.tool+" "+tc.args, call(t, server, localCaller(), tc.tool, tc.args), tc.want)
	}

	// A refusal from the app reaches the model as the app wrote it.
	for _, tc := range []struct{ tool, args string }{
		{"thread_remind", `{"after_seconds":60,"note":"check"}`},
		{"thread_loop", `{"label":"l","note":"n","every_seconds":60}`},
	} {
		app := newScheduleApp()
		app.remindErr = publicf(CodeInvalidRequest, "This thread is paused.")
		app.loopErr = app.remindErr
		if message := callErr(t, New(app), localCaller(), tc.tool, tc.args, CodeInvalidRequest); message != "This thread is paused." {
			t.Errorf("%s: the app's refusal reached the model as %q", tc.tool, message)
		}
	}

	type loopOutcome struct {
		loop *LoopCall
		// stop is the label and kind of the stop that reached the app.
		stop string
	}
	loops := []struct {
		args    string
		refusal *scheduleRefusal
		want    loopOutcome
	}{
		{args: `{"label":"l","note":"n","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"  l  ","note":"  n  ","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"l","note":"n","every_seconds":2592000}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 2592000}}},
		{args: `{"label":"l","note":"n","every_seconds":60,"stop":false}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"l","note":"n","every_seconds":60,"stop":null}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"  ` + wideLabel + `  ","note":"n","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: wideLabel, Note: "n", EverySeconds: 60}}},
		{args: `{"label":"l","note":"` + longNote + `","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: longNote, EverySeconds: 60}}},
		{args: `{"label":"l","note":"  ` + wideNote + `  ","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: wideNote, EverySeconds: 60}}},
		{args: `{"label":"l","stop":true}`, want: loopOutcome{stop: "l/loop"}},
		{args: `{"label":"  l  ","stop":true}`, want: loopOutcome{stop: "l/loop"}},
		{args: `{"label":"l","stop":true,"note":"","every_seconds":0}`, want: loopOutcome{stop: "l/loop"}},
		{args: `{"label":"l","stop":true,"note":null,"every_seconds":null}`, want: loopOutcome{stop: "l/loop"}},

		{args: `{"note":"n","every_seconds":60}`, refusal: refused(labelRequired)},
		{args: `{"label":"","note":"n","every_seconds":60}`, refusal: refused(labelRequired)},
		{args: `{"label":"   ","note":"n","every_seconds":60}`, refusal: refused(labelRequired)},
		{args: `{"label":"","stop":true}`, refusal: refused(labelRequired)},
		{args: `{"label":"` + tooLongLabel + `","note":"n","every_seconds":60}`, refusal: refused(labelTooLong)},
		{args: `{"label":"  ` + tooWideLabel + `  ","note":"n","every_seconds":60}`, refusal: refused(labelTooLong)},
		// The label is checked before anything else, stop included.
		{args: `{"label":"","note":"","every_seconds":0}`, refusal: refused(labelRequired)},
		{args: `{"label":"` + tooLongLabel + `","stop":true,"note":"n"}`, refusal: refused(labelTooLong)},
		{args: `{"label":"l","stop":true,"note":"n"}`, refusal: refused(stopOnlyLabel)},
		{args: `{"label":"l","stop":true,"note":"   "}`, refusal: refused(stopOnlyLabel)},
		{args: `{"label":"l","stop":true,"every_seconds":60}`, refusal: refused(stopOnlyLabel)},
		{args: `{"label":"l","stop":true,"every_seconds":-1}`, refusal: refused(stopOnlyLabel)},
		{args: `{"label":"l","every_seconds":60}`, refusal: refused(loopNote)},
		{args: `{"label":"l","note":"","every_seconds":60}`, refusal: refused(loopNote)},
		{args: `{"label":"l","note":"   ","every_seconds":60}`, refusal: refused(loopNote)},
		{args: `{"label":"l","note":null,"every_seconds":60}`, refusal: refused(loopNote)},
		// The note is checked before the interval.
		{args: `{"label":"l","note":"","every_seconds":0}`, refusal: refused(loopNote)},
		{args: `{"label":"l","note":"` + tooLongNote + `","every_seconds":0}`, refusal: refused(noteTooLong)},
		{args: `{"label":"l","note":"  ` + tooWideNote + `  ","every_seconds":60}`, refusal: refused(noteTooLong)},
		{args: `{"label":"l","note":"n"}`, refusal: refused(everyRequired)},
		{args: `{"label":"l","note":"n","every_seconds":0}`, refusal: refused(everyRequired)},
		{args: `{"label":"l","note":"n","every_seconds":null}`, refusal: refused(everyRequired)},
		{args: `{"label":"l","note":"n","every_seconds":-60}`, refusal: refused(everyRange)},
		{args: `{"label":"l","note":"n","every_seconds":"60"}`, refusal: decodeRefused("every_seconds")},
		{args: `{"label":"l","note":"n","every_seconds":60,"stop":"yes"}`, refusal: decodeRefused("stop")},
		{args: `{"label":"l","note":"n","after_seconds":60}`, refusal: decodeRefused("after_seconds")},
		{args: `{"label":"l","note":"n","every_seconds":60,"at":"2026-09-20T09:00:00Z"}`, refusal: decodeRefused("at")},
		{args: `"l"`, refusal: notAnObject},
	}
	for _, tc := range loops {
		app := newScheduleApp()
		app.wakes = []WakeState{{Kind: KindWatch, Label: "l", State: "armed"}, {Kind: KindLoop, Label: "l", State: "armed"}}
		_, err := New(app).Call(context.Background(), localCaller(), "thread_loop", json.RawMessage(tc.args))
		stops := strings.Join(app.stops, ",")
		if tc.refusal != nil {
			if problem := tc.refusal.check(err); problem != "" {
				t.Errorf("thread_loop %s: %s", clip(tc.args), problem)
			}
			if len(app.loops) != 0 || stops != "" {
				t.Errorf("thread_loop %s: a refused call reached the app: loops %s, stops %q", clip(tc.args), clip(app.loops), stops)
			}
			continue
		}
		if err != nil {
			t.Errorf("thread_loop %s: refused %v, want accepted", clip(tc.args), err)
			continue
		}
		if stops != tc.want.stop {
			t.Errorf("thread_loop %s: stops %q, want %q", clip(tc.args), stops, tc.want.stop)
		}
		switch {
		case tc.want.loop == nil && len(app.loops) != 0:
			t.Errorf("thread_loop %s: registered %s, want none", clip(tc.args), clip(app.loops))
		case tc.want.loop != nil && (len(app.loops) != 1 || app.loops[0] != *tc.want.loop):
			t.Errorf("thread_loop %s: app got %s, want one call %s", clip(tc.args), clip(app.loops), clip(*tc.want.loop))
		}
	}

	// A stop cancels the loop under the label, never a watch under the
	// same label, and says when there was nothing to stop.
	for _, tc := range []struct {
		name  string
		wakes []WakeState
		want  map[string]any
	}{
		{"a loop beside a watch", []WakeState{{Kind: KindWatch, Label: "l", State: "armed"}, {Kind: KindLoop, Label: "l", State: "armed"}}, map[string]any{
			"label": "l", "kind": "loop", "state": "cancelled", "effect": EffectWakeCancelled,
			"note": "It will not fire or run again. A wake it already queued still arrives.",
		}},
		{"only a watch", []WakeState{{Kind: KindWatch, Label: "l", State: "armed"}}, map[string]any{
			"label": "l", "kind": "loop", "state": "none", "effect": EffectNothing,
			"note": `This thread has no live loop named "l"; nothing was stopped. thread_status lists what it has.`,
		}},
	} {
		app := newScheduleApp()
		app.wakes = tc.wakes
		wantFields(t, "stop with "+tc.name, call(t, New(app), localCaller(), "thread_loop", `{"label":"l","stop":true}`), tc.want)
		if app.wakes[0].State != "armed" {
			t.Errorf("stop with %s: the watch was cancelled", tc.name)
		}
	}

	// A forwarded thread_loop is refused before its arguments are read: a
	// label of the wrong type would be the decoder's refusal.
	app := newScheduleApp()
	_, err := New(app).CallForwarded(context.Background(), localCaller(), "thread_loop", json.RawMessage(`{"label":5}`))
	if problem := refused("thread_loop schedules the calling thread on its own computer and is not forwarded.").check(err); problem != "" {
		t.Errorf("forwarded thread_loop: %s", problem)
	}
	if len(app.loops) != 0 || len(app.stops) != 0 {
		t.Errorf("a forwarded thread_loop reached the app: %s %v", clip(app.loops), app.stops)
	}
}

// TestRemindReadsTheClockOnceAScheduleIsChosen pins when thread_remind
// reads the server clock: never for a call refused before its schedule is
// chosen, and once after, whether or not that schedule then parses. The due
// time and the reply both come from that one reading.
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
