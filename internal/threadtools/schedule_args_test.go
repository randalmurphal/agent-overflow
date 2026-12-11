package threadtools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestScheduleToolArgumentAcceptance is the acceptance table for
// thread_remind and thread_loop: every input either reaches the app as
// exactly one call with these values or is refused with exactly this
// message, and a refused input reaches nothing. Explicit zero, empty, blank
// and null values sit beside absent ones, because the schedule fields tell
// "not passed" from "passed" only by their value.
func TestScheduleToolArgumentAcceptance(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	at := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC).UnixMilli()
	longNote := strings.Repeat("n", MaxNoteRunes)
	tooLongNote := strings.Repeat("n", MaxNoteRunes+1)
	longLabel := strings.Repeat("l", MaxWakeLabelRunes)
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
		refusal string
		want    RemindCall
	}{
		{args: `{"after_seconds":600,"note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(10 * time.Minute).UnixMilli(), Note: "check"}},
		{args: `{"after_seconds":1,"note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Second).UnixMilli(), Note: "check"}},
		{args: `{"at":"2026-09-20T09:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"at":"  2026-09-20T09:00:00Z  ","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"at":"2026-09-20T11:00:00+02:00","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		// A time already past and the epoch reach the app, which judges
		// the due time; the tool only parses it.
		{args: `{"at":"2020-01-01T00:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), Note: "check"}},
		{args: `{"at":"1970-01-01T00:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: 0, Note: "check"}},
		// Zero and empty count as not passed, so the other field decides.
		{args: `{"after_seconds":0,"at":"2026-09-20T09:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"after_seconds":60,"at":"","note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: "check"}},
		{args: `{"after_seconds":60,"at":"   ","note":"check"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: "check"}},
		{args: `{"after_seconds":null,"at":"2026-09-20T09:00:00Z","note":"check"}`, want: RemindCall{DueAtUnixMs: at, Note: "check"}},
		{args: `{"after_seconds":60,"note":"  padded  "}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: "padded"}},
		{args: `{"after_seconds":60,"note":"` + longNote + `"}`, want: RemindCall{DueAtUnixMs: now.Add(time.Minute).UnixMilli(), Note: longNote}},

		{args: `{"note":"check"}`, refusal: exactlyOne0},
		{args: `{"after_seconds":0,"note":"check"}`, refusal: exactlyOne0},
		{args: `{"at":"","note":"check"}`, refusal: exactlyOne0},
		{args: `{"at":"   ","note":"check"}`, refusal: exactlyOne0},
		{args: `{"after_seconds":0,"at":"","note":"check"}`, refusal: exactlyOne0},
		{args: `{"after_seconds":null,"at":null,"note":"check"}`, refusal: exactlyOne0},
		{args: `{"after_seconds":60,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: exactlyOne2},
		{args: `{"after_seconds":60,"at":"tomorrow","note":"check"}`, refusal: exactlyOne2},
		{args: `{"after_seconds":-5,"note":"check"}`, refusal: afterPositive},
		{args: `{"after_seconds":-5,"at":"2026-09-20T09:00:00Z","note":"check"}`, refusal: exactlyOne2},
		{args: `{"at":"tomorrow","note":"check"}`, refusal: atFormat},
		{args: `{"at":"2026-09-20T09:00:00","note":"check"}`, refusal: atFormat},
		{args: `{}`, refusal: remindNote},
		{args: `{"after_seconds":60}`, refusal: remindNote},
		{args: `{"after_seconds":60,"note":""}`, refusal: remindNote},
		{args: `{"after_seconds":60,"note":"   "}`, refusal: remindNote},
		{args: `{"after_seconds":60,"note":null}`, refusal: remindNote},
		// The note is checked before the schedule.
		{args: `{"after_seconds":0,"note":""}`, refusal: remindNote},
		{args: `{"after_seconds":60,"at":"tomorrow","note":""}`, refusal: remindNote},
		{args: `{"after_seconds":60,"note":"` + tooLongNote + `"}`, refusal: noteTooLong},
		{args: `{"after_seconds":0,"note":"` + tooLongNote + `"}`, refusal: noteTooLong},
		{args: `{"after_seconds":"60","note":"check"}`, refusal: `Argument "after_seconds" must be an integer. Check the tool schema.`},
		{args: `{"after_seconds":1.5,"note":"check"}`, refusal: `Argument "after_seconds" must be an integer. Check the tool schema.`},
		{args: `{"at":20260920,"note":"check"}`, refusal: `Argument "at" must be a string. Check the tool schema.`},
		{args: `{"every_seconds":60,"note":"check"}`, refusal: `Unknown argument "every_seconds". Use only fields listed in the tool schema.`},
		{args: `{"label":"l","after_seconds":60,"note":"check"}`, refusal: `Unknown argument "label". Use only fields listed in the tool schema.`},
		{args: `{"after_seconds":60,"note":"check","stop":true}`, refusal: `Unknown argument "stop". Use only fields listed in the tool schema.`},
	}
	for _, tc := range remind {
		app := newFakeApp("Laptop")
		app.ack = RequestAck{RequestState: RequestState{Token: "tok-r", Kind: "remind", State: RequestAccepted}, Outcome: OutcomeBackgrounded}
		server := New(app)
		server.now = func() time.Time { return now }
		_, err := server.Call(context.Background(), localCaller(), "thread_remind", json.RawMessage(tc.args))
		if tc.refusal != "" {
			if err == nil {
				t.Errorf("thread_remind %s: accepted, want refusal %q", clip(tc.args), tc.refusal)
				continue
			}
			if code, message := publicMessage(err); code != CodeInvalidRequest || message != tc.refusal {
				t.Errorf("thread_remind %s: refusal %s %q, want %q", clip(tc.args), code, message, tc.refusal)
			}
			if len(app.rem) != 0 {
				t.Errorf("thread_remind %s: a refused call reached the app: %+v", clip(tc.args), app.rem)
			}
			continue
		}
		if err != nil {
			t.Errorf("thread_remind %s: refused %v, want accepted", clip(tc.args), err)
			continue
		}
		if len(app.rem) != 1 || app.rem[0] != tc.want {
			t.Errorf("thread_remind %s: app got %+v, want one call %+v", clip(tc.args), clip(app.rem), tc.want)
		}
	}

	// What an accepted call tells the model: the due time and how to stop it.
	results := []struct {
		tool, args, nextFire, note string
	}{
		{"thread_remind", `{"after_seconds":600,"note":"check"}`, "2026-09-19T12:10:00Z",
			"This thread will wake with that note at 2026-09-19T12:10:00Z (in 10m0s; server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-r."},
		{"thread_remind", `{"at":"2020-01-01T00:00:00Z","note":"check"}`, "2020-01-01T00:00:00Z",
			"This thread will wake with that note at 2020-01-01T00:00:00Z (server now 2026-09-19T12:00:00Z). End your turn: the reminder starts a new one. Stop it with thread_cancel token tok-r."},
		{"thread_loop", `{"label":"board","note":"check","every_seconds":3600}`, "2026-09-19T13:00:00Z",
			`Loop "board" fires next at 2026-09-19T13:00:00Z and every 3600 seconds after, each fire a message in this thread. End your turn: the fire starts a new one. Stop it with thread_cancel label "board" or thread_loop stop.`},
	}
	for _, tc := range results {
		app := &nextFireApp{fakeApp: newFakeApp("Laptop"), nextFire: now.Add(time.Hour).UnixMilli()}
		app.ack = RequestAck{RequestState: RequestState{Token: "tok-r", Kind: "remind", State: RequestAccepted}, Outcome: OutcomeBackgrounded}
		server := New(app)
		server.now = func() time.Time { return now }
		result := call(t, server, localCaller(), tc.tool, tc.args)
		if result["next_fire"] != tc.nextFire || result["note"] != tc.note {
			t.Errorf("%s %s: next_fire %v, note %q; want %s, %q", tc.tool, tc.args, result["next_fire"], result["note"], tc.nextFire, tc.note)
		}
	}

	type loopOutcome struct {
		loop   *LoopCall
		cancel string // label of the stop that reached the app
	}
	loops := []struct {
		args    string
		refusal string
		want    loopOutcome
	}{
		{args: `{"label":"l","note":"n","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"  l  ","note":"  n  ","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"l","note":"n","every_seconds":2592000}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 2592000}}},
		{args: `{"label":"l","note":"n","every_seconds":60,"stop":false}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: "n", EverySeconds: 60}}},
		{args: `{"label":"` + longLabel + `","note":"n","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: longLabel, Note: "n", EverySeconds: 60}}},
		{args: `{"label":"l","note":"` + longNote + `","every_seconds":60}`, want: loopOutcome{loop: &LoopCall{Label: "l", Note: longNote, EverySeconds: 60}}},
		{args: `{"label":"l","stop":true}`, want: loopOutcome{cancel: "l"}},
		{args: `{"label":"  l  ","stop":true}`, want: loopOutcome{cancel: "l"}},
		{args: `{"label":"l","stop":true,"note":"","every_seconds":0}`, want: loopOutcome{cancel: "l"}},
		{args: `{"label":"l","stop":true,"note":null,"every_seconds":null}`, want: loopOutcome{cancel: "l"}},

		{args: `{"note":"n","every_seconds":60}`, refusal: labelRequired},
		{args: `{"label":"","note":"n","every_seconds":60}`, refusal: labelRequired},
		{args: `{"label":"   ","note":"n","every_seconds":60}`, refusal: labelRequired},
		{args: `{"label":"","stop":true}`, refusal: labelRequired},
		{args: `{"label":"` + tooLongLabel + `","note":"n","every_seconds":60}`, refusal: labelTooLong},
		// The label is checked before anything else, stop included.
		{args: `{"label":"","note":"","every_seconds":0}`, refusal: labelRequired},
		{args: `{"label":"l","stop":true,"note":"n"}`, refusal: stopOnlyLabel},
		{args: `{"label":"l","stop":true,"note":"   "}`, refusal: stopOnlyLabel},
		{args: `{"label":"l","stop":true,"every_seconds":60}`, refusal: stopOnlyLabel},
		{args: `{"label":"l","stop":true,"every_seconds":-1}`, refusal: stopOnlyLabel},
		{args: `{"label":"l","every_seconds":60}`, refusal: loopNote},
		{args: `{"label":"l","note":"","every_seconds":60}`, refusal: loopNote},
		{args: `{"label":"l","note":"   ","every_seconds":60}`, refusal: loopNote},
		{args: `{"label":"l","note":null,"every_seconds":60}`, refusal: loopNote},
		// The note is checked before the interval.
		{args: `{"label":"l","note":"","every_seconds":0}`, refusal: loopNote},
		{args: `{"label":"l","note":"` + tooLongNote + `","every_seconds":0}`, refusal: noteTooLong},
		{args: `{"label":"l","note":"n"}`, refusal: everyRequired},
		{args: `{"label":"l","note":"n","every_seconds":0}`, refusal: everyRequired},
		{args: `{"label":"l","note":"n","every_seconds":null}`, refusal: everyRequired},
		{args: `{"label":"l","note":"n","every_seconds":59}`, refusal: everyRange},
		{args: `{"label":"l","note":"n","every_seconds":-60}`, refusal: everyRange},
		{args: `{"label":"l","note":"n","every_seconds":2592001}`, refusal: everyRange},
		{args: `{"label":"l","note":"n","every_seconds":"60"}`, refusal: `Argument "every_seconds" must be an integer. Check the tool schema.`},
		{args: `{"label":"l","note":"n","every_seconds":60,"stop":"yes"}`, refusal: `Argument "stop" must be a boolean. Check the tool schema.`},
		{args: `{"label":"l","note":"n","after_seconds":60}`, refusal: `Unknown argument "after_seconds". Use only fields listed in the tool schema.`},
		{args: `{"label":"l","note":"n","every_seconds":60,"at":"2026-09-20T09:00:00Z"}`, refusal: `Unknown argument "at". Use only fields listed in the tool schema.`},
	}
	for _, tc := range loops {
		app := newFakeApp("Laptop")
		app.wakes = []WakeState{{Kind: KindLoop, Label: "l", State: "armed"}}
		server := New(app)
		_, err := server.Call(context.Background(), localCaller(), "thread_loop", json.RawMessage(tc.args))
		cancelled := ""
		if app.wakes[0].State == "cancelled" {
			cancelled = app.wakes[0].Label
		}
		if tc.refusal != "" {
			if err == nil {
				t.Errorf("thread_loop %s: accepted, want refusal %q", clip(tc.args), tc.refusal)
				continue
			}
			if code, message := publicMessage(err); code != CodeInvalidRequest || message != tc.refusal {
				t.Errorf("thread_loop %s: refusal %s %q, want %q", clip(tc.args), code, message, tc.refusal)
			}
			if len(app.loops) != 0 || cancelled != "" {
				t.Errorf("thread_loop %s: a refused call reached the app: loops %+v, cancelled %q", clip(tc.args), app.loops, cancelled)
			}
			continue
		}
		if err != nil {
			t.Errorf("thread_loop %s: refused %v, want accepted", clip(tc.args), err)
			continue
		}
		if tc.want.cancel != cancelled {
			t.Errorf("thread_loop %s: cancelled %q, want %q", clip(tc.args), cancelled, tc.want.cancel)
		}
		switch {
		case tc.want.loop == nil && len(app.loops) != 0:
			t.Errorf("thread_loop %s: registered %+v, want none", clip(tc.args), app.loops)
		case tc.want.loop != nil && (len(app.loops) != 1 || app.loops[0] != *tc.want.loop):
			t.Errorf("thread_loop %s: app got %+v, want one call %+v", clip(tc.args), clip(app.loops), *tc.want.loop)
		}
	}
}

// nextFireApp reports a loop's next fire as the app would, so the tool's
// rendering of it is part of what the acceptance table pins.
type nextFireApp struct {
	*fakeApp
	nextFire int64
}

func (a *nextFireApp) Loop(ctx context.Context, caller Caller, call LoopCall) (WakeState, error) {
	state, err := a.fakeApp.Loop(ctx, caller, call)
	state.NextFireAt = a.nextFire
	return state, err
}

// clip keeps a failure line readable when an input carries a long note.
func clip(value any) string {
	text := fmt.Sprint(value)
	if len(text) > 160 {
		return text[:160] + "…"
	}
	return text
}
