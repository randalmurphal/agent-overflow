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
// history before it delivers (memory.Session): a message of it confirms
// only when its step holds the delivery's stamp, and a checkpoint since the
// last run, a rewind, or a history the run cannot read drops what the
// session holds. The history is read by position, never by invocationNum,
// which restarts at each prompt.

// maxMemoryMessageBytes bounds one system message the memory hook prints.
// agy 1.5.28 shows the model about the first 48,900 bytes of one message;
// a part over the bound goes as a pointer to a file that holds it whole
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
// last run's history position, before which the history was read for
// checkpoints, and where agy stores that run's delivery, one step per
// message from Step on, each carrying Stamp. Step is -1 when the run's
// input named no position, so its delivery cannot be confirmed.
type memoryHistoryState struct {
	CheckedThrough int    `json:"checkedThrough"`
	Step           int    `json:"step"`
	Stamp          string `json:"stamp,omitempty"`
}

// settleMemory settles the last run's delivery against the history as of
// this call's input, and returns this call's history position, -1 when
// the input names none.
func settleMemory(session *memory.Session, input preInvocationInput, report *memory.HookReport) int {
	if input.InitialNumSteps == nil || *input.InitialNumSteps < 0 {
		report.Printf("the hook input names no history position, so the whole memory is delivered\n")
		session.Settle(nil, true)
		return -1
	}
	step := *input.InitialNumSteps
	data := session.ProviderState()
	if data == nil {
		// The session has no saved state, so nothing to settle.
		return step
	}
	var state memoryHistoryState
	if err := json.Unmarshal(data, &state); err != nil {
		report.Printf("decode the memory delivery state: %v; the whole memory is delivered\n", err)
		session.Settle(nil, true)
		return step
	}
	if step < state.CheckedThrough {
		session.Settle(nil, true)
		return step
	}
	confirmed, err := readMemoryHistory(input, state, session.Pending(), step)
	if err != nil {
		report.Printf("%v; the whole memory is delivered\n", err)
		session.Settle(nil, true)
		return step
	}
	if confirmed == nil {
		session.Settle(nil, true)
		return step
	}
	session.Settle(func(i int) bool { return confirmed[i] }, false)
	return step
}

// readMemoryHistory reads the conversation's history for state's run, which
// staged pending messages, as of step: nil when it holds a checkpoint since
// the run, otherwise which of the messages it holds.
func readMemoryHistory(input preInvocationInput, state memoryHistoryState, pending, step int) (_ []bool, err error) {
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
	ctx, cancel := context.WithTimeout(context.Background(), memoryHistoryReadTimeout)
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
