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
// "Memory"). So each run checks the history before it trusts the session's
// records: a checkpoint since the last run, or a delivery of the last run
// that is not in the history, sends the parts it touches whole. The history
// is read by position, never by invocationNum, which restarts at each
// prompt.

// maxMemoryMessageBytes bounds one system message the memory hook prints.
// agy 1.5.28 shows the model about the first 48,900 bytes of one message;
// a part over the bound goes as a pointer to its files (memory.Session).
const maxMemoryMessageBytes = 40000

// cortexStepTypeSystemMessage is the step type agy stores an injected
// system message as.
const cortexStepTypeSystemMessage = 101

// memoryHistoryReadTimeout bounds the memory hook's reads of the history.
const memoryHistoryReadTimeout = 10 * time.Second

// memoryStateName names the memory hook's state among the session's
// records.
const memoryStateName = "agy"

// memoryDeliveryState is what the memory hook keeps of a session between
// runs.
type memoryDeliveryState struct {
	// CheckedThrough is the last run's history position: the history
	// before it was read for checkpoints.
	CheckedThrough int `json:"checkedThrough"`
	// Pending is the last run's delivery, nil when it sent nothing.
	Pending *pendingDelivery `json:"pending,omitempty"`
}

// pendingDelivery is a delivery agy stores, once it makes its call, as one
// step per part from Step on, in order, each carrying Stamp.
type pendingDelivery struct {
	Step  int           `json:"step"`
	Stamp string        `json:"stamp"`
	Parts []memory.Part `json:"parts"`
}

// memoryBaseline is which parts the run sends whole, and its history
// position (-1 when the input names none). Every part goes whole when there
// is no state of an earlier run, the input names no position or one before
// the last run's, the history cannot be read, or the history holds a
// checkpoint since the last run; a part of the last run's delivery whose
// step is not in the history goes whole too. Every other part sends only
// what changed since its record.
func memoryBaseline(session *memory.Session, input preInvocationInput, report *memory.HookReport) (func(memory.Part) bool, int) {
	all := func(memory.Part) bool { return true }
	if input.InitialNumSteps == nil || *input.InitialNumSteps < 0 {
		report.Printf("the hook input names no history position, so the whole memory is delivered\n")
		return all, -1
	}
	step := *input.InitialNumSteps
	data, err := session.ReadState(memoryStateName)
	if err != nil {
		report.Printf("%v; the whole memory is delivered\n", err)
		return all, step
	}
	if data == nil {
		return all, step
	}
	var state memoryDeliveryState
	if err := json.Unmarshal(data, &state); err != nil {
		report.Printf("decode the memory delivery state: %v; the whole memory is delivered\n", err)
		return all, step
	}
	if step < state.CheckedThrough {
		return all, step
	}
	missing, err := readMemoryHistory(input, state, step)
	if err != nil {
		report.Printf("%v; the whole memory is delivered\n", err)
		return all, step
	}
	if missing == nil {
		return all, step
	}
	return func(part memory.Part) bool { return missing[part] }, step
}

// readMemoryHistory reads the conversation's history for state's run as of
// step: nil when it holds a checkpoint since the run, otherwise the parts of
// the run's delivery whose steps it does not hold.
func readMemoryHistory(input preInvocationInput, state memoryDeliveryState, step int) (_ map[memory.Part]bool, err error) {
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
	missing := map[memory.Part]bool{}
	if state.Pending == nil {
		return missing, nil
	}
	for i, part := range state.Pending.Parts {
		var payload []byte
		err := db.QueryRowContext(ctx, `SELECT COALESCE(step_payload, X'') FROM steps WHERE idx = ? AND step_type = ?`,
			state.Pending.Step+i, cortexStepTypeSystemMessage).Scan(&payload)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			missing[part] = true
		case err != nil:
			return nil, fmt.Errorf("read the conversation history for the last delivery: %w", err)
		case !bytes.Contains(payload, []byte(state.Pending.Stamp)):
			missing[part] = true
		}
	}
	return missing, nil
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

// writeMemoryDeliveryState keeps next for the session's next run, or, when
// the run had no history position or next cannot be written, removes the
// state, so the next run sends the whole memory.
func writeMemoryDeliveryState(session *memory.Session, next memoryDeliveryState, positioned bool, report *memory.HookReport) {
	if positioned {
		data, err := json.Marshal(next)
		if err == nil {
			err = session.WriteState(memoryStateName, data)
		}
		if err == nil {
			return
		}
		report.Printf("%v; the next call delivers the whole memory\n", err)
	}
	if err := session.RemoveState(memoryStateName); err != nil {
		report.Printf("%v\n", err)
	}
}
