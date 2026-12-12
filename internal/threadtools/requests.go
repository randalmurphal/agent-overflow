package threadtools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"
)

// thread_reply, thread_status, thread_cancel and thread_remind: the four
// tools that work on requests rather than on threads.

type replyArgs struct {
	Token    string   `json:"token"`
	Text     string   `json:"text"`
	Decision string   `json:"decision"`
	Answers  []string `json:"answers"`
}

type replyResult struct {
	Token          string `json:"token"`
	Accepted       bool   `json:"accepted"`
	State          string `json:"state"`
	Revision       int64  `json:"revision"`
	Late           bool   `json:"late,omitempty"`
	SourceThreadID string `json:"source_thread_id,omitempty"`
	SourceComputer string `json:"source_computer,omitempty"`
	// Prompt marks an answer to a worker's question or approval.
	Prompt bool   `json:"prompt,omitempty"`
	Note   string `json:"note,omitempty"`
}

func (c *session) reply(ctx context.Context, raw json.RawMessage) (any, error) {
	var args replyArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	token := trim(args.Token)
	if token == "" {
		return nil, invalidf("token is required. It is in the \"Agent request\" footer of the message you are answering.")
	}
	text := trim(args.Text)
	if err := checkText(text, "text"); err != nil {
		return nil, err
	}
	decision := trim(args.Decision)
	switch decision {
	case "", DecisionAllow, DecisionDeny:
	default:
		return nil, invalidf("decision is allow or deny.")
	}
	if len(args.Answers) > MaxReplyAnswers {
		return nil, invalidf("answers holds at most %d answers, one per question.", MaxReplyAnswers)
	}
	answers := make([]string, 0, len(args.Answers))
	for _, answer := range args.Answers {
		answer = trim(answer)
		if err := checkText(answer, "each answer"); err != nil {
			return nil, err
		}
		answers = append(answers, answer)
	}
	ack, err := c.app.Reply(ctx, c.caller, ReplyCall{Token: token, Text: text, Decision: decision, Answers: answers})
	if err != nil {
		return nil, err
	}
	result := replyResult{
		Token: ack.Token, Accepted: ack.Accepted, State: ack.State, Revision: ack.Revision,
		Late: ack.Late, SourceThreadID: ack.SourceThreadID, SourceComputer: ack.SourceComputer,
		Prompt: ack.Prompt,
	}
	switch {
	case ack.Prompt && !ack.Accepted:
		result.Note = "You already answered that worker's prompt; the earlier answer stands."
	case ack.Prompt:
		result.Note = "Your answer reached the worker's open prompt, and it carries on from there."
	case !ack.Accepted:
		result.Note = "This token was already answered with the same text; the earlier reply stands. Reply once per token."
	case ack.Late:
		result.Note = "Your turn had already ended and the sender was told so. This reply still reaches it as a follow-up."
	default:
		result.Note = "Delivered to the sender's request record. It reaches the sender even if its computer is unreachable right now."
	}
	return result, nil
}

type statusArgs struct {
	Tokens        []string `json:"tokens"`
	ThreadIDs     []string `json:"thread_ids"`
	WaitSeconds   *int     `json:"wait_seconds"`
	AfterRevision int64    `json:"after_revision"`
	MaxBytes      int      `json:"max_bytes"`
	ToFile        bool     `json:"to_file"`
	Cursor        string   `json:"cursor"`
}

type statusResult struct {
	Requests []RequestState `json:"requests,omitempty"`
	// Wakes is the caller's loops and watches, on the first page of a
	// listing only.
	Wakes   []WakeState   `json:"wakes,omitempty"`
	Threads []ThreadState `json:"threads,omitempty"`
	// Errors names each computer a thread_ids wait could not read.
	Errors   []errorRow  `json:"errors,omitempty"`
	WokeOn   string      `json:"woke_on,omitempty"`
	TimedOut bool        `json:"timed_out,omitempty"`
	More     bool        `json:"more,omitempty"`
	Cursor   string      `json:"cursor,omitempty"`
	File     *ExportFile `json:"file,omitempty"`
	Note     string      `json:"note,omitempty"`
}

func (c *session) status(ctx context.Context, raw json.RawMessage) (any, error) {
	var args statusArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	if len(args.Tokens) > 0 && len(args.ThreadIDs) > 0 {
		return nil, invalidf("Pass tokens or thread_ids, not both: one waits on requests you made, the other on threads' live state.")
	}
	if len(args.Tokens) > MaxStatusTokens || len(args.ThreadIDs) > MaxStatusTokens {
		return nil, invalidf("At most %d tokens or thread ids per call.", MaxStatusTokens)
	}
	wait, err := c.waitSeconds(args.WaitSeconds, 0)
	if err != nil {
		return nil, err
	}
	budget, err := showBudget(args.MaxBytes)
	if err != nil {
		return nil, err
	}
	if args.ToFile && len(args.Tokens) != 1 {
		return nil, invalidf("to_file writes one request's whole answer, so it needs exactly one token.")
	}

	// The cursor is decoded in the branch that minted it: a listing page
	// and an answer page are different cursors, and one is not the other.
	switch {
	case len(args.Tokens) > 0:
		page, err := decodeCursor(args.Cursor, cursorStatus)
		if err != nil {
			return nil, err
		}
		return c.statusTokens(ctx, args, wait, budget, page)
	case len(args.ThreadIDs) > 0:
		return c.statusThreads(ctx, args, wait)
	default:
		return c.listRequests(ctx, args.Cursor, budget)
	}
}

func (c *session) statusTokens(ctx context.Context, args statusArgs, wait, budget int, page cursor) (any, error) {
	tokens := make([]string, 0, len(args.Tokens))
	for _, token := range args.Tokens {
		token = trim(token)
		if token == "" {
			return nil, invalidf("A token cannot be blank. Take tokens from a spawn, send, ask or reminder result, or list them with thread_status and no arguments.")
		}
		tokens = append(tokens, token)
	}
	if duplicate, found := dedupe(tokens); found {
		return nil, invalidf("token %s is listed twice. Each token may appear once per call.", duplicate)
	}
	report, err := c.app.RequestStates(ctx, c.caller, StatusCall{Tokens: tokens, WaitSeconds: wait, AfterRevision: args.AfterRevision, ToFile: args.ToFile})
	if err != nil {
		return nil, err
	}
	if report.File != nil {
		return statusResult{File: report.File, Note: "The whole answer was written to that path. Read it with your own file tools."}, nil
	}
	// Clone before stamping and clipping: the rows belong to the app and
	// a later read of the same request must still see the whole answer.
	result := statusResult{Requests: slices.Clone(report.Requests), WokeOn: report.WokeOn, TimedOut: report.TimedOut && wait > 0}
	c.stampRequests(result.Requests)
	clipped := clipAnswers(result.Requests, budget, page, tokens)
	if clipped != "" {
		if len(tokens) == 1 {
			encoded, err := encodeCursor(cursor{Kind: cursorStatus, Token: clipped, Offset: page.Offset + int64(len(result.Requests[0].Answer))})
			if err != nil {
				return nil, err
			}
			result.Cursor, result.More = encoded, true
			result.Note = "An answer was longer than max_bytes and is clipped here. Continue it with the cursor, read the whole of it with thread_status to_file, or raise max_bytes."
		} else {
			// With several tokens each answer holds a share of the budget
			// and there is no one answer for a cursor to continue.
			result.Note = "An answer was longer than its share of max_bytes and is clipped here. Read the whole of one with thread_status token " + clipped + " alone, or with to_file."
		}
	}
	for _, request := range result.Requests {
		if request.WakeQueued {
			result.Note = appendNote(result.Note, "A message carrying this answer is already queued in this thread and will still arrive.")
			break
		}
	}
	return result, nil
}

// clipAnswers keeps a reply inside its budget. Each answer is clipped to an
// equal share of it; the whole answer stays in the request record for the
// request's lifetime, even after the thread that wrote it is gone. It
// returns the token of the first request it actually clipped, so an answer
// that fitted whole is never offered a continuation, and the caller states
// what to read the rest with. The rows are the caller's own clone: this
// rewrites them.
func clipAnswers(requests []RequestState, budget int, page cursor, tokens []string) (clipped string) {
	if len(requests) == 0 {
		return ""
	}
	share := budget / len(requests)
	if share < MinShowBytes {
		share = MinShowBytes
	}
	for index := range requests {
		answer := requests[index].Answer
		if len(tokens) == 1 && page.Token == requests[index].Token && page.Offset > 0 {
			if page.Offset >= int64(len(answer)) {
				answer = ""
			} else {
				answer = answer[page.Offset:]
			}
		}
		if len(answer) > share {
			answer = clipBytes(answer, share)
			if clipped == "" {
				clipped = requests[index].Token
			}
		}
		requests[index].Answer = answer
	}
	return clipped
}

// clipWakeOutputs keeps the listing's kept watch outputs inside the budget,
// each clipped to an equal share of it. It reports whether any wake keeps an
// output and whether one was clipped. The rows are the caller's own.
func clipWakeOutputs(wakes []WakeState, budget int) (kept, clipped bool) {
	count := 0
	for _, wake := range wakes {
		if wake.LastOutput != "" {
			count++
		}
	}
	if count == 0 {
		return false, false
	}
	share := max(budget/count, MinShowBytes)
	for index := range wakes {
		if len(wakes[index].LastOutput) > share {
			wakes[index].LastOutput = clipBytes(wakes[index].LastOutput, share)
			clipped = true
		}
	}
	return true, clipped
}

func (c *session) listRequests(ctx context.Context, rawCursor string, budget int) (any, error) {
	page, err := decodeCursor(rawCursor, cursorList)
	if err != nil {
		return nil, err
	}
	listing, err := c.app.ListRequests(ctx, c.caller, ListCall{Offset: int(page.Offset), Limit: DefaultRequestListLimit})
	if err != nil {
		return nil, err
	}
	result := statusResult{Requests: slices.Clone(listing.Requests), More: listing.More}
	c.stampRequests(result.Requests)
	if result.Requests == nil {
		result.Requests = []RequestState{}
	}
	result.Note = "Open requests first, then newest first. These are every request this thread has made; you never have to remember a token."
	if page.Offset == 0 {
		wakes, err := c.app.ListWakes(ctx, c.caller)
		if err != nil {
			return nil, err
		}
		for _, wake := range wakes {
			result.Wakes = append(result.Wakes, wake.forAgent())
		}
		if len(result.Wakes) > 0 {
			result.Note = appendNote(result.Note, "wakes lists this thread's repeating reminders and watches with their next fire, last outcome and missed count; stop one with thread_cancel label.")
		}
		if kept, clipped := clipWakeOutputs(result.Wakes, budget); kept {
			result.Note = appendNote(result.Note, "A watch's last_output is a wake of it that never reached you: read it for the event you missed.")
			if clipped {
				result.Note = appendNote(result.Note, fmt.Sprintf("A last_output was longer than its share of max_bytes and is clipped here; raise max_bytes, up to %d, to read more of it.", MaxShowBytes))
			}
		}
	}
	// A listing carries thirty answers, so each gets a share of the budget
	// the same way a multi-token read does. Without this one long answer
	// would spend the whole reply.
	if clipped := clipAnswers(result.Requests, budget, cursor{}, nil); clipped != "" {
		result.Note = appendNote(result.Note, "An answer was longer than its share of max_bytes and is clipped here. Read the whole of one with thread_status token "+clipped+" alone, or with to_file.")
	}
	if listing.More {
		encoded, err := encodeCursor(cursor{Kind: cursorList, Offset: page.Offset + int64(len(listing.Requests))})
		if err != nil {
			return nil, err
		}
		result.Cursor = encoded
	}
	return result, nil
}

func (c *session) stampRequests(requests []RequestState) {
	for index := range requests {
		id, name := c.stamp(Computer{ID: requests[index].ComputerID, Name: requests[index].Computer})
		requests[index].ComputerID, requests[index].Computer = id, name
	}
}

type cancelArgs struct {
	Token      string `json:"token"`
	ThreadID   string `json:"thread_id"`
	Label      string `json:"label"`
	ComputerID string `json:"computer_id"`
}

type cancelResult struct {
	Token      string `json:"token,omitempty"`
	Label      string `json:"label,omitempty"`
	Kind       string `json:"kind,omitempty"`
	ThreadID   string `json:"thread_id,omitempty"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
	State      string `json:"state"`
	Effect     string `json:"effect"`
	Note       string `json:"note,omitempty"`
}

func (c *session) cancel(ctx context.Context, raw json.RawMessage) (any, error) {
	var args cancelArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	if err := c.computerArg(&args.ComputerID); err != nil {
		return nil, err
	}
	token, ref, label := trim(args.Token), trim(args.ThreadID), trim(args.Label)
	if count := countSet(token != "", ref != "", label != ""); count != 1 {
		return nil, invalidf("Pass exactly one of token, to cancel a request you made, thread_id, to interrupt a thread you started, or label, to stop one of your repeating reminders or watches. This call passed %d.", count)
	}
	if label != "" {
		if Forwarded(ctx) {
			return nil, invalidf("A repeating reminder or watch belongs to the calling thread on its own computer; cancel it there.")
		}
		if args.ComputerID != "" {
			return nil, invalidf("label stops a repeating reminder or watch of this thread and takes no computer_id.")
		}
		return c.stopWake(ctx, label, "")
	}
	call := CancelCall{Token: token}
	if ref != "" {
		target, err := c.resolve(ctx, ref, trim(args.ComputerID))
		if err != nil {
			return nil, err
		}
		if target.ThreadID == c.caller.ThreadID {
			return nil, publicf(CodeInvalidRequest, "A thread cannot interrupt itself through these tools.")
		}
		call.ThreadID, call.ComputerID = target.ThreadID, target.Destination()
	}
	report, err := c.app.Cancel(ctx, c.caller, call)
	if err != nil {
		return nil, err
	}
	id, name := c.stamp(Computer{ID: report.ComputerID, Name: report.Computer})
	return cancelResult{
		Token: report.Token, ThreadID: report.ThreadID, ComputerID: id, Computer: name,
		State: report.State, Effect: report.Effect,
		Note: cancelNote(report.Effect, report.RemoteRequest),
	}, nil
}

type remindArgs struct {
	AfterSeconds *int    `json:"after_seconds"`
	At           *string `json:"at"`
	EverySeconds *int    `json:"every_seconds"`
	Label        *string `json:"label"`
	Note         string  `json:"note"`
}

// scheduleArg is the one decision on an empty schedule argument. A field
// the call left out is not given; a field it named that holds nothing
// (null, 0, or text that is blank once trimmed) is refused. named is the
// fields the call carried, null included; value is the field as decoded,
// nil for null or absent. Text is returned trimmed.
func scheduleArg[T int | string](named map[string]json.RawMessage, name string, value *T) (T, bool, error) {
	var zero T
	if _, ok := named[name]; !ok {
		return zero, false, nil
	}
	if value != nil {
		given := *value
		if text, ok := any(given).(string); ok {
			given = any(trim(text)).(T)
		}
		if given != zero {
			return given, true, nil
		}
	}
	empty := "0"
	if _, ok := any(zero).(string); ok {
		empty = "empty"
	}
	return zero, false, invalidf("%s cannot be %s or null; leave it out instead.", name, empty)
}

// remindSchedule is one thread_remind call as parseRemind reads it: a
// reminder that fires once (remindOnce) or a repeating reminder
// (remindEvery). arm registers it and returns the call's result.
type remindSchedule interface {
	arm(ctx context.Context, c *session) (any, error)
}

// remindOnce fires once, at dueAt (Unix milliseconds), with now the server
// time the call was resolved against.
type remindOnce struct {
	note  string
	dueAt int64
	now   time.Time
}

// remindEvery fires every everySeconds, first one interval after it is
// registered, until thread_cancel stops it by label. The app stores it as
// a loop (KindLoop); an agent reads it as a repeating reminder.
type remindEvery struct {
	label        string
	note         string
	everySeconds int
}

// parseRemind is the one reading of thread_remind's arguments. It checks
// the note, then refuses a schedule field that holds nothing, then picks
// the one schedule, then checks what goes with it. The clock is read for
// a one-shot only, once its schedule is chosen and before it is parsed.
// floor is the shortest every_seconds the session accepts.
func parseRemind(raw json.RawMessage, clock func() time.Time, floor int) (remindSchedule, error) {
	var args remindArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	// decode accepted one object, so this reads the same fields it did.
	named := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &named); err != nil {
			return nil, err
		}
	}
	note := trim(args.Note)
	if note == "" {
		return nil, invalidf("note is required: it is what the reminder tells you when it fires.")
	}
	if utf8.RuneCountInString(note) > MaxNoteRunes {
		return nil, invalidf("note must be at most %d characters.", MaxNoteRunes)
	}
	afterSeconds, after, err := scheduleArg(named, "after_seconds", args.AfterSeconds)
	if err != nil {
		return nil, err
	}
	at, atGiven, err := scheduleArg(named, "at", args.At)
	if err != nil {
		return nil, err
	}
	everySeconds, every, err := scheduleArg(named, "every_seconds", args.EverySeconds)
	if err != nil {
		return nil, err
	}
	if count := countSet(after, atGiven, every); count != 1 {
		return nil, invalidf("Pass exactly one of after_seconds or at, to wake once, or every_seconds, to repeat. This call passed %d.", count)
	}
	if every {
		return parseRemindEvery(args.Label, note, everySeconds, floor)
	}
	if _, ok := named["label"]; ok {
		return nil, invalidf("label names a repeating reminder and goes with every_seconds; a one-shot reminder is stopped by its token.")
	}
	reminder := remindOnce{note: note, now: clock()}
	if atGiven {
		due, err := parseTimestamp(at, "at")
		if err != nil {
			return nil, err
		}
		reminder.dueAt = due
		return reminder, nil
	}
	if afterSeconds < 0 {
		return nil, invalidf("after_seconds must be a positive number of seconds from now.")
	}
	reminder.dueAt = reminder.now.Add(time.Duration(afterSeconds) * time.Second).UnixMilli()
	return reminder, nil
}

// parseRemindEvery checks what goes with every_seconds: the label that
// names the repeating reminder, then the interval.
func parseRemindEvery(rawLabel *string, note string, everySeconds, floor int) (remindEvery, error) {
	var label string
	if rawLabel != nil {
		label = trim(*rawLabel)
	}
	if label == "" {
		return remindEvery{}, invalidf("label is required with every_seconds: it names the repeating reminder in thread_status and thread_cancel.")
	}
	if err := checkLabelLength(label); err != nil {
		return remindEvery{}, err
	}
	if err := checkInterval(everySeconds, floor); err != nil {
		return remindEvery{}, err
	}
	return remindEvery{label: label, note: note, everySeconds: everySeconds}, nil
}

func (c *session) remind(ctx context.Context, raw json.RawMessage) (any, error) {
	reminder, err := parseRemind(raw, c.now, c.wakeFloor)
	if err != nil {
		return nil, err
	}
	return reminder.arm(ctx, c)
}

// arm arms a one-shot reminder and says when it fires.
func (reminder remindOnce) arm(ctx context.Context, c *session) (any, error) {
	ack, err := c.app.Remind(ctx, c.caller, RemindCall{DueAtUnixMs: reminder.dueAt, Note: reminder.note})
	if err != nil {
		return nil, err
	}
	result := c.ack(ack, "remind")
	result.NextFire = unixMsToRFC3339(reminder.dueAt)
	nowMs := reminder.now.UnixMilli()
	timing := "server now " + unixMsToRFC3339(nowMs)
	if deltaSec := (reminder.dueAt - nowMs) / 1000; deltaSec > 0 {
		timing = "in " + (time.Duration(deltaSec) * time.Second).String() + "; " + timing
	}
	result.Note = "This thread will wake with that note at " + result.NextFire + " (" + timing + "). End your turn: the reminder starts a new one. Stop it with thread_cancel token " + ack.Token + "."
	return result, nil
}

// cancelNote says what the cancel did, in the effect's own words, so a
// cancel that found nothing running is not reported as an interruption.
// remoteRequest is CancelReport.RemoteRequest.
func cancelNote(effect string, remoteRequest bool) string {
	switch effect {
	case EffectNothing:
		if remoteRequest {
			return "Nothing could be stopped for this request from here; its message may still be read by that thread."
		}
		return "Nothing was running or queued for this, so nothing was stopped. The request is settled as reported."
	case EffectReminderDropped:
		return "The reminder was dropped; it will not fire."
	case EffectWakeCancelled:
		return "It will not fire or run again. A wake it already queued still arrives."
	case EffectQueuedRemoved:
		return "The queued message was removed before it ran; nothing was interrupted."
	case EffectLeftUnread:
		return "The request was cancelled before the thread read it; the thread may still read and act on the message, and no turn was interrupted."
	case EffectLeftRunning:
		return "The request is cancelled and no answer will come, but its message had already reached the thread. The thread keeps working on its current turn, which this request did not start, and may still act on the message; nothing was interrupted."
	case EffectThreadStopped:
		return "The thread you spawned was stopped: its session ended; its queued messages, reminders, watches and requests were cancelled; the workflow runs that report to it were paused, to be resumed from the workflows view; and the threads it spawned were stopped the same way. Nothing it did was undone, and no message about it will come. A later message starts it again."
	default:
		return "This interrupted the work; it did not undo anything already done."
	}
}
