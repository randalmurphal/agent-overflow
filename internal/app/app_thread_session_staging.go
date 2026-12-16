package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/sessionswitch"
	"agent-overflow/internal/store"
)

// A person stages the next session in the thread's draft, and the send
// that consumes the draft starts it before its message
// (docs/specs/thread-sessions.md#staged-in-the-draft). The staged session
// reaches a send only in the snapshot of the draft it consumes
// (DraftSnapshot.NextSession), which only a client's send carries: a
// message the app sends keeps the draft, so it neither switches nor takes
// the staged session.

// stageNextSession stages choice as the next session of threadID's draft,
// or clears it when choice is the zero Choice, and announces the draft write. It
// refuses a kind it does not know, a session the thread could not switch
// to (admitSessionSwitch), and a thread that never ran a turn, which no
// switch can close (store.SetThreadDraftNextSession refuses it in its
// write); the send that runs the switch checks the rest.
func (a *App) stageNextSession(ctx context.Context, threadID string, choice sessionswitch.Choice) error {
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return err
	}
	defer unlock()
	if !choice.IsZero() {
		if err := choice.Validate(); err != nil {
			return fmt.Errorf("%w: %w", errSwitchRefused, err)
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
	}
	now := time.Now().UnixMilli()
	write, err := a.store.SetThreadDraftNextSession(threadID, choice, now)
	if errors.Is(err, store.ErrInvalidThreadSession) {
		return fmt.Errorf("%w: %w", errSwitchRefused, err)
	}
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
	if snapshot.NextSession != stored.NextSession {
		return fmt.Errorf("%w: %w", errSwitchRefused, store.ErrStagedSessionChanged)
	}
	return nil
}

// startStagedSession runs the switch the send's draft staged, inside the
// send's critical section, and returns the thread on its next session.
// The caller holds the thread action lock and work admission.
func (a *App) startStagedSession(ctx context.Context, threadID string, staged sessionswitch.Choice, killRunningBackgroundTasks bool) (store.Thread, error) {
	if err := staged.Validate(); err != nil {
		return store.Thread{}, fmt.Errorf("%w: %w", errSwitchRefused, err)
	}
	return a.startNextThreadSessionLocked(ctx, threadID, nextThreadSession{
		Provider: staged.Provider, Model: staged.Model,
		KillRunningBackgroundTasks: killRunningBackgroundTasks,
	}, &sendSwitch{staged: staged})
}
