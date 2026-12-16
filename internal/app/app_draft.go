package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/composerdraft"
	"agent-overflow/internal/slicesx"
	"agent-overflow/internal/store"
	"agent-overflow/internal/usermessage"
)

// TerminalChip is the frontend-owned shape of a "terminal context" snippet
// captured from the terminal drawer. The Go side treats these as opaque —
// we store and echo them back intact.
type TerminalChip struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Preview   string `json:"preview"`
	Content   string `json:"content"`
	CreatedAt int64  `json:"createdAt"`
}

// Draft is the composer draft state. AttachmentIDs reference rows the
// attachment upload route inserted; terminal chips are snippets captured
// from the terminal drawer. SourceProposedPlan, when non-nil, links the draft to a
// proposed plan in another thread — set by "Implement plan in new thread"
// so the eventual send carries the linkage that marks the original plan
// Accepted.
type Draft struct {
	ThreadID           string              `json:"threadId"`
	Content            string              `json:"content"`
	AttachmentIDs      []string            `json:"attachmentIds"`
	TerminalChips      []TerminalChip      `json:"terminalChips"`
	SourceProposedPlan *SourceProposedPlan `json:"sourceProposedPlan,omitempty"`
	// NextSession is the next session the draft's send starts, nil when
	// none is staged (stageNextSession).
	NextSession *NextSessionChoice `json:"nextSession,omitempty"`
	UpdatedAt   int64              `json:"updatedAt"`
}

// DraftSnapshot names the exact persisted composer state a send may consume.
// Equal-content saves are no-ops, so content identity is sufficient; timestamps
// are not revisions and must not decide whether a newer edit is removed.
type DraftSnapshot struct {
	Content            string              `json:"content"`
	AttachmentIDs      []string            `json:"attachmentIds"`
	TerminalChips      []TerminalChip      `json:"terminalChips"`
	SourceProposedPlan *SourceProposedPlan `json:"sourceProposedPlan,omitempty"`
	// NextSession is the next session the draft staged as the client read
	// it. A send whose snapshot carries one starts it first; one that
	// differs from what the draft stages refuses the send.
	NextSession *NextSessionChoice `json:"nextSession,omitempty"`
}

// SaveDraft replaces the draft row for a thread.
//
// ctx carries the calling screen's identity so the broadcast can name it and
// so that screen can recognize the echo of its own save. The generated TS
// bindings strip a leading ctx parameter, so the wire signature is unchanged.
//
//ao:scope threads:operate
func (a *App) SaveDraft(ctx context.Context, threadID string, content string, attachmentIDs []string, terminalChips []TerminalChip, sourceProposedPlan *SourceProposedPlan) error {
	if a.store == nil {
		return fmt.Errorf("draft store not initialized")
	}
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return err
	}
	defer unlock()
	draft, err := encodeThreadDraft(threadID, DraftSnapshot{
		Content: content, AttachmentIDs: attachmentIDs, TerminalChips: terminalChips, SourceProposedPlan: sourceProposedPlan,
	})
	if err != nil {
		return err
	}
	return a.writeThreadDraft(clientOf(ctx), draft)
}

// Save and conditional consumption must encode the same persisted representation.
func encodeThreadDraft(threadID string, snapshot DraftSnapshot) (store.ThreadDraft, error) {
	attachmentsJSON, err := json.Marshal(slicesx.OrEmpty(snapshot.AttachmentIDs))
	if err != nil {
		return store.ThreadDraft{}, fmt.Errorf("save draft: encode attachment ids: %w", err)
	}
	chipsJSON, err := json.Marshal(slicesx.OrEmpty(snapshot.TerminalChips))
	if err != nil {
		return store.ThreadDraft{}, fmt.Errorf("save draft: encode terminal chips: %w", err)
	}
	sourcePlanJSON, err := usermessage.EncodeDraftSource(snapshot.SourceProposedPlan)
	if err != nil {
		return store.ThreadDraft{}, fmt.Errorf("save draft: encode source proposed plan: %w", err)
	}
	nextSession, err := encodeNextSession(snapshot.NextSession)
	if err != nil {
		return store.ThreadDraft{}, err
	}
	return store.ThreadDraft{
		ThreadID:                  threadID,
		Content:                   snapshot.Content,
		Attachments:               string(attachmentsJSON),
		TerminalChips:             string(chipsJSON),
		PendingPlanImplementation: sourcePlanJSON,
		NextSession:               nextSession,
		UpdatedAt:                 time.Now().UnixMilli(),
	}, nil
}

// GetDraft returns the draft for a thread. Missing drafts return a zero
// Draft (with empty arrays) rather than an error.
//
//ao:scope threads:operate
func (a *App) GetDraft(threadID string) (Draft, error) {
	if a.store == nil {
		return Draft{}, fmt.Errorf("draft store not initialized")
	}
	row, _, err := a.store.GetThreadDraft(threadID)
	if err != nil {
		return Draft{}, err
	}

	draft := Draft{
		ThreadID:      row.ThreadID,
		Content:       row.Content,
		AttachmentIDs: []string{},
		TerminalChips: []TerminalChip{},
		UpdatedAt:     row.UpdatedAt,
	}
	if row.Attachments != "" {
		if err := json.Unmarshal([]byte(row.Attachments), &draft.AttachmentIDs); err != nil {
			return Draft{}, fmt.Errorf("get draft: decode attachment ids: %w", err)
		}
	}
	if draft.AttachmentIDs == nil {
		draft.AttachmentIDs = []string{}
	}
	if row.TerminalChips != "" {
		if err := json.Unmarshal([]byte(row.TerminalChips), &draft.TerminalChips); err != nil {
			return Draft{}, fmt.Errorf("get draft: decode terminal chips: %w", err)
		}
	}
	if draft.TerminalChips == nil {
		draft.TerminalChips = []TerminalChip{}
	}
	if row.PendingPlanImplementation != "" {
		var src SourceProposedPlan
		if err := json.Unmarshal([]byte(row.PendingPlanImplementation), &src); err != nil {
			return Draft{}, fmt.Errorf("get draft: decode source proposed plan: %w", err)
		}
		draft.SourceProposedPlan = &src
	}
	if draft.NextSession, err = decodeNextSession(row.NextSession); err != nil {
		return Draft{}, fmt.Errorf("get draft: %w", err)
	}
	return draft, nil
}

// DeleteEmptyDraftThread removes a materialized chat/plan draft row after the
// composer is cleared. It returns false when the thread has gained durable
// state or is currently active.
//
//ao:scope threads:operate
func (a *App) DeleteEmptyDraftThread(threadID string) (bool, error) {
	if a.store == nil {
		return false, fmt.Errorf("draft store not initialized")
	}
	unlock := a.threadLocks().Lock(threadID)
	defer unlock()
	if err := a.threadApplication().CheckMutable(threadID); err != nil {
		return false, err
	}
	if a.hasActiveSession(threadID) {
		return false, nil
	}
	empty, err := a.store.IsEmptyDraftThread(threadID)
	if err != nil {
		return false, err
	}
	if !empty {
		return false, nil
	}

	var errs []error
	if err := a.stopSessionLocked(threadID); err != nil {
		errs = append(errs, fmt.Errorf("stop session: %w", err))
	}
	if a.terminals != nil {
		if err := a.terminals.CloseThread(threadID); err != nil {
			errs = append(errs, fmt.Errorf("close terminals: %w", err))
		}
	}
	if err := a.closeThreadBrowserPages(threadID); err != nil {
		errs = append(errs, fmt.Errorf("close browser pages: %w", err))
	}
	a.clearAutoReconnectAttempted(threadID)
	unlockMutation, err := a.threadApplication().LockMutable(a.lifeCtx(), threadID)
	if err != nil {
		return false, err
	}
	defer unlockMutation()
	// Upload publication or another frontend's draft save may have won
	// while the provider/terminal cleanup ran outside the mutation lock.
	if empty, err := a.store.IsEmptyDraftThread(threadID); err != nil || !empty {
		return false, err
	}
	// A command run from an empty composer leaves the draft empty while it
	// runs; its output is about to become the thread's first message.
	if a.shellCommands != nil && a.shellCommands.ActiveRunID(threadID) != "" {
		return false, nil
	}
	if err := a.cleanupThreadAttachmentFiles(threadID); err != nil {
		errs = append(errs, fmt.Errorf("cleanup attachments: %w", err))
	}
	if a.replay != nil {
		if err := a.replay.RemoveThreadLog(threadID); err != nil {
			errs = append(errs, fmt.Errorf("cleanup replay log: %w", err))
		}
	}
	// A session started for the draft wrote its memory plan and ran the
	// hook, which recorded what it showed.
	if err := a.deleteMemoryFiles(threadID); err != nil {
		errs = append(errs, fmt.Errorf("cleanup memory files: %w", err))
	}
	if len(errs) > 0 {
		return false, fmt.Errorf("delete empty draft thread %s: %w", threadID, errors.Join(errs...))
	}

	// A linked thread is real (store threadRealClause), so no link ends
	// here: the delete refuses it.
	deleted, err := a.store.DeleteEmptyDraftThread(threadID)
	if err != nil {
		return false, err
	}
	if !deleted {
		return false, nil
	}
	// As in DeleteThread: a page a companion action opened after the close
	// above is left to this one.
	var closeErr error
	if err := a.closeThreadBrowserPages(threadID); err != nil {
		closeErr = fmt.Errorf("delete empty draft thread %s: close browser pages opened during the delete: %w", threadID, err)
	}
	a.forgetThreadMCP(threadID)
	a.forgetUnsavedThreadRows(threadID)
	a.broadcastThreadDeleted(threadID)
	return true, closeErr
}

func (a *App) composerDraftFromUserItemWithClonedAttachments(threadID string, userItem store.Item, updatedAt int64) (store.ThreadDraft, error) {
	part, err := a.draftPartWithClonedAttachments(threadID, userItem, updatedAt)
	if err != nil {
		return store.ThreadDraft{}, err
	}
	return composerdraft.FromParts(threadID, part.Content, part.AttachmentIDs, part.SourceProposedPlan, updatedAt)
}

// draftPartWithClonedAttachments projects a user item into a draft part for
// threadID, its attachments copied into that thread.
func (a *App) draftPartWithClonedAttachments(threadID string, userItem store.Item, updatedAt int64) (composerdraft.Part, error) {
	meta, err := usermessage.FromItem(userItem)
	if err != nil {
		return composerdraft.Part{}, err
	}
	attachmentIDs, err := a.cloneUserMessageAttachmentsForDraft(threadID, userItem.ThreadID, meta.Attachments, updatedAt)
	if err != nil {
		return composerdraft.Part{}, err
	}
	return composerdraft.Part{Content: userItem.Summary, AttachmentIDs: attachmentIDs, SourceProposedPlan: meta.SourceProposedPlan}, nil
}

func (a *App) cloneUserMessageAttachmentsForDraft(
	targetThreadID string,
	sourceThreadID string,
	attachments []userMessageAttachmentMeta,
	createdAt int64,
) ([]string, error) {
	if len(attachments) == 0 {
		return []string{}, nil
	}
	if a.attachments == nil {
		return nil, fmt.Errorf("attachment store not initialized")
	}
	if strings.TrimSpace(sourceThreadID) == "" {
		sourceThreadID = targetThreadID
	}
	clonedIDs := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		sourceAttachmentID := strings.TrimSpace(attachment.ID)
		if sourceAttachmentID == "" {
			continue
		}
		if sourceThreadID == targetThreadID {
			clonedIDs = append(clonedIDs, sourceAttachmentID)
			continue
		}
		// Copied on disk, not round-tripped through base64 Upload: the
		// store already accepted these bytes, so re-validating them would
		// re-DERIVE a kind the original write settled — and a 50 MiB file
		// would sit in memory twice on its way to the same place.
		cloned, err := a.attachments.CopyToThread(sourceThreadID, targetThreadID, sourceAttachmentID, createdAt)
		if err != nil {
			return nil, fmt.Errorf("clone draft attachment %s: %w", sourceAttachmentID, err)
		}
		clonedIDs = append(clonedIDs, cloned.ID)
	}
	return clonedIDs, nil
}
