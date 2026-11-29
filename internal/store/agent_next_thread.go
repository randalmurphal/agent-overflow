package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// An assistant's next thread (agents.next_thread_id, v181): the thread New
// Thread, Same Assistant opened, which the assistant moves to when the
// person first sends in it (docs/specs/standing-agents.md, "Next thread").

// SetAssistantNextThread records threadID as the next thread of the
// assistant whose current thread is currentThreadID, unless the assistant
// already has one: next is the assistant's next thread after the write, and
// set is false when it was already there and threadID was not recorded. An
// archived next thread stays the assistant's: the caller reopens it. The
// thread must pass the checks a handoff makes of its successor
// (requireAssistantThreadTx); an archived assistant is refused
// (ErrAssistantArchived), one a delete claimed (ErrThreadDeleting), and a
// thread that is no assistant's current thread
// (ErrNotAssistantCurrentThread).
func (s *Store) SetAssistantNextThread(currentThreadID, threadID string) (next string, set bool, err error) {
	action := fmt.Sprintf("store: record %s as the next thread of the assistant on %s", threadID, currentThreadID)
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, fmt.Errorf("%s: begin: %w", action, err)
	}
	defer rollbackAgentWakeTx(tx, action, &err)
	agent, err := scanStandingAgent(tx.QueryRow(`SELECT `+standingAgentColumns+` FROM agents WHERE thread_id = ?`, currentThreadID))
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNotAssistantCurrentThread
	}
	if err != nil {
		return "", false, fmt.Errorf("%s: read the assistant: %w", action, err)
	}
	var name string
	var archived bool
	var existing sql.NullString
	if err := tx.QueryRow(`SELECT threads.title, threads.archived, agents.next_thread_id FROM agents
		CROSS JOIN threads ON threads.id = agents.thread_id WHERE agents.id = ?`, agent.ID).Scan(&name, &archived, &existing); err != nil {
		return "", false, fmt.Errorf("%s: read the current thread: %w", action, err)
	}
	if archived {
		return "", false, ErrAssistantArchived
	}
	// A delete that claimed the current thread read the family already: a
	// next thread recorded now would outlive it.
	if err := checkThreadNotDeleting(tx, currentThreadID); err != nil {
		return "", false, err
	}
	if existing.Valid {
		return existing.String, false, nil
	}
	if err := requireAssistantThreadTx(tx, agent, threadID, name); err != nil {
		return "", false, err
	}
	if _, err := tx.Exec(`UPDATE agents SET next_thread_id = ? WHERE id = ?`, threadID, agent.ID); err != nil {
		return "", false, fmt.Errorf("%s: %w", action, err)
	}
	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("%s: commit: %w", action, err)
	}
	return threadID, true, nil
}

// AssistantOfNextThread returns the assistant whose next thread threadID
// is; found is false for every other thread.
func (s *Store) AssistantOfNextThread(threadID string) (StandingAgent, bool, error) {
	agent, err := scanStandingAgent(s.reader().QueryRow(`SELECT `+standingAgentColumns+` FROM agents WHERE next_thread_id = ?`, threadID))
	if errors.Is(err, sql.ErrNoRows) {
		return StandingAgent{}, false, nil
	}
	if err != nil {
		return StandingAgent{}, false, fmt.Errorf("store: read the assistant whose next thread is %s: %w", threadID, err)
	}
	return agent, true, nil
}

// AssistantNextThread returns the next thread of the assistant whose
// current thread is currentThreadID, "" when it has none.
func (s *Store) AssistantNextThread(currentThreadID string) (string, error) {
	var next sql.NullString
	err := s.reader().QueryRow(`SELECT next_thread_id FROM agents WHERE thread_id = ?`, currentThreadID).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: read the next thread of the assistant on %s: %w", currentThreadID, err)
	}
	return next.String, nil
}
