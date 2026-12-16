package app

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"agent-overflow/internal/store"
)

// A person stages the next session in the thread's draft, and the send
// that consumes the draft starts it before its message
// (docs/specs/thread-sessions.md#staged-in-the-draft). The staged session
// reaches a send only in the snapshot of the draft it consumes
// (DraftSnapshot.NextSession), which only a client's send carries: a
// message the app sends keeps the draft, so it neither switches nor takes
// the staged session.

// NextSessionChoice is the next session a draft stages for its send: what
// the session starts as (Kind), and the provider and model it runs on.
type NextSessionChoice struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// nextSessionDifferent starts the next session on different work: its
// opening block tells it of the thread's work, and it reads the earlier
// turns only when it needs them (sessionswitch.Block).
const nextSessionDifferent = "different"

// encodeNextSession is choice as the draft stores it, empty for none.
func encodeNextSession(choice *NextSessionChoice) (string, error) {
	if choice == nil {
		return "", nil
	}
	raw, err := json.Marshal(choice)
	if err != nil {
		return "", fmt.Errorf("encode the next session: %w", err)
	}
	return string(raw), nil
}

// decodeNextSession reads the next session a draft stored, nil for none.
func decodeNextSession(stored string) (*NextSessionChoice, error) {
	if stored == "" {
		return nil, nil
	}
	var choice NextSessionChoice
	if err := json.Unmarshal([]byte(stored), &choice); err != nil {
		return nil, fmt.Errorf("decode the next session: %w", err)
	}
	return &choice, nil
}

// stageNextSession stages choice as the next session of threadID's draft,
// or clears it when choice is nil, and announces the draft write. It
// refuses a kind it does not know, a session the thread could not switch
// to (admitSessionSwitch), and a thread that never ran a turn, which no
// switch can close (store.CheckThreadRanTurn); the send that runs the
// switch checks the rest.
func (a *App) stageNextSession(ctx context.Context, threadID string, choice *NextSessionChoice) error {
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return err
	}
	defer unlock()
	if choice != nil {
		if choice.Kind != nextSessionDifferent {
			return fmt.Errorf("%w: unknown kind of session %q", errSwitchRefused, choice.Kind)
		}
		thread, err := a.store.GetThread(threadID)
		if err != nil {
			return err
		}
		settings, err := a.threadApplication().ModelSettingsForSwitch(choice.Provider, choice.Model)
		if err != nil {
			return err
		}
		if err := a.admitSessionSwitch(thread, settings); err != nil {
			return err
		}
		if err := a.store.CheckThreadRanTurn(threadID); err != nil {
			return fmt.Errorf("%w: %w", errSwitchRefused, err)
		}
	}
	encoded, err := encodeNextSession(choice)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	write, err := a.store.SetThreadDraftNextSession(threadID, encoded, now)
	if err != nil {
		return err
	}
	a.announceDraftWrite(clientOf(ctx), threadID, now, write)
	return nil
}

// requireSnapshotStagesTheDraftsSession refuses a send or a queueing that
// consumes snapshot when the snapshot does not name the next session the
// draft stages: a draft staging one the snapshot leaves out, or a snapshot
// naming one the draft does not stage. The person would otherwise send to
// a session other than the one their screen showed. A nil snapshot is not
// refused; it never takes a draft that stages a session
// (store.DeleteThreadDraft).
func (a *App) requireSnapshotStagesTheDraftsSession(threadID string, snapshot *DraftSnapshot) error {
	if snapshot == nil {
		return nil
	}
	stored, _, err := a.store.GetThreadDraft(threadID)
	if err != nil {
		return err
	}
	read, err := encodeNextSession(snapshot.NextSession)
	if err != nil {
		return err
	}
	if read != stored.NextSession {
		return fmt.Errorf("%w: %w", errSwitchRefused, store.ErrStagedSessionChanged)
	}
	return nil
}

// startStagedSession runs the switch the send's draft staged, inside the
// send's critical section, and returns the thread on its next session.
// The caller holds the thread action lock and work admission.
func (a *App) startStagedSession(ctx context.Context, threadID string, staged NextSessionChoice, killRunningBackgroundTasks bool) (store.Thread, error) {
	encoded, err := encodeNextSession(&staged)
	if err != nil {
		return store.Thread{}, err
	}
	return a.startNextThreadSessionLocked(ctx, threadID, nextThreadSession{
		Provider: staged.Provider, Model: staged.Model,
		KillRunningBackgroundTasks: killRunningBackgroundTasks,
	}, &sendSwitch{staged: encoded})
}
