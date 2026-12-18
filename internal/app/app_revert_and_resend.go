package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/composerdraft"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/itemwire"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/transport"
)

// RevertAndResendOptions carries the resend half of
// RevertConversationAndResendMessage — everything past "which message".
// Content is required; the zero value of the rest is an attachment-less
// prose resend with no background-kill consent. A struct rather than
// positionals because the method crossed the arity where a transposed
// bool still type-checks (mirrors SendMessageOptions).
type RevertAndResendOptions struct {
	SendID string `json:"sendId,omitempty"`
	// Content is the edited replacement message.
	Content       string   `json:"content"`
	AttachmentIDs []string `json:"attachmentIds,omitempty"`
	// KillRunningBackgroundTasks is the caller's explicit consent to kill
	// background work the revert orphans; see the method doc.
	KillRunningBackgroundTasks bool `json:"killRunningBackgroundTasks,omitempty"`
}

// RevertAndResendResult separates a refusal from a committed cut whose send failed.
// Event delivery and RPC completion are independently scheduled.
type RevertAndResendResult struct {
	Warning string                    `json:"warning,omitempty"`
	Cut     *UserMessageRevertedEvent `json:"cut,omitempty"`
	Failure string                    `json:"failure,omitempty"`
}

// RevertConversationAndResendMessage rolls a thread back to the selected
// user message and sends the caller's EDITED replacement in its place,
// atomically under one per-thread action lock. It is the backend half of
// the edit-in-place affordance on a past user message: the frontend
// opens an editor on the message and submits once, so there is never an
// intermediate state where the conversation is truncated and the user
// still has to press Enter on a rehydrated composer.
//
// Unlike ForkThreadFromMessage, which starts a NEW thread that shows the
// kept prefix and leaves the source untouched, this one mutates the
// current thread and keeps it. Its destructive tail (provider rollback ->
// truncate) is rollbackConversationLocked, and it emits the
// `user_message:reverted` event. A prepared replacement travels with
// its cut, so clients can replace the tail in one render transaction. Recovery
// staging lives in thread_draft_recoveries, independently of composer autosaves.
//
// Reverting stops the provider session, which kills any background work
// it owns (Claude background tasks, Codex background terminals /
// subagents). opts.KillRunningBackgroundTasks is the caller's explicit
// consent to that: false refuses the revert while background tasks are
// live (re-checked under the thread lock — the frontend preflights the
// count to decide whether to show its confirmation dialog, but this
// check is what makes an unconsented kill impossible); true additionally
// runs the provider-appropriate cleanup and flips the persisted
// "running" tray rows inactive so dead work doesn't survive the rollback
// as stale spinners.
//
// Only claude and codex are supported: claude-tui owns its conversation
// inside the TUI and AO has no session file to cut. The UI never wires
// the button for claude-tui (fork:false in the capability matrix);
// resolveRevertAndResendTarget refuses it before anything is staged, and
// rollbackConversationLocked refuses it again, so a wire caller cannot
// truncate AO's history cache while the live TUI keeps the full
// conversation.
//
// Workflow-mode threads are rejected for the same structural reason. A
// send into a taken-over workflow run has to detach the run first, and
// that preparation round-trips the engine command loop — which
// re-acquires this thread's action lock and would deadlock against the
// lock this saga holds across the whole sequence. Rather than reach
// half of the takeover machinery from inside the lock, an unguarded
// call fails loudly.
//
// ctx is here for the CALLER's identity, not for cancellation: the cut event
// below is stamped with the connection that asked, because the frontend's
// own failure handler keys on it (see UserMessageRevertedEvent.ConnectionID).
// The generated TS bindings strip a leading ctx, so the wire signature is
// unchanged.
//
//ao:scope threads:operate
func (a *App) RevertConversationAndResendMessage(
	ctx context.Context,
	threadID string,
	userItemID string,
	opts RevertAndResendOptions,
) (result RevertAndResendResult, err error) {
	if a.shuttingDown.Load() {
		return result, ErrShuttingDown
	}
	if err := a.requireAutonomyForThread(ctx, threadID, ""); err != nil {
		return result, err
	}
	if strings.TrimSpace(threadID) == "" {
		return result, errors.New("revert and resend: thread id is required")
	}
	if strings.TrimSpace(userItemID) == "" {
		return result, errors.New("revert and resend: user item id is required")
	}
	// An edit-resend with no text is a caller bug, not an empty send:
	// this method's whole contract is "replace that message with this
	// one", and there is no replacement to send.
	if strings.TrimSpace(opts.Content) == "" {
		return result, errors.New("revert and resend: edited message content is required")
	}

	releaseAdmission, admissionErr := a.lockClientSendAdmission(context.WithoutCancel(ctx), threadID, opts.SendID)
	if admissionErr != nil {
		return result, admissionErr
	}
	defer releaseAdmission()
	// Work the replacement starts on a thread at rest is a run of its own,
	// and on an owned worker its spawner's.
	workDone, err := a.beginWork(ctx, threadID)
	if err != nil {
		return result, fmt.Errorf("revert and resend: %w", err)
	}
	defer workDone()
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	if err := a.threadApplication().CheckMutable(threadID); err != nil {
		return result, err
	}

	if _, found, lookupErr := a.findRecordedSend(threadID, opts.SendID); lookupErr != nil {
		return result, lookupErr
	} else if found {
		return result, nil
	}
	admitted, err := a.admitPersonOperation(context.WithoutCancel(ctx), threadID)
	if err != nil {
		return result, err
	}
	thread, live, item, err := a.resolveRevertAndResendTarget(threadID, userItemID, opts.KillRunningBackgroundTasks)
	if err != nil {
		return result, err
	}

	// Keep recovery independent from the editable composer row. Autosaves and
	// other clients must never observe or overwrite transaction staging.
	if opts.SendID == "" {
		opts.SendID = uuid.NewString()
	}
	attachmentJSON, err := json.Marshal(opts.AttachmentIDs)
	if err != nil {
		return result, fmt.Errorf("revert and resend: encode attachments: %w", err)
	}
	recovery := store.ThreadDraftRecovery{ThreadID: threadID, SendID: opts.SendID, Content: opts.Content, Attachments: string(attachmentJSON)}
	if err := a.store.StageThreadDraftRecovery(recovery); err != nil {
		return result, fmt.Errorf("revert and resend: stage edited message: %w", err)
	}
	// A failed cut still preserves the edit. Recovery failures remain durable
	// and are included in the operation's error, never silently discarded.
	defer func() {
		if err != nil {
			if recoveryErr := a.recoverReplacementDraft(clientOf(ctx), recovery); recoveryErr != nil {
				err = errors.Join(err, fmt.Errorf("restore edited draft: %w", recoveryErr))
			}
			if result.Cut != nil {
				result.Failure = err.Error()
				err = nil
			}
		}
	}()

	// resolveMessageAnchor synthesizes an anchor from the item row when
	// the persisted one is missing or its turn index drifted, so the
	// SQLite truncation and the provider cut agree. Same contract as
	// fork-from-message.
	anchor := a.resolveMessageAnchor("revert and resend", threadID, item)

	// Recovery is already durable; the ordinary composer draft stays editable.
	cut, err := a.rollbackConversationLocked(rollbackConversationLockedArgs{
		ctx:                         ctx,
		thread:                      thread,
		live:                        live,
		userItem:                    item,
		anchor:                      anchor,
		errorPrefix:                 "revert and resend",
		clearRunningBackgroundTasks: opts.KillRunningBackgroundTasks,
	})
	if err != nil {
		return result, err
	}

	cutEvent := UserMessageRevertedEvent{
		TurnStartedSequence:   a.eventSequence(eventchan.ProviderTurnStarted),
		TurnCompletedSequence: a.eventSequence(eventchan.ProviderTurnCompleted),
		ThreadID:              threadID, UserItemID: item.ID, TurnIndex: item.TurnIndex,
		KeptAnchorTurnItemIDs: cut.KeptAnchorTurnItemIDs,
		HistoryRev:            cut.Stamp.Rev, HistoryEpoch: cut.Stamp.Epoch,
		ItemEventSequence:  a.itemEventSequence(),
		DraftPendingResend: true, ConnectionID: clientOf(ctx).ConnectionID,
	}
	result.Cut = &cutEvent
	published := false
	defer func() {
		// Startup or persistence can fail after the native cut. Publish that cut
		// and return its outcome explicitly even if the event arrives after the RPC.
		if !published {
			a.emit(userMessageRevertedChannel.With(cutEvent))
		}

	}()

	// sendMessageLocked, not sendMessageWithOptions: the whole saga runs
	// under one acquisition of this thread's action lock, so nothing can
	// slip a send, revert, or session start into the window between the
	// truncation and the replacement.
	//
	// PreserveDraft leaves composer work untouched on successful replacement.
	if _, sendErr := a.sendMessageLocked(admitted, threadID, opts.Content, sendMessageOptions{
		SendID:                 opts.SendID,
		AttachmentIDs:          opts.AttachmentIDs,
		ExpandComposerCommands: true,
		PreserveDraft:          true,
		onUserMessageReady: func(replacement store.Item) {
			projected := itemwire.Project(replacement, true)
			cutEvent.Replacement = &projected
			a.emit(userMessageRevertedChannel.With(cutEvent))
			published = true
		},
	}, sendMessagePrepared{}); sendErr != nil {
		if code, message, _ := errorsx.PublicDetails(sendErr); code == transport.ErrCodeSendUnconfirmed {
			result.Warning = message
		}
		// The deferred recovery returns the edit to the composer and retains an
		// explicit committed-cut outcome even if the event has not reached clients.
		return result, fmt.Errorf("revert and resend: resend failed: %w", sendErr)
	}

	if err := a.store.DeleteThreadDraftRecovery(threadID, opts.SendID); err != nil {
		// The message is accepted; return a cleanup outcome without reporting a
		// failed send. Boot recovery recognizes its SendID and retires the copy.
		result.Warning = fmt.Sprintf("Message sent; recovery cleanup failed: %v", err)
		return result, nil
	}
	return result, nil
}

// resolveRevertAndResendTarget runs every guard that needs the thread
// row or the durable timeline, and returns the pair the saga operates
// on. It runs UNDER the thread lock — each check is a statement about
// state another goroutine could otherwise change between the check and
// the destructive tail (a turn starting, a send dispatching, a
// background task appearing).
//
// Every rejection here means "the revert never happened": nothing has
// been staged, cut, or emitted at this point. That includes a message of
// a closed session (store.ErrCutInClosedSession): only the live session
// can be cut, so the live session it returns owns the message.
func (a *App) resolveRevertAndResendTarget(
	threadID, userItemID string, killRunningBackgroundTasks bool,
) (store.Thread, store.LiveSession, store.Item, error) {
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: %w", err)
	}

	// A known provider without rollback is refused before anything is
	// staged. An unrecognized one is refused by the rollback itself, after
	// staging, so the edit returns to the composer.
	if provider.IsKnownProvider(thread.Provider) && !provider.CapabilitiesForProvider(thread.Provider).SupportsConversationRollback() {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: provider %q does not support in-place revert", thread.Provider)
	}
	if thread.Mode == threadmode.ModeWorkflow {
		return store.Thread{}, store.LiveSession{}, store.Item{}, errors.New("revert and resend: workflow threads cannot edit and resend a past message")
	}

	// Reject an in-place revert while a turn is live: truncating a
	// timeline the provider is still writing to would race its session
	// log (Claude JSONL) or in-memory turn (Codex). The editor is hidden
	// while a turn runs (UserMessage's actionsTurnLocked); this guard is
	// defense-in-depth for script callers and races, mirroring
	// ForkThreadFromMessage.
	if _, active, err := a.store.GetActiveTurn(threadID); err != nil {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: active turn check: %w", err)
	} else if active {
		return store.Thread{}, store.LiveSession{}, store.Item{}, errors.New("revert and resend: cannot revert while a turn is in progress; interrupt or wait first")
	}

	// GetActiveTurn only sees turns whose wire turn-start already landed
	// a `turns` row. A just-dispatched send lives in the gap before that
	// echo: the user item is persisted and the provider is working, but
	// no active turn exists yet. The triage pending-send FIFO is
	// registered under this same thread lock BEFORE the stdin write, so
	// it is the authoritative "send in flight" signal for that window —
	// without this check a revert clicked in the echo gap would kill the
	// in-flight send and truncate its just-persisted message.
	if a.triageRouter() != nil && a.triageRouter().HasPendingSendForThread(threadID) {
		return store.Thread{}, store.LiveSession{}, store.Item{}, errors.New("revert and resend: cannot revert while a send is awaiting provider confirmation; wait for the turn to start")
	}

	if !killRunningBackgroundTasks {
		if running, err := a.hasRunningBackgroundTasks(threadID); err != nil {
			return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: check background tasks: %w", err)
		} else if running {
			return store.Thread{}, store.LiveSession{}, store.Item{}, errors.New("revert and resend: running background tasks must be killed before reverting")
		}
	}

	item, found, err := a.store.GetThreadItem(threadID, userItemID)
	if err != nil {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: load user item: %w", err)
	}
	if !found || item.Kind != "user_text" || item.Role != "user" || store.IsWireOnlyUserItem(item) {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: %q is not a user message", userItemID)
	}
	live, err := a.store.LiveSession(threadID)
	if err != nil {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: %w", err)
	}
	if item.TurnIndex < live.FirstTurn() {
		return store.Thread{}, store.LiveSession{}, store.Item{}, fmt.Errorf("revert and resend: %q: %w", userItemID, store.ErrCutInClosedSession)
	}
	return thread, live, item, nil
}

func (a *App) recoverReplacementDraft(who transport.ClientIdentity, recovery store.ThreadDraftRecovery) error {
	var ids []string
	if err := json.Unmarshal([]byte(recovery.Attachments), &ids); err != nil {
		return err
	}
	for attempt := 0; attempt < 8; attempt++ {
		current, _, err := a.store.GetThreadDraft(recovery.ThreadID)
		if err != nil {
			return err
		}
		merged, err := composerdraft.MergeParts(recovery.ThreadID, current, []composerdraft.Part{{Content: recovery.Content, AttachmentIDs: ids}}, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		committed, err := a.writeRecoveredThreadDraft(who, recovery, current, merged)
		if err != nil {
			return err
		}
		if committed {
			return nil
		}
	}
	return errors.New("composer kept changing while recovering the edited message; recovery retained")
}

func (a *App) restoreReplacementDraftsAtBoot() error {
	rows, err := a.store.ListThreadDraftRecoveries()
	if err != nil {
		return err
	}
	var failures []error
	for _, row := range rows {
		if _, found, err := a.findRecordedSend(row.ThreadID, row.SendID); err != nil {
			failures = append(failures, err)
		} else if found {
			if err := a.store.DeleteThreadDraftRecovery(row.ThreadID, row.SendID); err != nil {
				failures = append(failures, err)
			}
		} else if err := a.recoverReplacementDraft(transport.ClientIdentity{}, row); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
