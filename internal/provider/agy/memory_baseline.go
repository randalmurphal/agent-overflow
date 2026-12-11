package agy

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"agent-overflow/internal/memory"
)

// What a session holds of its memory follows from its history, which agy
// keeps in the conversation's database, not from what the hook printed: agy
// stores each injected system message as a step at the position the call's
// initialNumSteps names, and a compaction stores a checkpoint step whose
// summary only paraphrases the steps before it (docs/references/agy-wire.md,
// "Memory"). So each run settles the last run's delivery against the
// history before it delivers (memory.Session, settleMemory): a message of
// it confirms only when its step holds the delivery's stamp, and a
// checkpoint since the last run or a rewind drops what the session holds. The history is read by position, never by invocationNum,
// which restarts at each prompt.

// maxMemoryMessageBytes bounds one system message the memory hook prints.
// agy 1.5.28 shows the model about the first 48,900 bytes of one message;
// a part over the bound goes as a notice that names where it lives, or cut
// (memory.Session).
const maxMemoryMessageBytes = 40000

// cortexStepTypeSystemMessage is the step type agy stores an injected
// system message as.
const cortexStepTypeSystemMessage = 101

// memoryHistoryReadTimeout bounds the memory hook's reads of the history.
const memoryHistoryReadTimeout = 10 * time.Second

// memoryStateName names the memory hook's state among the session's
// records.
const memoryStateName = "agy"

// memoryHistoryState is the memory hook's part of the session's state: the
// history position before which the history was read for checkpoints, and
// where agy stores the last run's delivery, one step per message from Step
// on, each carrying Stamp. Step is -1 when the run's input named no
// position, so its delivery cannot be confirmed.
type memoryHistoryState struct {
	CheckedThrough int    `json:"checkedThrough"`
	Step           int    `json:"step"`
	Stamp          string `json:"stamp,omitempty"`
	// Unconfirmed is set while runs cannot confirm deliveries against the
	// history and trust what they print instead, as the other providers'
	// hooks do.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Misses counts the runs in a row whose delivery the history held
	// none of.
	Misses int `json:"misses,omitempty"`
	// Warned is set once the thread was told that delivery runs without
	// confirmation.
	Warned bool `json:"warned,omitempty"`
}

// maxUnconfirmedDeliveries is how many deliveries in a row the history
// may hold none of before runs trust what they print: one lost delivery is
// sent again, and a history that never holds one costs one more.
const maxUnconfirmedDeliveries = 2

// MemoryUnconfirmedNote names the note the memory hook leaves beside the
// session's records when delivery starts running without confirmation;
// the app takes it at the end of a turn and warns the thread.
const MemoryUnconfirmedNote = "unconfirmed"

// settleMemory settles the last run's delivery against the history as of
// this call's input, and returns the state this run saves.
//
// When the history says what the model lacks (a checkpoint since the last
// run, a position before the last run's, a message of the last delivery it
// does not hold), the parts it names are sent again. When the history
// cannot be consulted (the input names no position, or the history cannot
// be read), the run sends every part whole once and from then on trusts
// what it prints, sending only changes, until the history can be read
// again; a compaction it cannot see is lost meanwhile, and found by the
// first run that reads the history again, since CheckedThrough stays at
// the last position read. A history that holds none of
// maxUnconfirmedDeliveries deliveries in a row is trusted the same way.
func settleMemory(ctx context.Context, session *memory.Session, input preInvocationInput, report *memory.HookReport) memoryHistoryState {
	var last memoryHistoryState
	settled := session.ProviderState() == nil
	if !settled {
		if err := json.Unmarshal(session.ProviderState(), &last); err != nil {
			// This run saves a state that decodes, so this costs one
			// whole delivery.
			report.Printf("decode the memory delivery state: %v; the whole memory is delivered\n", err)
			last = memoryHistoryState{}
			session.Settle(nil, true)
			settled = true
		}
	}
	trust := func(int) bool { return true }
	if input.InitialNumSteps == nil || *input.InitialNumSteps < 0 {
		return settleUnconfirmed(session, last, -1, errors.New("the hook input names no history position"), report)
	}
	step := *input.InitialNumSteps
	next := memoryHistoryState{CheckedThrough: step, Step: step, Unconfirmed: last.Unconfirmed, Misses: last.Misses, Warned: last.Warned}
	if !settled && step < last.CheckedThrough {
		session.Settle(nil, true)
		return next
	}
	// A session's first run reads the history too, so a history it cannot
	// read costs this one whole delivery, not a second at the next run.
	confirmed, err := readMemoryHistory(ctx, input, last, session.Pending(), step)
	if err != nil {
		return settleUnconfirmed(session, last, step, err, report)
	}
	if settled {
		return next
	}
	if confirmed == nil {
		session.Settle(nil, true)
		return next
	}
	held := 0
	for _, ok := range confirmed {
		if ok {
			held++
		}
	}
	switch {
	case last.Unconfirmed:
		// The last delivery was printed without confirmation, so it is
		// trusted. A history that holds it, or that can be read again
		// after it could not be, confirms again from here.
		session.Settle(trust, false)
		if held > 0 || last.Misses < maxUnconfirmedDeliveries {
			next.Unconfirmed, next.Misses = false, 0
		}
	case len(confirmed) > 0 && held == 0:
		next.Misses = last.Misses + 1
		if next.Misses < maxUnconfirmedDeliveries {
			session.Settle(func(i int) bool { return confirmed[i] }, false)
			break
		}
		session.Settle(trust, false)
		next.Unconfirmed = true
		next.Warned = warnUnconfirmed(session, last.Warned, fmt.Errorf("agy's history held none of the last %d deliveries", next.Misses), report)
	default:
		session.Settle(func(i int) bool { return confirmed[i] }, false)
		if held > 0 {
			next.Misses = 0
		}
	}
	return next
}

// settleUnconfirmed settles the last run's delivery when the history cannot
// be consulted for why: the first such run sends every part whole, and the
// runs after it trust what the last one printed. The position last read
// stays, so the run that reads the history again finds any checkpoint
// since.
func settleUnconfirmed(session *memory.Session, last memoryHistoryState, step int, why error, report *memory.HookReport) memoryHistoryState {
	next := memoryHistoryState{CheckedThrough: last.CheckedThrough, Step: step, Unconfirmed: true, Misses: last.Misses, Warned: last.Warned}
	if last.Unconfirmed {
		session.Settle(func(int) bool { return true }, false)
		return next
	}
	report.Printf("%v; the whole memory is delivered once, and later calls trust what they print until the history can be read\n", why)
	session.Settle(nil, true)
	next.Warned = warnUnconfirmed(session, last.Warned, why, report)
	return next
}

// warnUnconfirmed leaves the note that tells the thread, once per session,
// that delivery runs without confirmation, and reports whether the thread
// is told.
func warnUnconfirmed(session *memory.Session, warned bool, why error, report *memory.HookReport) bool {
	if warned {
		return true
	}
	data, err := json.Marshal(map[string]string{"reason": why.Error()})
	if err == nil {
		err = session.WriteNote(MemoryUnconfirmedNote, data)
	}
	if err != nil {
		report.Printf("leave the note that memory delivery runs without confirmation: %v\n", err)
		return false
	}
	return true
}

// readMemoryHistory reads the conversation's history for state's run, which
// staged pending messages, as of step: nil when it holds a checkpoint since
// the run, otherwise which of the messages it holds.
func readMemoryHistory(ctx context.Context, input preInvocationInput, state memoryHistoryState, pending, step int) (_ []bool, err error) {
	path, err := conversationHistoryDB(input.ArtifactDirectoryPath, input.ConversationID)
	if err != nil {
		return nil, err
	}
	db, err := openConversationDBReadOnly(path)
	if err != nil {
		return nil, fmt.Errorf("open the conversation history: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close the conversation history: %w", closeErr)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, memoryHistoryReadTimeout)
	defer cancel()
	var checkpoints int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM steps WHERE step_type = ? AND idx >= ? AND idx < ?`,
		cortexStepTypeCheckpoint, state.CheckedThrough, step).Scan(&checkpoints); err != nil {
		return nil, fmt.Errorf("read the conversation history for checkpoints: %w", err)
	}
	if checkpoints > 0 {
		return nil, nil
	}
	confirmed := make([]bool, pending)
	if state.Step < 0 || state.Stamp == "" {
		return confirmed, nil
	}
	for i := range confirmed {
		var payload []byte
		err := db.QueryRowContext(ctx, `SELECT COALESCE(step_payload, X'') FROM steps WHERE idx = ? AND step_type = ?`,
			state.Step+i, cortexStepTypeSystemMessage).Scan(&payload)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, fmt.Errorf("read the conversation history for the last delivery: %w", err)
		default:
			confirmed[i] = bytes.Contains(payload, []byte(state.Stamp))
		}
	}
	return confirmed, nil
}

// conversationHistoryDB is the database of conversation's history, beside
// its artifact folder: agy 1.5.28 keeps the folder at
// <appData>/brain/<conversation> and the database at
// <appData>/conversations/<conversation>.db. A folder of any other shape is
// refused.
func conversationHistoryDB(artifactDir, conversation string) (string, error) {
	dir := filepath.Clean(artifactDir)
	if !filepath.IsAbs(dir) || filepath.Base(dir) != conversation || filepath.Base(filepath.Dir(dir)) != "brain" {
		return "", fmt.Errorf("the artifact folder %q is not <appData>/brain/%s", artifactDir, conversation)
	}
	return conversationDBPath(filepath.Dir(filepath.Dir(dir)), conversation)
}
