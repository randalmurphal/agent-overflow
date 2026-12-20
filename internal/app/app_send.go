package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"time"

	"agent-overflow/internal/agentmeta"
	attachmentstore "agent-overflow/internal/attachment"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/flushqueue"
	"agent-overflow/internal/planrevision"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/sessionswitch"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowhost"
	"github.com/google/uuid"
)

// Local aliases so the rest of main can keep using the short names.
type userMessageMeta = usermessage.Meta
type userMessageAttachmentMeta = usermessage.AttachmentMeta

// SourceProposedPlan records that a user follow-up is acting on a specific
// immutable proposed-plan item. It is traceability metadata, not prompt text.
type SourceProposedPlan = store.ProposedPlanSourceRef
type SourceDiffReview = store.DiffReviewSourceRef

type sendMessageOptions struct {
	// onUserMessageReady publishes a prepared replacement and its committed cut together.
	// When set, provider startup finishes before the user row is published.
	onUserMessageReady           func(store.Item)
	ConsumeDraft                 *DraftSnapshot
	AttachmentIDs                []string
	RuntimeMode                  string
	SourceProposedPlan           *SourceProposedPlan
	RevisionSourceProposedPlan   *SourceProposedPlan
	RevisionSourceCommentIDs     []string
	RevisionSourceDiffReview     *SourceDiffReview
	RevisionSourceDiffCommentIDs []string
	OutputSchema                 json.RawMessage
	// SendID is the client-minted idempotency id of one composer send. Empty
	// for every app-internal caller, which is what keeps them out of each
	// other's way. See app_send_idempotency.go.
	SendID string
	// Admission is what the send does when the thread is working.
	Admission sendAdmission
	// KillRunningBackgroundTasks is the person's consent to kill running
	// background work when the send starts the next session its draft
	// staged (DraftSnapshot.NextSession).
	KillRunningBackgroundTasks bool
	// PreserveDraft keeps the thread's durable composer draft. Set by callers
	// (workflow wakes, plan/diff/PR review-comment sends) whose text did not
	// come from the composer: a user composer send consumes the draft, while a
	// non-composer send must not silently destroy unsent composer text.
	PreserveDraft bool
	// ExpandComposerCommands admits a leading `/command` word for send-time
	// expansion (D31). Explicit opt-in, set ONLY where text a human typed
	// into a composer enters the app: the bound SendMessage /
	// SendMessageWithOptions wire methods and the
	// flush-queue dispatch of previously queued composer text. Every
	// app-internal caller (workflow wake, seeded triage/PR turns,
	// schema-driven phase sends) leaves it false by
	// default, so a new internal send path can never expand a `/…` opener
	// in a prompt the app itself wrote just by forgetting a flag.
	ExpandComposerCommands bool
	// Origin and OriginThread attribute the row to the agent thread that
	// asked for it (agentmeta.OriginAgentThread). Set only by the thread
	// tools' request send; every other caller leaves them empty.
	Origin       string
	OriginThread *agentmeta.OriginThread
	// OriginWake attributes a report the app writes (agentmeta.OriginWake),
	// with Origin agentmeta.OriginAgentWake.
	OriginWake *agentmeta.OriginWake
	// onDurable runs once a QUEUED message has either reached the provider
	// or been restored into the composer after a session death. It is the
	// only hook an app-internal injector gets on the queued path, where the
	// send returns before the message exists as a row. Ignored on the idle
	// path, whose caller already has the persisted item. session is the
	// token of the session the message was written to, empty when it was
	// restored instead.
	onDurable func(session string)
	// onPlaced runs under the thread action lock once placement admits a send
	// that opens a turn, before the session starts and the provider is
	// written.
	onPlaced func()
	// onSessionDispatch runs on the idle path immediately before the provider
	// write, with the token of the session the message is written to: the
	// session the returned item went to, which the thread's live session may
	// no longer be by the time the send returns.
	onSessionDispatch func(session string)
	// onProviderDispatch runs under the provider-account read lock immediately
	// before the provider write. It exists so an observer can attribute an error
	// emitted as soon as stdin is written to the exact account generation that
	// sent the turn; reading the session after Send returns is already too late.
	onProviderDispatch func(workflowhost.DispatchIdentity)
}

// sendAdmission is what a send does when its thread is working: a turn is
// open, a message waits for its turn to start, or a queued message has not
// reached the provider. The thread's live state decides it under the
// thread action lock (resolveUserMessagePlacement); a client's last observed
// turn state cannot.
type sendAdmission uint8

const (
	// admitDirect opens a turn of its own. Every app-internal send that
	// does not come from a person or an agent uses it.
	admitDirect sendAdmission = iota
	// admitQueueing queues behind the work: an agent's request, a shell
	// command's output and the harness's send.
	admitQueueing
	// admitPerson is the person's composer send: it queues behind the work
	// as admitQueueing does, except that the message that opens the session
	// a switch started goes ahead of the queue (messagePerson).
	admitPerson
	// admitAtRest refuses, recording nothing, so an accepted message's row
	// is placed in a turn of its own: the harness's awaited send.
	admitAtRest
)

// userMessageInputs is the projection of fields shared by every
// user-message entry point (send, steer, flush). The shape is
// sendMessageOptions minus RuntimeMode and matches flushQueuePayload's
// data fields — by the time the flush trigger fires, the round's
// runtime mode is already established so it never carries one.
type userMessageInputs struct {
	attachmentIDs                []string
	sourceProposedPlan           *SourceProposedPlan
	revisionSourceProposedPlan   *SourceProposedPlan
	revisionSourceCommentIDs     []string
	revisionSourceDiffReview     *SourceDiffReview
	revisionSourceDiffCommentIDs []string
	// expandComposerCommands admits a leading `/command` word for
	// send-time expansion (D31). True for everything a human typed into a
	// composer — direct send, Codex steer, queued flush — and false for
	// app-internal injectors (the workflow wake, schema-driven workflow
	// sends), whose text did not come from a composer and must reach the
	// provider byte-for-byte as composed.
	expandComposerCommands bool
	// sendID rides through to the persisted row's meta, which is what makes
	// the message its own idempotency record (app_send_idempotency.go).
	sendID string
	// origin and originThread attribute a row the app wrote on an agent's
	// behalf (`agent-thread`). Empty for everything a person typed, which
	// is what keeps the chip off ordinary rows.
	origin       string
	originThread *agentmeta.OriginThread
	originWake   *agentmeta.OriginWake
	// joinedParts are a requeued joined row's members, which the wire text
	// marks one by one.
	joinedParts []agentmeta.JoinedPart
	// heldBy are the rows an earlier dispatch of this same message landed
	// as and that are still to be retired (a requeue's stale row): the
	// review comments their claims hold are this message's own, so its
	// resolution reads them as drafts.
	heldBy []string
	// textBeforeReviewComments, when set, says the content already renders
	// its diff review comments: it is the summary of the row an earlier
	// dispatch of the message landed as (flushqueue.Payload). The content
	// is sent as it is, and the message claims renderedReviewComments
	// again instead of rendering revisionSourceDiffCommentIDs.
	textBeforeReviewComments *string
	renderedReviewComments   []flushqueue.RenderedReviewComments
}

var errEmptyUserMessage = errors.New("enter a message or attach a file before sending")

// Check admission before queue/draft/runtime effects. References and mode/schema
// options are metadata, not provider input; attachments and selected revision
// comments are resolved into input later by resolveUserMessageEnvelope.
func validateUserMessageInput(content string, attachmentIDs, planCommentIDs, diffCommentIDs []string) error {
	if strings.TrimSpace(content) != "" {
		return nil
	}
	for _, ids := range [][]string{attachmentIDs, planCommentIDs, diffCommentIDs} {
		for _, id := range ids {
			if strings.TrimSpace(id) != "" {
				return nil
			}
		}
	}
	return errEmptyUserMessage
}

// resolvedUserMessage bundles everything resolveUserMessageEnvelope
// produces: the (possibly comment-appended) content, the loaded
// attachments in both provider and store shape, the validated
// plan/diff references and their comment id lists, and the marshaled
// userMessageMeta the caller writes into store.Item.Meta.
type resolvedUserMessage struct {
	content string
	// providerContent is what goes on the wire. It equals content except
	// when a composer command expanded (D31), where it carries the typed
	// text followed by the command's context block. Every entry point
	// persists `content` and sends `providerContent` — the pair exists so
	// a send path cannot accidentally store the block or ship the message
	// without it.
	providerContent string
	// command is the composer command that expanded, without its slash
	// ("workflow"), or "" when the message invoked none. Recorded in the
	// stored item's meta.
	command string
	// shellCommand reports that content is the typed invocation of a shell
	// output attachment and nothing else.
	shellCommand           bool
	providerAttachments    []provider.ImageAttachment
	persistedAttachments   []store.Attachment
	sourcePlan             *SourceProposedPlan
	revisionSourcePlan     *SourceProposedPlan
	revisionPlanCommentIDs []string
	revisionSourceDiff     *SourceDiffReview
	revisionDiffCommentIDs []string
	// reviewDeliveries are the review comments as content carries them, by
	// source; the delivery claims exactly these (claimDiffReviewDelivery).
	reviewDeliveries []reviewDelivery
	// textBeforeReviewComments is content before those drafts were
	// rendered into it, or nil when it renders none
	// (usermessage.Meta.TextBeforeReviewComments).
	textBeforeReviewComments *string
	userMessageMeta          string
}

// resolveUserMessageEnvelope runs the shared prologue that every
// user-message entry point performs before persisting the optimistic
// user_text row: load attachments, resolve the source/revision plan
// references, append revision comments into the content, resolve any
// diff-review revision, and marshal the userMessageMeta.
//
// The returned errors are step-prefixed but unscoped — callers wrap
// them with their entry-point prefix ("send message:", "steer message:")
// or pass them through verbatim (flush queue dispatch).
func (a *App) resolveUserMessageEnvelope(
	threadID, content string,
	inputs userMessageInputs,
) (resolvedUserMessage, error) {
	attachments, err := a.resolveSendMessageAttachments(threadID, inputs.attachmentIDs)
	if err != nil {
		return resolvedUserMessage{}, fmt.Errorf("attachments: %w", err)
	}

	sourcePlan, err := a.resolveSourceProposedPlan(threadID, inputs.sourceProposedPlan, true)
	if err != nil {
		return resolvedUserMessage{}, fmt.Errorf("source proposed plan: %w", err)
	}
	revisionSourcePlan, err := a.resolveSourceProposedPlan(threadID, inputs.revisionSourceProposedPlan, false)
	if err != nil {
		return resolvedUserMessage{}, fmt.Errorf("revision source proposed plan: %w", err)
	}
	if revisionSourcePlan == nil && len(inputs.revisionSourceCommentIDs) > 0 {
		return resolvedUserMessage{}, fmt.Errorf("revision comments require a source proposed plan")
	}
	revisionSourceDiff, err := a.resolveSourceDiffReview(threadID, inputs.revisionSourceDiffReview)
	if err != nil {
		return resolvedUserMessage{}, fmt.Errorf("revision source diff review: %w", err)
	}
	if revisionSourceDiff == nil && len(inputs.revisionSourceDiffCommentIDs) > 0 {
		return resolvedUserMessage{}, fmt.Errorf("diff review comments require a source diff review")
	}

	revisionCommentIDs := inputs.revisionSourceCommentIDs
	if revisionSourcePlan != nil && len(revisionCommentIDs) > 0 {
		nextContent, commentIDs, err := a.appendPlanRevisionCommentsToContent(threadID, content, revisionSourcePlan.ItemID, revisionCommentIDs)
		if err != nil {
			return resolvedUserMessage{}, fmt.Errorf("revision comments: %w", err)
		}
		content = nextContent
		revisionCommentIDs = commentIDs
	}
	revisionDiffCommentIDs := inputs.revisionSourceDiffCommentIDs
	var reviewDeliveries []reviewDelivery
	var textBeforeReviewComments *string
	if inputs.textBeforeReviewComments != nil {
		// The content renders its comments already, with the hunk excerpts
		// the meta does not keep; rendering them again would send each
		// twice. The comment ids stay on the meta as provenance.
		before := *inputs.textBeforeReviewComments
		textBeforeReviewComments = &before
		reviewDeliveries, err = a.renderedReviewDeliveries(threadID, inputs.renderedReviewComments)
		if err != nil {
			return resolvedUserMessage{}, err
		}
	} else if revisionSourceDiff != nil && len(revisionDiffCommentIDs) > 0 {
		heldBy := store.DiffReviewMessageRows{ThreadID: threadID, ItemIDs: inputs.heldBy}
		nextContent, comments, err := a.appendDiffReviewCommentsToContent(diffReviewSourceOwner(revisionSourceDiff), content, revisionSourceDiff.Scope, revisionSourceDiff.SourceKey, revisionDiffCommentIDs, revisionSourceDiff.PR, heldBy)
		if err != nil {
			return resolvedUserMessage{}, fmt.Errorf("diff review comments: %w", err)
		}
		before := strings.TrimSpace(content)
		textBeforeReviewComments = &before
		content = nextContent
		reviewDeliveries = []reviewDelivery{{source: revisionSourceDiff, comments: comments}}
		revisionDiffCommentIDs = make([]string, 0, len(comments))
		for _, comment := range comments {
			revisionDiffCommentIDs = append(revisionDiffCommentIDs, comment.ID)
		}
	}
	if revisionSourceDiff != nil && revisionSourceDiff.PR != nil {
		// The per-comment hunk excerpts are prompt inputs already baked into
		// content above; persisting them again in the item meta would bloat
		// every PR-scope send's row. Keep only the PR identity.
		strippedPR := *revisionSourceDiff.PR
		strippedPR.Comments = nil
		strippedRef := *revisionSourceDiff
		strippedRef.PR = &strippedPR
		revisionSourceDiff = &strippedRef
	}

	// Composer command expansion (D31) runs last so the block lands after
	// everything the message already carries, and BEFORE the meta is
	// marshaled so the recognised command is recorded on the row. A
	// resolution failure aborts the whole send: the caller has not yet
	// persisted the user row, so the composer restores the draft and shows
	// the error rather than silently sending the message without the
	// context it asked for.
	providerContent, command, err := a.wireText(threadID, content, usermessage.Meta{
		ExpandComposerCommands: inputs.expandComposerCommands,
		Origin:                 inputs.origin,
		OriginThread:           inputs.originThread,
		OriginWake:             inputs.originWake,
		JoinedParts:            inputs.joinedParts,
	}, attachments.isInvocation(content))
	if err != nil {
		return resolvedUserMessage{}, err
	}
	providerContent = attachments.promptText([]string{providerContent}, "")

	userMeta, err := usermessage.Marshal(usermessage.Input{
		Attachments:            attachments.records,
		SourcePlan:             sourcePlan,
		RevisionSourcePlan:     revisionSourcePlan,
		RevisionCommentIDs:     revisionCommentIDs,
		RevisionSourceDiff:     revisionSourceDiff,
		RevisionDiffCommentIDs: revisionDiffCommentIDs,
		Command:                command,
		ExpandComposerCommands: inputs.expandComposerCommands,
		SendID:                 inputs.sendID,
		Origin:                 inputs.origin,
		OriginThread:           inputs.originThread,
		OriginWake:             inputs.originWake,

		TextBeforeReviewComments: textBeforeReviewComments,
	})
	if err != nil {
		return resolvedUserMessage{}, fmt.Errorf("user meta: %w", err)
	}

	return resolvedUserMessage{
		content:                content,
		providerContent:        providerContent,
		command:                command,
		shellCommand:           attachments.isInvocation(content),
		providerAttachments:    attachments.images,
		persistedAttachments:   attachments.records,
		sourcePlan:             sourcePlan,
		revisionSourcePlan:     revisionSourcePlan,
		revisionPlanCommentIDs: revisionCommentIDs,
		revisionSourceDiff:     revisionSourceDiff,
		revisionDiffCommentIDs: revisionDiffCommentIDs,
		reviewDeliveries:       reviewDeliveries,

		textBeforeReviewComments: textBeforeReviewComments,
		userMessageMeta:          userMeta,
	}, nil
}

// rowWireText is a stored user row's text as its dispatch put it on the
// wire, without file attachment lines.
func (a *App) rowWireText(threadID, content, metaJSON string) (string, error) {
	meta, err := usermessage.FromItem(store.Item{Meta: metaJSON})
	if err != nil {
		return "", err
	}
	var commands []string
	for _, attachment := range meta.Attachments {
		if attachment.Shell != nil {
			commands = append(commands, attachment.Shell.Command)
		}
	}
	text, _, err := a.wireText(threadID, content, meta, usermessage.IsShellInvocation(content, commands))
	return text, err
}

// wireText is content with meta as the model receives it, before file
// attachment lines, and the composer command it expanded. A message the
// app or an agent wrote opens with its sender and ends with the end line,
// member by member when it is joined (agentmeta.WireText); the stored
// row stays as written. A person's composer command expands after that,
// except in a shell command (shellInvocation), which is not prose: a
// `/word` in it is a path, not a composer command to expand. The
// assistant's handoff a row carries (usermessage.Meta.HandOffBlock) comes
// first, as a part the app wrote, as sendMessageLocked put it there.
func (a *App) wireText(threadID, content string, meta usermessage.Meta, shellInvocation bool) (text, command string, err error) {
	here, _ := a.backendIdentity()
	text = agentmeta.WireText(content, meta.Agent(), here)
	if meta.ExpandComposerCommands && !shellInvocation {
		if text, command, err = a.expandComposerCommand(threadID, text); err != nil {
			return "", "", fmt.Errorf("composer command: %w", err)
		}
	}
	return agentmeta.WithAppNote(meta.HandOffBlock, text), command, nil
}

// sendMessagePrepared is what sendMessageWithOptions resolves BEFORE it
// takes the per-thread action lock. Neither field can be produced inside
// the critical section: an invalid runtime mode has to be rejected
// before the workflow takeover detaches a run, and the takeover
// preparation itself round-trips the engine command loop, which
// re-acquires this thread's action lock.
//
// The zero value is the correct input for a caller that already holds
// the lock and has neither concern — no runtime-mode override, no
// workflow takeover (see RevertConversationAndResendMessage, which
// rejects workflow-mode threads outright rather than reaching the
// takeover machinery from inside the lock).
type sendMessagePrepared struct {
	runtimeMode    provider.RuntimeMode
	hasRuntimeMode bool
	// takeoverItemID names the workflow item prepareWorkflowTakeoverSend
	// detached for user steering. Empty for every non-workflow send; the
	// locked tail re-verifies it once the lock is held.
	takeoverItemID string
	// handOff, set by a person's send, receives the handoff its first
	// message in an assistant's next thread ran (handOffToNextThread), for
	// the caller to finish once the critical section is released. Nil
	// moves no assistant.
	handOff **nextThreadHandOff
}

// ctx bounds the per-thread action lock wait and, downstream, a lazy start's
// join on an in-flight start — the two waits that have performed no side
// effects when they are abandoned. It never reaches the provider write: a
// cancelled send would be indistinguishable from a delivered one. The wire
// entry passes context.WithoutCancel(ctx) so the caller's client identity
// still reaches the draft delete; in-process callers pass context.Background().
func (a *App) sendMessageWithOptions(
	ctx context.Context, threadID string, content string, opts sendMessageOptions,
) (store.Item, error) {
	if a.shuttingDown.Load() {
		return store.Item{}, ErrShuttingDown
	}
	if err := validateUserMessageInput(content, opts.AttachmentIDs, opts.RevisionSourceCommentIDs, opts.RevisionSourceDiffCommentIDs); err != nil {
		// A retry still returns its accepted receipt, even if the caller has
		// since cleared its composer. Check before workflow takeover too.
		if record, found, lookupErr := a.findRecordedSend(threadID, opts.SendID); lookupErr != nil {
			return store.Item{}, lookupErr
		} else if found {
			if record.dispatched {
				return record.item, nil
			}
			return store.Item{}, nil
		}
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}

	runtimeMode, hasRuntimeMode, err := threadmode.ParseOptionalRuntime(opts.RuntimeMode)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	prepared := sendMessagePrepared{runtimeMode: runtimeMode, hasRuntimeMode: hasRuntimeMode}

	// Workflow phase threads: a user send steers a taken-over run. The
	// preparation round-trips the engine command loop, whose takeover
	// teardown interrupts the live phase turn via InterruptTurn — and
	// InterruptTurn acquires this thread's action lock. Holding the lock
	// across that round-trip deadlocks, so preparation runs BEFORE the
	// critical section and is re-verified cheaply once the lock is held
	// (RegisterTakeover is idempotent for a live registration and fails
	// typed when the takeover raced away in between).
	if len(opts.OutputSchema) == 0 {
		peek, err := a.store.GetThread(threadID)
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: load thread: %w", err)
		}
		if peek.Mode == threadmode.ModeWorkflow {
			// Takeover is itself a side effect and must run outside the
			// action lock. Public wrappers already hold SendID admission;
			// a retry must not detach a workflow started after its send.
			if record, found, err := a.findRecordedSend(threadID, opts.SendID); err != nil {
				return store.Item{}, err
			} else if found {
				return record.item, nil
			}
			itemID, err := a.prepareWorkflowTakeoverSend(ctx, peek, opts.Admission == admitAtRest)
			if err != nil {
				return store.Item{}, fmt.Errorf("send message: %w", err)
			}
			prepared.takeoverItemID = itemID
		}
	}

	// The person's first send in an assistant's next thread moves the
	// assistant there, inside the critical section once the message is
	// admitted (sendMessageLocked); what waits in the old thread's
	// composer follows once the lock is released.
	var handOff *nextThreadHandOff
	if opts.Origin == "" {
		prepared.handOff = &handOff
		defer func() {
			if handOff != nil {
				a.finishNextThreadHandOff(handOff)
			}
		}()
	}

	// Work this message starts on a thread at rest is a run of its own, and
	// on an owned worker the person's or another thread's is its spawner's.
	workDone, err := a.beginWork(ctx, threadID)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	defer workDone()

	// Per-thread critical section: only one Send per thread at a time.
	// This keeps the runtime-mode update, turn-index read, optimistic
	// user-item persist, lazy session start, pending-send registration, and
	// provider dispatch sequence atomic for a single thread while letting
	// different threads proceed in parallel.
	unlock, err := a.threadLocks().LockCtx(ctx, threadID)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: thread %s: %w", threadID, err)
	}
	defer unlock()

	return a.sendMessageLocked(ctx, threadID, content, opts, prepared)
}

// sendMessageLocked is the send pipe's critical section: runtime-mode
// update, envelope resolution, optimistic user-item persist, lazy
// session start, pending-send registration, and provider dispatch. The
// CALLER must already hold a.threadLocks().Lock(threadID) — it is split
// out so a saga that has to hold that lock across more than a send (the
// edit-and-resend revert) can dispatch the send inside its own critical
// section instead of dropping the lock and racing the window.
func (a *App) sendMessageLocked(
	ctx context.Context, threadID string, content string,
	opts sendMessageOptions, prepared sendMessagePrepared,
) (item store.Item, err error) {
	endAdmission, admitErr := a.workAdmission.begin(ctx)
	if admitErr != nil {
		return store.Item{}, admitErr
	}
	defer endAdmission()

	// The test seam lives at the narrowest waist every send path passes
	// through, not at the outer entry point: a saga that dispatches its
	// send here (RevertConversationAndResendMessage) would otherwise
	// bypass a test's stub and drive a real provider session.
	if a.sendMessageFn != nil {
		nudge, err := a.beginNudge(threadID, opts)
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		if err := a.sendMessageFn(threadID, content, opts.AttachmentIDs); err != nil {
			return store.Item{}, err
		}
		nudge.accepted(a)
		return store.Item{}, nil
	}
	// The operation journal outlives the provider process and the frontend
	// that requested a move. Check under the action lock before any new send
	// side effect, including queue registration or lazy provider startup.
	if err := a.store.CheckThreadTransferAccess(threadID); err != nil {
		return store.Item{}, err
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: load thread: %w", err)
	}
	if err := a.store.CheckThreadExecutionAccess(thread); err != nil {
		return store.Item{}, err
	}
	if err := refuseAskCopyMessage(thread, opts); err != nil {
		return store.Item{}, err
	}

	// Idempotency, first thing inside the lock and before ANY side effect:
	// no runtime-mode write, no takeover registration, no session start, and
	// above all no provider write. A repeated frame is answered with what
	// the first one produced. See app_send_idempotency.go.
	if record, found, err := a.findRecordedSend(threadID, opts.SendID); err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	} else if found {
		if record.dispatched {
			return record.item, nil
		}
		// The message is still on the queue, which is the outcome the first
		// frame produced and the one this caller is asking for again. It is
		// not a `user_text` row yet, so there is no item to return; the
		// thread view the bound method reads back is unaffected either way.
		return store.Item{}, nil
	}

	ctx, err = a.admitPersonOperation(ctx, threadID)
	if err != nil {
		return store.Item{}, err
	}
	if err := validateUserMessageInput(content, opts.AttachmentIDs, opts.RevisionSourceCommentIDs, opts.RevisionSourceDiffCommentIDs); err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	if !opts.PreserveDraft {
		if err := a.refuseSendOfMovedDraft(threadID, opts.ConsumeDraft); err != nil {
			return store.Item{}, err
		}
		if err := a.requireSnapshotStagesTheDraftsSession(threadID, opts.ConsumeDraft); err != nil {
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
	}
	// A nudge's run is recorded once its message is accepted, queued or
	// written to the provider, and never for a repeated frame (above).
	nudge, err := a.beginNudge(threadID, opts)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	defer func() {
		if err == nil {
			nudge.accepted(a)
		}
	}()

	// Again under the action lock, which every mode change and turn start
	// takes: the thread may have been widened, or a turn started, since the
	// caller was authorized.
	if err := a.requireAutonomyForThread(ctx, threadID, opts.RuntimeMode); err != nil {
		return store.Item{}, err
	}
	// The admissions that read only the input and the provider the message
	// goes to run before the staged switch below, so a refused message
	// ends no session. The staged session's provider is the one it goes to.
	target := thread.Provider
	if opts.ConsumeDraft != nil && !opts.ConsumeDraft.NextSession.IsZero() {
		target = opts.ConsumeDraft.NextSession.Provider
	}
	reviewTarget, isCodexReview, err := codexReviewAdmission(target, content, opts)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	// A person's send whose draft staged the next session starts it before
	// anything of the message happens, so the message is the next session's
	// first and carries its opening block. The switch refuses a turn that
	// has not ended, so this message never queues behind one, and it goes
	// ahead of the messages the queue holds (messagePerson). Its commit
	// takes the staged session from the draft, and the consume below
	// compares what is left.
	if opts.ConsumeDraft != nil && !opts.ConsumeDraft.NextSession.IsZero() {
		if thread, err = a.startStagedSession(ctx, threadID, opts.ConsumeDraft.NextSession, opts.KillRunningBackgroundTasks); err != nil {
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		consumed := *opts.ConsumeDraft
		consumed.NextSession = sessionswitch.Choice{}
		opts.ConsumeDraft = &consumed
		if a.sendStageFn != nil {
			a.sendStageFn(threadID, "switched")
		}
	}
	// Before placement, so a queued message runs in the mode its caller was
	// authorized for (requireAutonomyForThread judges the override): the
	// queue dispatches under the thread's mode. A change into read-only that
	// stops an agy turn leaves the thread idle, and the message goes direct.
	if prepared.hasRuntimeMode {
		if err := a.applyRuntimeModeLocked(threadID, prepared.runtimeMode); err != nil {
			return store.Item{}, fmt.Errorf("send message: runtime mode: %w", err)
		}
		if thread, err = a.store.GetThread(threadID); err != nil {
			return store.Item{}, fmt.Errorf("send message: load thread: %w", err)
		}
	}

	intent := messageDirect
	switch opts.Admission {
	case admitQueueing:
		intent = messageComposer
	case admitPerson:
		intent = messagePerson
	case admitAtRest:
		intent = messageAtRest
	case admitDirect:
	}
	placement, err := a.resolveUserMessagePlacement(thread, intent)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: placement: %w", err)
	}
	if !placement.queue && opts.onPlaced != nil {
		opts.onPlaced()
	}
	if a.sendStageFn != nil && !placement.queue {
		a.sendStageFn(threadID, "placed")
	}
	if placement.queue {
		_, err := a.registerQueueItem(threadID, content, SendMessageOptions{
			ConsumeDraft:                 opts.ConsumeDraft,
			AttachmentIDs:                opts.AttachmentIDs,
			SourceProposedPlan:           opts.SourceProposedPlan,
			RevisionSourceProposedPlan:   opts.RevisionSourceProposedPlan,
			RevisionSourceCommentIDs:     opts.RevisionSourceCommentIDs,
			RevisionSourceDiffReview:     opts.RevisionSourceDiffReview,
			RevisionSourceDiffCommentIDs: opts.RevisionSourceDiffCommentIDs,
			SendID:                       opts.SendID,
		}, injectedQueueOptions{
			expandComposerCommands: opts.ExpandComposerCommands,
			preserveDraft:          opts.PreserveDraft,
			origin:                 opts.Origin,
			originThread:           opts.OriginThread,
			originWake:             opts.OriginWake,
			onDurable:              opts.onDurable,
		})
		return store.Item{}, err
	}

	thread, err = a.store.GetThread(threadID)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: load thread: %w", err)
	}
	// Before this send's own row is written, which would count as a prompt
	// waiting for its turn.
	if err := a.moveSessionForAccessLocked(thread); err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	if len(opts.OutputSchema) == 0 && thread.Mode == threadmode.ModeWorkflow {
		if prepared.takeoverItemID == "" {
			return store.Item{}, fmt.Errorf("send message: workflow takeover: thread entered workflow mode mid-send; retry")
		}
		if err := a.workflowApplication().RegisterTakeoverLocked(ctx, prepared.takeoverItemID, threadID); err != nil {
			return store.Item{}, fmt.Errorf("send message: workflow takeover: %w", err)
		}
	}

	// implemented_at is durable UI/history state, not a send-time lock.
	// An explicit source-plan send is still valid after the plan is marked
	// accepted, including restored drafts after a conversation revert.
	resolved, err := a.resolveUserMessageEnvelope(threadID, content, userMessageInputs{
		attachmentIDs:                opts.AttachmentIDs,
		sourceProposedPlan:           opts.SourceProposedPlan,
		revisionSourceProposedPlan:   opts.RevisionSourceProposedPlan,
		revisionSourceCommentIDs:     opts.RevisionSourceCommentIDs,
		revisionSourceDiffReview:     opts.RevisionSourceDiffReview,
		revisionSourceDiffCommentIDs: opts.RevisionSourceDiffCommentIDs,
		expandComposerCommands:       opts.ExpandComposerCommands,
		sendID:                       opts.SendID,
		origin:                       opts.Origin,
		originThread:                 opts.OriginThread,
		originWake:                   opts.OriginWake,
	})
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	content = resolved.content
	// The wire payload and the persisted row diverge only here: a `/command`
	// send puts the command's context block on the wire (D31) and keeps the
	// typed text in the transcript, the draft-rename heuristic, and the
	// generated thread title below.
	providerContent := resolved.providerContent
	providerAttachments := resolved.providerAttachments
	persistedAttachments := resolved.persistedAttachments
	sourcePlan := resolved.sourcePlan
	userMeta := resolved.userMessageMeta
	if isCodexReview {
		userMeta, err = usermessage.MergeCommand(userMeta, "review")
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: mark /review command: %w", err)
		}
	}

	thread, restoreImplementMode, err := a.beginImplementModeSwitch(thread, sourcePlan)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	// Register the mode-switch rollback BEFORE any fallible work below.
	// beginImplementModeSwitch may have persisted a plan→chat switch, so
	// every early return from here on must be able to roll it back — the
	// defer therefore has to dominate the pre-stamp block, which can return
	// on a MergeProviderItemID error. userMsgKept flips true once the user
	// row lands, at which point the switch is a committed part of the send.
	userMsgKept := false
	defer func() {
		if err != nil && !userMsgKept {
			restoreImplementMode()
		}
	}()

	// Mint the user message id and stamp it onto the row meta BEFORE the
	// optimistic persist and anchor record below, then send it to the
	// provider as the envelope's message id. Claude honours a client-supplied
	// top-level uuid verbatim (see claude.Session.Send), so the row's
	// provider_item_id and the anchor's ProviderUserMessageID both point
	// at the real transcript uuid from the moment of persist — no dependency
	// on the replay echo. This closes the fast send→escape race: a revert
	// firing before the echo arrives still finds a stable id and takes the
	// UUID-keyed slice instead of the ordinal-walk fallback. Gated on Claude
	// and Antigravity (ACP): Codex assigns its own item ids and ignores a
	// supplied uuid, whereas ACP sessions echo UserMessageUUID back as the
	// synthetic transcript confirmation so triage clears pending sends.
	var sendUUID string
	if provider.CapabilitiesForProvider(thread.Provider).EchoesUserMessageID {
		sendUUID = uuid.NewString()
		userMeta, err = usermessage.MergeProviderItemID(userMeta, sendUUID)
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: stamp send uuid: %w", err)
		}
	}
	a.ensureTriageRouter()
	if err := a.ensureProviderAccountReadyForSendLocked(thread); err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	// The message is admitted: its first send in an assistant's next thread
	// moves the assistant here before anything of it lands, so a message
	// refused above moved nothing. A send that waited on this lock meanwhile
	// finds the move done.
	if prepared.handOff != nil {
		if *prepared.handOff, err = a.handOffToNextThread(ctx, threadID); err != nil {
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		if *prepared.handOff != nil {
			if thread, err = a.store.GetThread(threadID); err != nil {
				return store.Item{}, fmt.Errorf("send message: load thread: %w", err)
			}
		}
	}
	hasPriorItems, err := a.store.HasItems(threadID)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: check prior items: %w", err)
	}
	// A message that goes ahead of the queue starts its session before its
	// row lands: a start that fails leaves no turn whose end would hand
	// the queue to a start of its own, so the queue waits for the retry.
	composerTurn := intent == messagePerson && !isCodexReview && opts.onUserMessageReady == nil
	if composerTurn || opts.onUserMessageReady != nil || placement.aheadOfQueue {
		if _, live := a.sessionManager().get(threadID); !live {
			if startErr := a.startSession(ctx, threadID); startErr != nil {
				if composerTurn && !placement.aheadOfQueue {
					a.recordSendFailureAndCompleteTurn(threadID, placement.displayTurn, fmt.Errorf("start session: %w", startErr))
				}
				message := store.Item{ThreadID: threadID, Kind: "user_text", Role: "user", Status: "completed", Summary: content, Meta: userMeta}
				if composerTurn && !placement.aheadOfQueue && errors.Is(startErr, errAssistantSessionGone) && a.assistantHandOffs.add(threadID, message) {
					if opts.ConsumeDraft != nil {
						if e := a.removeThreadDraft(clientOf(ctx), threadID, opts.ConsumeDraft); e != nil {
							return store.Item{}, e
						}
					}
					return store.Item{}, errorsx.Public(transport.ErrCodeAssistantSessionGone, assistantSessionGoneMessage, startErr)
				}
				err = a.sendStartFailed(ctx, threadID, opts, message, false, startErr)
				return store.Item{}, err
			}
		}
	}

	// A request names its work in the sender's text; its footer is
	// routing, and a title or branch named from it would read "Agent
	// request from thread ...".
	namingText := content
	if opts.Origin == agentmeta.OriginAgentThread {
		namingText = threadtools.StripFooter(content)
	}
	// A command says what was run, not what the work is: the first prompt
	// names the branch.
	if !isCodexReview && !resolved.shellCommand {
		a.maybeRenameTemporaryWorktreeBranch(threadID, namingText)
	}

	// Account reconciliation can replace a live provider. Finish it before
	// binding a composer send, or teardown would recover an unwritten input.
	var sess session
	var unlockAccount func()
	if composerTurn {
		sess, unlockAccount, err = a.lockProviderAccountForSendLocked(thread)
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		defer unlockAccount()
	}

	// The index is final once the row lands. Until then a turn the
	// provider starts on its own can take the one placement chose, so it
	// is chosen again and the row persisted under the turn allocation
	// lock. Nothing here waits for the provider event worker.
	unlockAllocation := a.triageRouter().LockTurnAllocation(threadID)
	allocationHeld := true
	releaseAllocation := func() {
		if allocationHeld {
			allocationHeld = false
			unlockAllocation()
		}
	}
	defer releaseAllocation()
	turnIndex := placement.displayTurn
	next, liveStart, nextErr := a.nextSendTurnIndex(threadID)
	if nextErr != nil {
		err = nextErr
		return store.Item{}, fmt.Errorf("send message: resolve turn index: %w", err)
	} else if next > turnIndex {
		turnIndex = next
	}
	if composerTurn {
		intent = messageFlushFallback
	}
	userItemID, err := a.userMessageItemID(threadID, opts.SendID, turnIndex, intent)
	if err != nil {
		return store.Item{}, fmt.Errorf("send message: allocate item id: %w", err)
	}
	// The person's first message in an assistant's next thread tells it
	// that it moved, and the first message of a session a switch started
	// opens it, ahead of the message's text. A command the provider routes
	// goes as typed: text before it would turn it into prose.
	guardSlashCommand := !opts.ExpandComposerCommands || resolved.command != ""
	var block string
	var opening usermessage.SessionOpening
	if prepared.handOff != nil && *prepared.handOff != nil {
		block = (*prepared.handOff).block
	} else if opening, err = a.sessionOpeningBlock(threadID, liveStart); err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	} else {
		block = opening.Block
	}
	if block != "" && !routesToCommand(thread.Provider, providerContent, guardSlashCommand, isCodexReview) {
		providerContent = agentmeta.WithAppNote(block, providerContent)
		if opening.Block != "" {
			userMeta, err = usermessage.MergeSessionOpening(userMeta, opening)
		} else {
			userMeta, err = usermessage.MergeHandOffBlock(userMeta, block)
		}
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: record the opening block: %w", err)
		}
	}

	// The review drafts this message carries are claimed for its turn
	// before its row exists, so a draft another message already took
	// fails the send here, before anything is delivered. A failure before
	// the row lands hands them back; the row's insert settles the claim.
	var claim diffReviewClaims
	if claim, err = a.claimDiffReviewDelivery(threadID, turnIndex, userItemID, resolved, composerTurn); err != nil {
		return store.Item{}, fmt.Errorf("send message: %w", err)
	}
	defer func() {
		if err != nil && !userMsgKept {
			err = errors.Join(err, claim.release(a))
		}
	}()

	now := time.Now().UnixMilli()
	userItem := store.Item{
		ID:        userItemID,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		Kind:      "user_text",
		Role:      "user",
		Status:    "completed",
		Summary:   content,
		Meta:      userMeta,
		CreatedAt: now,
		UpdatedAt: now,
	}
	var recovery triage.FlushQueueMember
	if composerTurn {
		recovery, err = a.beginComposerSend(ctx, userItem, opts)
		if err != nil {
			return store.Item{}, err
		}
		_, expect := providerSendIdentity(sess, userItem.ID, userItem.Meta, sendUUID)
		expect.FirstMessage = !hasPriorItems
		expect.QueueMembers = []triage.FlushQueueMember{recovery}
		a.triageRouter().RegisterPendingFlushTurnStartWithExpectation(threadID, recovery.QueueItemID, userItem, now, expect)
		a.emit(providerQueueFlushedChannel.With(QueueFlushedEvent{ThreadID: threadID, Items: []QueueFlushedItem{{
			QueueItemID: recovery.QueueItemID, UserItemID: userItem.ID, SendID: opts.SendID, Message: content,
		}}}))
	} else {
		// Route through the triage chokepoint so parent_id validation,
		// emit order, and ItemsPersisted metric stay consistent with
		// provider-sourced items.
		if opts.onUserMessageReady != nil {
			userItem, err = a.triageRouter().PersistItemForPublication(userItem, nil)
		} else {
			err = a.triageRouter().PersistItem(userItem, nil)
		}
		if err != nil {
			return store.Item{}, fmt.Errorf("send message: persist user message: %w", err)
		}
		// A live session can start a turn of its own before this send reaches
		// its provider write. Registering the pending send with the row, under
		// the same lock, makes that turn find the message and take its turn
		// rather than open one past it. A cold session registers below, after
		// it starts: no turn of its own can come first.
		if !isCodexReview {
			if live, ok := a.sessionManager().get(threadID); ok {
				_, earlyExpect := providerSendIdentity(live, userItem.ID, userItem.Meta, sendUUID)
				a.triageRouter().RegisterPendingSendWithExpectation(threadID, userItem.ID, turnIndex, earlyExpect)
			}
		}

	}
	userMsgKept = !composerTurn
	releaseAllocation()
	if a.sendStageFn != nil {
		a.sendStageFn(threadID, "persisted")
	}
	if !composerTurn {
		if opts.onUserMessageReady != nil {
			opts.onUserMessageReady(userItem)
			a.emit(triage.ItemStreamChannel.With(triage.NewItemStreamUpsert(userItem)))
		}
		if !hasPriorItems {
			// The first item admits the row to the sidebar list and flips its
			// derived isDraft, and nothing else on this path re-sends the row: a
			// send the user did not make from this screen (an agent's spawn, a
			// queued dispatch, a workflow) would otherwise keep the draft icon in
			// every sidebar, or never reach one that had not listed the draft.
			// An owned worker's row goes out `full`: it has no sidebar row.
			a.announcePlaced(threadID)
		}
		if !opts.PreserveDraft {
			// Attributed to the screen that sent: it has already cleared its
			// composer, and an anonymous frame would make it re-read the row it
			// just consumed. A saga or queue dispatch reaching here carries no
			// identity, and every screen re-reads, as before.
			if draftErr := a.removeThreadDraft(clientOf(ctx), threadID, opts.ConsumeDraft); draftErr != nil {
				log.Printf("send message: delete draft for thread %s: %v", threadID, draftErr)
			}
		}
		a.recordMessageAnchor(userItem)
		// Click-time plan/diff-review acceptance. Sticky: a subsequent
		// sendToProvider failure does NOT revert the marks — the user
		// committed to send and the on-screen badge reflects that, while
		// the failed-send sibling error stays available for retry. See
		// applyProposedPlanAcceptance.
		a.applyProposedPlanAcceptance(threadID, userItem, resolved)
		claim.announce(a)
	}
	defer func() {
		if composerTurn && err != nil && !codex.IsAmbiguousTurnStartTimeout(err) {
			a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
			failed := triage.InterruptedFlush{
				UserItemID: userItem.ID, Content: userItem.Summary, Meta: userItem.Meta, EnqueuedAt: now,
				QueueItemID: recovery.QueueItemID, QueueMembers: []triage.FlushQueueMember{recovery},
			}
			a.restoreInterruptedFlushesForReason(threadID, []triage.InterruptedFlush{failed}, composerRestoreReason(err))
		}
	}()
	if !composerTurn {
		if _, ok := a.sessionManager().get(threadID); !ok {
			if startErr := a.startSession(ctx, threadID); startErr != nil {
				a.recordSendFailureAndCompleteTurn(threadID, turnIndex, fmt.Errorf("start session: %w", startErr))
				err = a.sendStartFailed(ctx, threadID, opts, userItem, true, startErr)
				return store.Item{}, err
			}
			if _, ok := a.sessionManager().get(threadID); !ok {
				err = fmt.Errorf("session unavailable after start for thread %s", threadID)
				a.recordSendFailureAndCompleteTurn(threadID, turnIndex, err)
				return store.Item{}, fmt.Errorf("send message: %w", err)
			}
		}
		// A cold session can finish starting while the user switches accounts in
		// Settings. Its immutable credential snapshot is intentionally allowed to
		// finish, but it must be rechecked before this first turn is dispatched.
		var accountErr error
		sess, unlockAccount, accountErr = a.lockProviderAccountForSendLocked(thread)
		if accountErr != nil {
			err = accountErr
			a.triageRouter().ClearPendingSendForFailure(threadID, userItem.ID)
			a.recordSendFailureAndCompleteTurn(threadID, turnIndex, err)
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		defer unlockAccount()
	}
	if opts.onProviderDispatch != nil {
		opts.onProviderDispatch(workflowhost.DispatchIdentity{
			Provider: sess.Provider, AccountID: sess.CredentialAccountID,
			CredentialGeneration: sess.CredentialGeneration,
		})
	}
	if opts.onSessionDispatch != nil {
		opts.onSessionDispatch(sess.Token)
	}
	if isCodexReview {
		if sess.Codex == nil {
			err = fmt.Errorf("/review is only available on Codex threads")
			a.recordSendFailureAndCompleteTurn(threadID, turnIndex, err)
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		sendCtx, endSend := a.beginThreadSend(threadID)
		defer endSend()
		reviewCtx, cancel := context.WithTimeout(sendCtx, codexReviewRPCTimeout)
		defer cancel()
		if _, startErr := sess.Codex.StartReviewForTurn(
			reviewCtx,
			reviewTarget,
			codex.ReviewRunOptions{TurnIndex: turnIndex},
		); startErr != nil {
			err = fmt.Errorf("start code review: %w", startErr)
			a.recordSendFailureAndCompleteTurn(threadID, turnIndex, err)
			return store.Item{}, fmt.Errorf("send message: %w", err)
		}
		return userItem, nil
	}

	// Register the pending-send marker BEFORE sendToProvider writes to
	// stdin. The wire-init from Claude (or wire turn/started from Codex)
	// can otherwise race ahead of the marker and miss the
	// pending-send-present branch in handleInit / handleUserText. A review
	// deliberately has no marker: its literal command is not a provider user
	// item, and its synthetic visible turn carries TurnIndex directly.
	// The marker is consumed by handleUserText when the matching replay
	// envelope arrives, or cleared on send failure below. The identity the
	// echo matches by — and the wire stamp it rides in on — come from
	// providerSendIdentity, one derivation for every send entry point.
	// A send registered with its row is registered again when the session
	// it was registered against was torn down since (an account switch
	// reconnects Codex here), since teardown clears the registry.
	clientUserMessageID, sendExpect := providerSendIdentity(sess, userItem.ID, userItem.Meta, sendUUID)
	if !composerTurn && !a.triageRouter().HasPendingSend(threadID, userItem.ID) {
		a.triageRouter().RegisterPendingSendWithExpectation(threadID, userItem.ID, turnIndex, sendExpect)
	}

	sendInteractionMode := provider.NormalizeInteractionMode(thread.Mode)
	if err := a.sendToProvider(sess, threadID, providerContent, provider.SendOptions{
		InteractionMode:         sendInteractionMode,
		Attachments:             providerAttachments,
		UserMessageUUID:         sendUUID,
		ClientUserMessageID:     clientUserMessageID,
		OutputSchema:            opts.OutputSchema,
		GuardClaudeSlashCommand: guardSlashCommand,
	}); err != nil {
		if codex.IsRequestWaitCanceled(err, "turn/start") {
			// Stop owns settlement once the write has reached Codex.
			return userItem, nil
		}
		if sendErr := a.resolveDirectSendError(userItem, err); sendErr != nil {
			return store.Item{}, sendErr
		}
	}
	if composerTurn {
		userMsgKept = true
		a.applyProposedPlanAcceptance(threadID, userItem, resolved)
		claim.announce(a)
	}
	if sess.ACP != nil {
		a.syncSessionLaunchInteractionMode(threadID, sess.Token, sendInteractionMode)
	}

	// Wire-driven turn-start: both providers now derive round 1 of the
	// logical turn from native wire signals — Claude from `system/init`
	// (routed through triage.handleInit when a pending-send is present),
	// Codex from `turn/started`. There is no synthetic EventTurnStart
	// emission here.

	if !isCodexReview && !threadmode.IsSagaOwned(thread.Mode) {
		a.maybeGenerateThreadTitleWithAttachments(thread, namingText, persistedAttachments, hasPriorItems)
	}
	return userItem, nil
}

func composerRestoreReason(err error) string {
	if startWriteUnconfirmed(err) {
		return queueRestoredReasonSessionDied
	}
	return queueRestoredReasonNotDelivered
}

func (a *App) beginComposerSend(ctx context.Context, item store.Item, opts sendMessageOptions) (triage.FlushQueueMember, error) {
	member := triage.FlushQueueMember{QueueItemID: "queue:" + uuid.NewString(), SendID: opts.SendID}
	if d := opts.ConsumeDraft; opts.SourceProposedPlan != nil && d != nil && d.Content == "" &&
		len(d.AttachmentIDs) == 0 && len(d.TerminalChips) == 0 && d.SourceProposedPlan == nil {
		member.GeneratedPlan = true
		return member, nil
	}
	meta, err := usermessage.FromItem(item)
	if err != nil {
		return member, err
	}
	payload, err := json.Marshal(requeuePayloadFromMeta(meta))
	if err != nil {
		return member, err
	}
	row := store.FlushQueueItem{
		ID: member.QueueItemID, ThreadID: item.ThreadID, SendID: opts.SendID, Message: item.Summary,
		Payload: payload, EnqueuedAt: item.CreatedAt, DispatchItemID: item.ID,
	}
	var expected *store.ThreadDraft
	if opts.ConsumeDraft != nil {
		draft, e := encodeThreadDraft(item.ThreadID, *opts.ConsumeDraft)
		if e != nil {
			return member, e
		}
		expected = &draft
	}
	write, err := a.store.BeginComposerSend(row, expected)
	if err != nil {
		return member, err
	}
	a.announceDraftWrite(clientOf(ctx), item.ThreadID, item.CreatedAt, write)
	return member, nil
}

// errWorkflowRunning refuses a send admitted only at rest to the thread of a
// workflow phase or fan-out unit the engine is starting or running.
var errWorkflowRunning = errors.New("the workflow run on this thread is starting or running and an awaited send does not take it over; a send without waiting asks to take it over once it has started, which stops the phase's agent or detaches the unit")

// prepareWorkflowTakeoverSend detaches a workflow run for user steering.
// It MUST NOT run while holding the thread's action lock: TakeOver
// round-trips the engine command loop, whose teardown interrupts the
// live phase turn via InterruptTurn — which acquires that same lock.
//
// atRestOnly takes over only what is already parked: the engine refuses an
// item it is driving (TakeOverParked), and a unit that is not already taken
// over is refused here, since the engine takes over only a live one. Either
// refusal leaves the run as it was.
func (a *App) prepareWorkflowTakeoverSend(ctx context.Context, thread store.Thread, atRestOnly bool) (string, error) {
	workflowEngine, err := a.requireWorkflowEngine()
	if err != nil {
		return "", err
	}
	// A fan-out unit thread resolves to a unit, not to a phase attempt. It is
	// checked first because a unit's thread is never also a phase's, and because
	// taking over one unit must not park the whole item the way taking over a
	// phase does.
	unit, isUnit, err := a.store.GetWorkItemUnitByThread(thread.ID)
	if err != nil {
		return "", fmt.Errorf("workflow takeover: %w", err)
	}
	if isUnit {
		return a.prepareWorkflowUnitTakeoverSend(ctx, workflowEngine, thread, unit, atRestOnly)
	}
	item, err := a.store.GetWorkItemByPhaseThread(thread.ID)
	if err != nil {
		return "", fmt.Errorf("workflow takeover: %w", err)
	}
	if item.State != string(engine.StateRunning) && item.State != string(engine.StateNeedsHuman) {
		return "", fmt.Errorf("workflow takeover: item %s has no live or parked attempt", item.ID)
	}
	phases, err := a.store.ListWorkItemPhases(item.ID)
	if err != nil {
		return "", fmt.Errorf("workflow takeover: list phase attempts: %w", err)
	}
	current, ok := currentWorkflowPhaseAttempt(phases)
	if !ok || current.ThreadID != thread.ID {
		return "", fmt.Errorf("workflow takeover: thread %s is not the current attempt for item %s", thread.ID, item.ID)
	}
	if item.State == string(engine.StateNeedsHuman) && item.Reason == string(engine.ReasonTakenOver) {
		if _, active, activeErr := a.store.GetActiveTurn(thread.ID); activeErr != nil {
			return "", fmt.Errorf("workflow takeover: inspect steering turn: %w", activeErr)
		} else if active {
			return "", fmt.Errorf("workflow takeover: the prior turn must yield before steering again")
		}
		if err := a.workflowApplication().RegisterTakeover(ctx, item.ID, thread.ID); err != nil {
			return "", err
		}
		return item.ID, nil
	}
	takeOver := workflowEngine.TakeOver
	if atRestOnly {
		takeOver = workflowEngine.TakeOverParked
	}
	if err := takeOver(item.ID); errors.Is(err, engine.ErrRunActive) {
		return "", errWorkflowRunning
	} else if err != nil {
		return "", fmt.Errorf("workflow takeover: detach item: %w", err)
	}
	if err := a.workflowApplication().RegisterTakeover(ctx, item.ID, thread.ID); err != nil {
		return "", fmt.Errorf("workflow takeover: register schema-less steering: %w", err)
	}
	return item.ID, nil
}

// prepareWorkflowUnitTakeoverSend is prepareWorkflowTakeoverSend for one fan-out
// unit's thread: a send into a running unit detaches that unit for steering, and
// a send into an already-detached one re-registers it. The unit's siblings are
// untouched — they keep running, and the attempt parks once they rest.
func (a *App) prepareWorkflowUnitTakeoverSend(
	ctx context.Context, workflowEngine *engine.Engine, thread store.Thread, unit store.WorkItemUnit, atRestOnly bool,
) (string, error) {
	item, err := a.store.GetWorkItem(unit.ItemID)
	if err != nil {
		return "", fmt.Errorf("workflow takeover: %w", err)
	}
	if unit.Status == store.WorkItemUnitTakenOver {
		if _, active, activeErr := a.store.GetActiveTurn(thread.ID); activeErr != nil {
			return "", fmt.Errorf("workflow takeover: inspect steering turn: %w", activeErr)
		} else if active {
			return "", fmt.Errorf("workflow takeover: the prior turn must yield before steering again")
		}
		if err := a.workflowApplication().RegisterTakeover(ctx, item.ID, thread.ID); err != nil {
			return "", err
		}
		return item.ID, nil
	}
	if unit.Status != store.WorkItemUnitRunning {
		return "", fmt.Errorf(
			"workflow takeover: unit %q of item %s is %s; only a running unit can be taken over",
			unit.UnitID, item.ID, unit.Status,
		)
	}
	if atRestOnly {
		return "", errWorkflowRunning
	}
	if err := workflowEngine.TakeOverUnit(item.ID, unit.UnitID); err != nil {
		return "", fmt.Errorf("workflow takeover: detach unit %q: %w", unit.UnitID, err)
	}
	if err := a.workflowApplication().RegisterTakeover(ctx, item.ID, thread.ID); err != nil {
		return "", fmt.Errorf("workflow takeover: register schema-less steering: %w", err)
	}
	return item.ID, nil
}

func startWriteUnconfirmed(err error) bool {
	return codex.IsAmbiguousTurnStart(err) || codex.IsRequestConnClosedAfterWrite(err, "turn/start") || errors.Is(err, acp.ErrPromptUnconfirmed)
}

// A start or echo may precede the reply. A timeout leaves a live session
// able to confirm later. A closed session has only the events already read.
func (a *App) resolveDirectSendError(item store.Item, err error) error {
	timeout := codex.IsAmbiguousTurnStartTimeout(err)
	promptClosed := errors.Is(err, acp.ErrPromptUnconfirmed)
	if startWriteUnconfirmed(err) {
		a.drainProviderEvents(item.ThreadID, "unconfirmed send")
		if !timeout {
			a.triageRouter().ClearPendingSendForFailure(item.ThreadID, item.ID)
		}
		// Codex assigns this id at the echo. ACP has it before the write.
		if !promptClosed {
			row, found, readErr := a.store.GetThreadItem(item.ThreadID, item.ID)
			if readErr == nil && found && usermessage.ReadProviderItemID(row.Meta) != "" {
				return nil
			}
			err = errors.Join(err, readErr)
		}
		return errorsx.Public(transport.ErrCodeSendUnconfirmed, "This message may already have been sent. Check for a reply before sending it again.", err)
	}
	a.triageRouter().ClearPendingSendForFailure(item.ThreadID, item.ID)
	a.recordSendFailureAndCompleteTurn(item.ThreadID, item.TurnIndex, err)
	return err
}

func (a *App) recordSendFailureAndCompleteTurn(threadID string, turnIndex int, sendErr error) {
	a.ensureTriageRouter()
	turnID := ""
	canCompleteTurn := false
	turn, found, lookupErr := a.store.GetTurnByThreadIndex(threadID, turnIndex)
	if lookupErr != nil {
		log.Printf("send message: inspect send-failure turn: %v", lookupErr)
	} else if found {
		turnID = turn.TurnID
		canCompleteTurn = true
	} else {
		turnID = fmt.Sprintf("send-failure:%s:%d", threadID, turnIndex)
		if startErr := a.triageRouter().HandleSynthetic(provider.ProviderEvent{
			Kind:      provider.EventTurnStart,
			ThreadID:  threadID,
			TurnID:    turnID,
			TurnIndex: turnIndex,
			Timestamp: time.Now(),
		}); startErr != nil {
			log.Printf("send message: start synthetic send-failure turn: %v", startErr)
		} else {
			canCompleteTurn = true
		}
	}
	if persistErr := a.triageRouter().PersistTurnError(threadID, turnIndex, fmt.Sprintf("Failed to send: %v", sendErr)); persistErr != nil {
		log.Printf("send message: persist send-failure error: %v", persistErr)
	}
	// HandleSynthetic, not Handle: a send can fail precisely because the
	// thread's session was stopped (the start attempt errored), and the
	// stopped-thread gate would silently drop this settle — leaving the
	// turn open from triage's perspective.
	if !canCompleteTurn {
		return
	}
	if completeErr := a.triageRouter().HandleSynthetic(provider.ProviderEvent{
		Kind:         provider.EventTurnComplete,
		ThreadID:     threadID,
		TurnID:       turnID,
		TurnIndex:    turnIndex,
		TurnComplete: &provider.TruncatedTurnCompleteMeta{},
		Timestamp:    time.Now(),
	}); completeErr != nil {
		// Log rather than propagate — the send error we're about to return is
		// the primary failure. A secondary triage hiccup here (e.g. store
		// closed mid-teardown) shouldn't swallow the original send error.
		log.Printf("send message: turn complete after send failure: %v", completeErr)
	}
}

// turnAttachments is what one turn's attachment ids resolve to. A struct
// rather than three returns because the three are not interchangeable and
// two of them are slices of near-identical shape: `images` is positional
// and binds to the `[Image #N]` markers, `records` is everything for the
// persisted meta, and `files` is prompt text.
type turnAttachments struct {
	// images is the provider slice, in attachmentIDs order over the IMAGE
	// subset. Files are excluded: they have no marker and no slot.
	images []provider.ImageAttachment
	// records is every requested attachment, both kinds, in order. The
	// timeline row's meta is built from this.
	records []store.Attachment
	// files is the prompt text of each `file`, in order. promptText puts
	// them on providerContent; nothing persists them.
	files []promptFile
}

// promptFile is what one `file` attachment adds to the provider text.
type promptFile struct {
	// text is an attachment.PromptLine, or the command block of a shell
	// output file.
	text string
	// shell marks a shell output file, whose block stands where its
	// command was typed. command is that command.
	shell   bool
	command string
}

// isInvocation reports whether content is exactly the typed invocation of one
// of the shell output files.
func (t turnAttachments) isInvocation(content string) bool {
	commands, _ := t.shellCommands(nil)
	return usermessage.IsShellInvocation(content, commands)
}

// shellCommands is the command of each shell output file that taken does not
// mark, in order, with each one's index in files.
func (t turnAttachments) shellCommands(taken []bool) (commands []string, indexes []int) {
	for i, file := range t.files {
		if file.shell && (taken == nil || !taken[i]) {
			commands, indexes = append(commands, file.command), append(indexes, i)
		}
	}
	return commands, indexes
}

// promptText is the provider text of one or more messages, joined by
// separator, with what the file attachments add. The typed invocation of a
// shell output file (usermessage.ShellInvocationRuns) is replaced by that
// file's command block, so the model reads the command where the person ran
// it and the typed `!command` stays a transcript fact, like a composer
// command's word. An invocation never crosses two messages. Every other
// file's text is appended after a blank line.
func (t turnAttachments) promptText(messages []string, separator string) string {
	placed := make([]bool, len(t.files))
	texts := make([]string, 0, len(messages))
	for _, message := range messages {
		commands, indexes := t.shellCommands(placed)
		if len(commands) == 0 {
			texts = append(texts, message)
			continue
		}
		parts := strings.Split(message, agentmeta.JoinSeparator)
		blocks := make(map[int]string, len(commands))
		dropped := make(map[int]bool)
		for i, run := range usermessage.ShellInvocationRuns(parts, commands) {
			if run.First < 0 {
				continue
			}
			placed[indexes[i]] = true
			blocks[run.First] = t.files[indexes[i]].text
			for part := run.First + 1; part <= run.Last; part++ {
				dropped[part] = true
			}
		}
		kept := make([]string, 0, len(parts))
		for part, text := range parts {
			if block, ok := blocks[part]; ok {
				text = block
			} else if dropped[part] {
				continue
			}
			kept = append(kept, text)
		}
		texts = append(texts, strings.Join(kept, agentmeta.JoinSeparator))
	}
	lines := make([]string, 0, len(t.files))
	for i, file := range t.files {
		if !placed[i] {
			lines = append(lines, file.text)
		}
	}
	return appendFileAttachmentLines(strings.Join(texts, separator), lines)
}

// resolveSendMessageAttachments validates the requested attachment IDs,
// checks thread ownership, and loads what each kind needs: bytes or a path
// for an image, a prompt line for a file.
func (a *App) resolveSendMessageAttachments(threadID string, attachmentIDs []string) (turnAttachments, error) {
	if len(attachmentIDs) == 0 {
		return turnAttachments{}, nil
	}
	// The cap is on the UNION: an attachment costs the user a slot whether
	// it arrives as an image block or as a path line.
	if len(attachmentIDs) > attachmentstore.DefaultMaxCount {
		return turnAttachments{}, fmt.Errorf("too many attachments: got %d, max %d", len(attachmentIDs), attachmentstore.DefaultMaxCount)
	}
	if a.attachments == nil {
		return turnAttachments{}, fmt.Errorf("attachment store not initialized")
	}

	// Two providers ingest an image by its on-disk PATH and read the file
	// themselves (provider.PathImageIngestion) — claude-tui pastes the path into the
	// real TUI composer, and Codex takes a `localImage` input item (which also earns
	// Codex's native numbered <image name=…> tag). Headless Claude has no local-path
	// image source on the Anthropic API, so it base64-encodes the bytes inline. Look
	// up the capability once — only on the rarer send that actually carries
	// attachments — so a path-ingesting provider loads just the path and never reads
	// bytes it won't use.
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return turnAttachments{}, fmt.Errorf("load thread: %w", err)
	}
	pathOnly := provider.CapabilitiesForProvider(thread.Provider).ImageIngestion == provider.PathImageIngestion

	// Order is load-bearing: `images` comes out in attachmentIDs order over the
	// image subset, the same order the composer numbered its "[Image #N]" markers
	// against — the composer numbers markers over images only, so a file between
	// two images does not consume a number. Every provider's send splits the
	// message at those markers and indexes this slice positionally (image #i →
	// images[i-1]; see provider.SplitContentByImageMarkers), so this loop must stay
	// a straight walk — don't reorder or dedup here or inline images would bind to
	// the wrong file.
	out := turnAttachments{
		images:  make([]provider.ImageAttachment, 0, len(attachmentIDs)),
		records: make([]store.Attachment, 0, len(attachmentIDs)),
	}
	for _, attachmentID := range attachmentIDs {
		// A file is always resolved by path, whatever the provider ingests
		// images as: the path IS its delivery, and its bytes are never read
		// into this process.
		record, path, err := a.attachments.PathForThread(threadID, attachmentID)
		if err != nil {
			return turnAttachments{}, err
		}
		out.records = append(out.records, record)
		if !record.Shell.IsZero() {
			// A command the person ran reaches the model as its output,
			// in the form the provider's own CLI records one.
			block, err := userShellPromptBlock(thread.Provider, record, path)
			if err != nil {
				return turnAttachments{}, err
			}
			out.files = append(out.files, promptFile{text: block, shell: true, command: record.Shell.Command})
			continue
		}
		if record.Kind == store.AttachmentKindFile {
			out.files = append(out.files, promptFile{text: attachmentstore.PromptLine(record, path)})
			continue
		}
		att := provider.ImageAttachment{
			ID:       record.ID,
			Filename: record.Filename,
			MimeType: record.MimeType,
			Size:     record.Size,
		}
		if pathOnly {
			att.Path = path
		} else {
			// The inline bytes come through ReadThreadBytes rather than off
			// `path`, because that accessor is the ONE place "only an
			// image's bytes are ever read" is enforced; the cost is a second
			// single-row metadata lookup, against a read of up to 10 MiB, on
			// a send that carries attachments at all.
			if _, att.Data, err = a.attachments.ReadThreadBytes(threadID, attachmentID); err != nil {
				return turnAttachments{}, err
			}
		}
		out.images = append(out.images, att)
	}
	return out, nil
}

// appendFileAttachmentLines returns providerContent with the prompt text of
// each file attachment, after a blank line: one `[Attached file …]` line, or
// a shell output file's command block.
//
// It runs LAST, after composer-command expansion, so every content
// transform is already applied and a new one cannot be sandwiched between
// the user's text and the lines that describe what they attached. The
// lines go on providerContent only — the persisted content and the
// timeline row carry the attachment in `meta`, not as text — and they
// carry no `[Image #N]` marker, so the positional split is untouched.
func appendFileAttachmentLines(providerContent string, fileLines []string) string {
	if len(fileLines) == 0 {
		return providerContent
	}
	size := len(providerContent) + 2
	for _, line := range fileLines {
		size += len(line) + 1
	}
	var b strings.Builder
	b.Grow(size)
	// A message that is nothing but its files starts with the first one: a
	// shell command's block is then the whole message, as the provider's
	// own CLI records it.
	if providerContent != "" {
		b.WriteString(providerContent)
		b.WriteString("\n\n")
	}
	for i, line := range fileLines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String()
}

// refusePRDraftSource refuses a send through the thread bindings that names
// a PR's drafts: those are git:operate state, sent to a thread only by
// SendPRDiffReviewComments.
func refusePRDraftSource(opts SendMessageOptions) error {
	if opts.RevisionSourceDiffReview != nil && opts.RevisionSourceDiffReview.PRKey != "" {
		return errors.New("send message: a PR's review drafts are sent with SendPRDiffReviewComments")
	}
	return nil
}

// resolveSourceDiffReview resolves the drafts a send carries: threadID's own,
// or the drafts of the PR the source's PRKey names, which go to threadID.
func (a *App) resolveSourceDiffReview(threadID string, source *SourceDiffReview) (*SourceDiffReview, error) {
	if source == nil || strings.TrimSpace(source.Scope) == "" {
		return nil, nil
	}
	scope, err := store.NormalizeDiffReviewScope(source.Scope)
	if err != nil {
		return nil, err
	}
	sourceKey, err := store.NormalizeDiffReviewSourceKey(source.SourceKey)
	if err != nil {
		return nil, err
	}
	if prKey := strings.TrimSpace(source.PRKey); prKey != "" {
		if strings.TrimSpace(source.ThreadID) != "" {
			return nil, fmt.Errorf("diff review source names both a thread and a PR")
		}
		if scope != string(store.DiffReviewScopePR) {
			return nil, fmt.Errorf("a PR's diff review drafts are pr scope, not %s", scope)
		}
		return &SourceDiffReview{PRKey: prKey, Scope: scope, SourceKey: sourceKey, PR: source.PR}, nil
	}
	sourceThreadID := strings.TrimSpace(source.ThreadID)
	if sourceThreadID == "" {
		sourceThreadID = threadID
	}
	if sourceThreadID != threadID {
		return nil, fmt.Errorf("diff review source must be on the current thread")
	}
	return &SourceDiffReview{ThreadID: sourceThreadID, Scope: scope, SourceKey: sourceKey, PR: source.PR}, nil
}

func (a *App) resolveSourceProposedPlan(threadID string, source *SourceProposedPlan, allowCrossThread bool) (*SourceProposedPlan, error) {
	if source == nil || strings.TrimSpace(source.ItemID) == "" {
		return nil, nil
	}
	sourceThreadID := strings.TrimSpace(source.ThreadID)
	if sourceThreadID == "" {
		sourceThreadID = threadID
	}
	if !allowCrossThread && sourceThreadID != threadID {
		return nil, fmt.Errorf("source plan thread %s does not match target thread %s", sourceThreadID, threadID)
	}
	item, found, err := a.store.GetThreadItem(sourceThreadID, strings.TrimSpace(source.ItemID))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("source proposed plan %s not found", source.ItemID)
	}
	if item.PayloadKind != "proposed_plan" || item.PayloadID == "" || item.Role != "assistant" {
		return nil, fmt.Errorf("source item %s is not an assistant proposed plan", source.ItemID)
	}
	if _, err := a.store.EnsureProposedPlanState(sourceThreadID, item.ID, time.Now().UnixMilli()); err != nil {
		return nil, fmt.Errorf("ensure source proposed plan state: %w", err)
	}
	// A first-ensure creates the proposed_plans row that makes
	// hasActionableProposedPlan true; a repeat ensure re-states a row and
	// the `full` broadcast is idempotent on the receiving side.
	a.announceThread(triage.ThreadActionFull, sourceThreadID)
	resolved := &SourceProposedPlan{
		ThreadID:  sourceThreadID,
		ItemID:    item.ID,
		PayloadID: item.PayloadID,
	}
	var payloadMeta struct {
		Title string `json:"title"`
	}
	if strings.TrimSpace(item.PayloadMeta) != "" {
		if err := json.Unmarshal([]byte(item.PayloadMeta), &payloadMeta); err != nil {
			slog.Warn("internal/app: decode app_send JSON", "error", err)
		}
	}
	resolved.Title = strings.TrimSpace(payloadMeta.Title)
	return resolved, nil
}

func (a *App) appendPlanRevisionCommentsToContent(threadID, content, planItemID string, commentIDs []string) (string, []string, error) {
	if len(store.UniqueNonEmptyStringsForApp(commentIDs)) > store.MaxProposedPlanRevisionCommentIDs {
		return "", nil, fmt.Errorf("too many comments selected")
	}
	comments, err := a.store.ListDraftProposedPlanCommentsByID(threadID, planItemID, commentIDs)
	if err != nil {
		return "", nil, err
	}
	if len(comments) == 0 {
		return "", nil, fmt.Errorf("no draft comments selected")
	}
	prompt := planrevision.BuildPrompt(comments)
	ids := planrevision.IDsOf(comments)
	if strings.TrimSpace(content) == "" {
		return prompt, ids, nil
	}
	return strings.TrimSpace(content) + "\n\n" + prompt, ids, nil
}

// beginImplementModeSwitch loads the current thread row and, when
// this is an implement send (sourcePlan != nil) on a plan-mode
// thread, flips the mode to chat. The returned restore function
// rolls the flip back; the caller defers it for the
// pre-PersistItem failure window. When no flip happens the restore
// is a no-op so the call site doesn't need to branch on whether
// the saga actually ran.
//
// Keeping the flip+restore here and out of sendMessageWithOptions
// means the send pipe stays single-purpose: it persists, sends,
// and synthesizes; it does not own transactional mode coordination.
func (a *App) beginImplementModeSwitch(thread store.Thread, sourcePlan *SourceProposedPlan) (store.Thread, func(), error) {
	if sourcePlan == nil || thread.Mode != "plan" {
		return thread, func() {}, nil
	}
	prevMode := thread.Mode
	if _, err := a.UpdateThreadMode(thread.ID, "chat"); err != nil {
		return store.Thread{}, func() {}, fmt.Errorf("switch mode for plan implementation: %w", err)
	}
	thread.Mode = "chat"
	restore := func() {
		if _, err := a.UpdateThreadMode(thread.ID, prevMode); err != nil {
			log.Printf("send message: revert mode after implement failure for thread %s: %v", thread.ID, err)
		}
	}
	return thread, restore, nil
}

// applyProposedPlanAcceptance is the click-time mark for every plan or
// diff-review interaction the user just committed to. The badge flips
// on the user's click rather than on the model's echo.
//
// Call-site timing differs by path:
//   - Send / steer call it BEFORE the provider write. A subsequent
//     provider failure does NOT revert the mark — the click itself is
//     the commitment.
//   - Flush-queue dispatch calls it AFTER a successful (or ambiguous,
//     write-but-no-ack) dispatch. A genuine dispatch failure leaves the
//     queue item retryable and the plan unmarked; marking pre-dispatch
//     would attribute the implementation to a message that never reached
//     the provider.
//
// MarkProposedPlanImplemented is gated on `WHERE implemented_at = 0`,
// so a retry / re-click no-ops on the mark and keeps the original
// implementing-item attribution stable.
//
// All three table writes are independent; we log-and-continue per write
// rather than failing the user message. The plan/comment badge is UI
// state, not a precondition for the outgoing message.
func (a *App) applyProposedPlanAcceptance(threadID string, userItem store.Item, resolved resolvedUserMessage) {
	now := time.Now().UnixMilli()
	// Group all comments-sent-as-one-click under a stable turn-scoped
	// id. Matches the legacy resolveTurnID Claude fallback and lets the
	// frontend filter "comments sent in this turn" without enumerating
	// per-item ids.
	sentTurnID := fmt.Sprintf("%s:%d", threadID, userItem.TurnIndex)

	if sp := resolved.sourcePlan; sp != nil && strings.TrimSpace(sp.ItemID) != "" {
		err := a.store.MarkProposedPlanImplemented(sp.ThreadID, sp.ItemID, threadID, userItem.ID, now)
		switch {
		case err == nil:
			a.refreshProposedPlanItem(sp.ThreadID, sp.ItemID)
			// The plan stopped being actionable, which is a derived
			// column of the thread row. Off-pane sidebars read the pill
			// from there, not from the item upsert above.
			a.announceThread(triage.ThreadActionFull, sp.ThreadID)
		case errors.Is(err, store.ErrProposedPlanAlreadyImplemented):
			// Re-click on an already-implemented plan: keep the
			// existing attribution and skip the emit (nothing changed).
		default:
			log.Printf("apply plan acceptance: mark implemented %s/%s: %v", sp.ThreadID, sp.ItemID, err)
		}
	}

	if rp := resolved.revisionSourcePlan; rp != nil && strings.TrimSpace(rp.ItemID) != "" && len(resolved.revisionPlanCommentIDs) > 0 {
		if err := a.store.MarkProposedPlanCommentsSent(rp.ThreadID, rp.ItemID, resolved.revisionPlanCommentIDs, now, sentTurnID); err != nil {
			log.Printf("apply plan acceptance: mark revision comments sent %s/%s: %v", rp.ThreadID, rp.ItemID, err)
		} else {
			a.refreshProposedPlanItem(rp.ThreadID, rp.ItemID)
			a.announcePlanCommentsChanged(rp.ThreadID, rp.ItemID)
		}
	}

	// Diff review drafts are claimed before delivery, not marked here
	// (claimDiffReviewDelivery).
}

// diffReviewSentTurnID is the turn id a message's review drafts are marked
// sent in: the comments sent as one click share it.
func diffReviewSentTurnID(threadID string, turnIndex int) string {
	return fmt.Sprintf("%s:%d", threadID, turnIndex)
}

// diffReviewClaim is the review drafts one message delivers, marked sent in
// its turn before the message reaches the provider. The zero value claims
// nothing.
type diffReviewClaim struct {
	threadID  string
	owner     store.DiffReviewOwner
	scope     string
	sourceKey string
	turnID    string
	itemID    string
	ids       []string
}

// reviewDelivery is one source's review comments a message carries, as it
// carries them.
type reviewDelivery struct {
	source   *SourceDiffReview
	comments []store.DiffReviewCommentSnapshot
}

// renderedReviewDeliveries are the deliveries of the review comments a
// message rebuilt from its row renders (flushqueue.Payload).
func (a *App) renderedReviewDeliveries(threadID string, rendered []flushqueue.RenderedReviewComments) ([]reviewDelivery, error) {
	deliveries := make([]reviewDelivery, 0, len(rendered))
	for _, r := range rendered {
		source, err := a.resolveSourceDiffReview(threadID, &r.Source)
		if err != nil {
			return nil, fmt.Errorf("rendered diff review comments: %w", err)
		}
		if source == nil || len(r.Comments) == 0 {
			continue
		}
		deliveries = append(deliveries, reviewDelivery{source: source, comments: r.Comments})
	}
	return deliveries, nil
}

// claimDiffReviewDelivery marks sent, in the turn turnIndex of threadID, the
// drafts resolved carries whose text is still what it read: a draft edited
// since stays a draft, since its new text was not sent. A draft another
// message already carried fails the claim
// (store.ErrDiffReviewCommentsSentElsewhere), and the caller must not
// deliver. itemID is the user row the message lands as. A direct send or
// steer is delivered by that row, so its insert settles the claim; a queued
// message's row can land before the provider has it, so its claim settles
// when the provider confirms it (store.DiffReviewDelivery.Queued). A claim
// still unsettled returns to drafts at the next boot. The message claims
// each source it carries; a failure hands back what it already claimed.
func (a *App) claimDiffReviewDelivery(threadID string, turnIndex int, itemID string, resolved resolvedUserMessage, queued bool) (diffReviewClaims, error) {
	var claims diffReviewClaims
	for _, delivery := range resolved.reviewDeliveries {
		if delivery.source == nil || len(delivery.comments) == 0 {
			continue
		}
		claim := diffReviewClaim{
			threadID: threadID, owner: diffReviewSourceOwner(delivery.source), scope: delivery.source.Scope, sourceKey: delivery.source.SourceKey,
			turnID: diffReviewSentTurnID(threadID, turnIndex), itemID: itemID,
		}
		ids, err := a.store.ClaimDiffReviewCommentsSent(claim.owner, claim.scope, claim.sourceKey, delivery.comments, store.DiffReviewDelivery{
			SentAt: time.Now().UnixMilli(), TurnID: claim.turnID, ThreadID: threadID, ItemID: itemID, Queued: queued,
		})
		if err != nil {
			return nil, errors.Join(fmt.Errorf("diff review comments: %w", err), claims.release(a))
		}
		claim.ids = ids
		claims = append(claims, claim)
	}
	return claims, nil
}

// release hands the claimed drafts back when their message was not sent.
func (c diffReviewClaim) release(a *App) error {
	if len(c.ids) == 0 {
		return nil
	}
	if err := a.store.ReleaseDiffReviewCommentsSent(c.owner, c.scope, c.sourceKey, c.ids, c.turnID); err != nil {
		return fmt.Errorf("return the review comments to drafts: %w", err)
	}
	c.announce(a)
	return nil
}

// retarget moves the claim to the turn and row its message is placed as.
func (c *diffReviewClaim) retarget(a *App, turnIndex int, itemID string) error {
	turnID := diffReviewSentTurnID(c.threadID, turnIndex)
	if len(c.ids) == 0 || (turnID == c.turnID && itemID == c.itemID) {
		return nil
	}
	if err := a.store.RetargetDiffReviewCommentsSent(c.owner, c.scope, c.sourceKey, c.ids, c.turnID, turnID, itemID); err != nil {
		return fmt.Errorf("move the review comments to turn %d: %w", turnIndex, err)
	}
	c.turnID, c.itemID = turnID, itemID
	return nil
}

// announce tells a thread's review panes its drafts moved. A PR's drafts
// have no thread to announce on; the page re-reads them itself.
func (c diffReviewClaim) announce(a *App) {
	if len(c.ids) > 0 && c.owner.ThreadID != "" {
		a.announceDiffCommentsChanged(c.owner.ThreadID, c.scope, c.sourceKey)
	}
}

// diffReviewClaims are the claims of a message, one per source it carries,
// or of a joined message's members.
type diffReviewClaims []diffReviewClaim

func (cs diffReviewClaims) release(a *App) error {
	var errs []error
	for _, c := range cs {
		errs = append(errs, c.release(a))
	}
	return errors.Join(errs...)
}

func (cs diffReviewClaims) retarget(a *App, turnIndex int, itemID string) error {
	var errs []error
	for i := range cs {
		errs = append(errs, cs[i].retarget(a, turnIndex, itemID))
	}
	return errors.Join(errs...)
}

func (cs diffReviewClaims) announce(a *App) {
	for _, c := range cs {
		c.announce(a)
	}
}

// refreshProposedPlanItem re-reads the decorated plan item and emits
// the upsert so the frontend's Accepted badge flips without a thread
// reload. Best-effort: a missing row (plan deleted under us) is logged
// and ignored so applyProposedPlanAcceptance never blocks the send.
func (a *App) refreshProposedPlanItem(threadID, itemID string) {
	plan, found, err := a.store.GetThreadProposedPlanItem(threadID, itemID)
	if err != nil {
		log.Printf("apply plan acceptance: refresh proposed plan %s/%s: %v", threadID, itemID, err)
		return
	}
	if !found {
		return
	}
	a.emit(triage.ItemStreamChannel.With(triage.NewItemStreamUpsert(plan)))
}

// providerSendIdentity is the ONE constructor of a user send's wire
// correlation: the `clientUserMessageId` stamped on the provider call and
// the pending-send expectation its echo is matched against. The two are
// one decision — an entry registered ByClientID is invisible to an
// id-less echo, so a send that stamps without registering (or the
// reverse) is the 2026-08-24 mispop — which is why every send entry
// point derives the pair here instead of assembling it by hand.
//
// Codex names the row from AO's side: the row id rides
// `clientUserMessageId` and the `userMessage` echo returns it as
// `clientId`. The Claude family runs the other way: AO mints sendUUID
// onto the user envelope and the CLI echoes it verbatim as the item id
// (claude-tui echoes id-less, which the registry's head-pop carve-out
// absorbs). Codex callers, which never mint a uuid, pass sendUUID "".
// rowMeta is the row's meta, whose members the send's delivery names
// (triage.SendDelivery.Members), and which says whether the message
// carries a session's opening (usermessage.MergeSessionOpening): the
// registration reads it here, from the meta the block is in, so no send
// carries the block unmarked. TestOneConstructorBuildsEveryExpectation
// keeps this the one place the app builds an expectation.
func providerSendIdentity(sess session, rowID, rowMeta, sendUUID string) (clientUserMessageID string, expect triage.PendingSendExpectation) {
	members, opens := usermessage.SendOfRow(rowMeta)
	if sess.Codex != nil {
		return rowID, triage.PendingSendExpectation{ByClientID: true, Members: members, OpensSession: opens}
	}
	return "", triage.PendingSendExpectation{ProviderItemID: sendUUID, Members: members, OpensSession: opens}
}

// sendToProvider forwards the user content to the active provider
// session. Extracted so sendMessage keeps the provider routing and
// logging in one place after persisting the optimistic user item.
//
// Takes the assembled provider.SendOptions rather than its fields so a new
// per-turn option cannot reach one send entry point and miss another — the
// flush dispatcher's dispatchFlushToProvider has the same shape for the same
// reason.
func (a *App) sendToProvider(sess session, threadID string, content string, opts provider.SendOptions) error {
	providerSess := sess.ProviderSession()
	if providerSess == nil {
		log.Printf("send message: session for thread %s has no provider", threadID)
		return fmt.Errorf("session has no provider")
	}
	// Stamp user-send activity before stdin write so the idle reaper
	// can't race a slow send-and-respawn against its own teardown.
	// The matching provider events that follow will bump again — the
	// reaper only cares about the latest stamp.
	sess.Liveness.BumpActivity(time.Now())
	sendCtx, endSend := a.beginThreadSend(threadID)
	defer endSend()
	return providerSess.Send(sendCtx, content, opts)
}

func (a *App) sendWorkflowMessage(
	ctx context.Context, threadID, content string,
	outputSchema json.RawMessage, onDispatch func(workflowhost.DispatchIdentity),
) error {
	if len(outputSchema) == 0 {
		return fmt.Errorf("workflow send: output schema is required")
	}
	_, err := a.sendMessageWithOptions(ctx, threadID, content, sendMessageOptions{
		OutputSchema: outputSchema, onProviderDispatch: onDispatch,
	})
	return err
}

// sendStartFailed is what a send whose session start failed returns, from
// either start site: before the message's row lands (a message that goes
// ahead of the queue, or an edit and resend) or after it (written). A start
// that found an assistant's session gone set off a handoff, which moves
// this thread's composer to the successor once the send lets go of the
// thread, and the client, told the handoff carries the message, keeps it
// out of this composer. A written message goes with the handoff, carried.
// One with no row leaves the draft it was sent from and goes back to the
// composer with the queue, after what waited, as a failed start of the
// queue's own puts it back, so the handoff moves it all in the order sent.
// With no handoff running to take it, or for a message with no row whose
// text its caller keeps (PreserveDraft), the send fails as any start
// failure does: the queue stays for the retry and the caller keeps the text.
func (a *App) sendStartFailed(ctx context.Context, threadID string, opts sendMessageOptions, message store.Item, written bool, startErr error) error {
	err := fmt.Errorf("start session: %w", startErr)
	if !errors.Is(startErr, errAssistantSessionGone) || opts.Origin != "" || (!written && opts.PreserveDraft) {
		return fmt.Errorf("send message: %w", err)
	}
	if written {
		if !a.assistantHandOffs.add(threadID, message) {
			return fmt.Errorf("send message: %w", err)
		}
		return errorsx.Public(transport.ErrCodeAssistantSessionGone, assistantSessionGoneMessage, err)
	}
	if !a.assistantHandOffs.keeps(threadID) {
		return fmt.Errorf("send message: %w", err)
	}
	meta, metaErr := usermessage.FromItem(message)
	if metaErr != nil {
		return fmt.Errorf("send message: %w", errors.Join(err, metaErr))
	}
	payload, metaErr := json.Marshal(requeuePayloadFromMeta(meta))
	if metaErr != nil {
		return fmt.Errorf("send message: %w", errors.Join(err, metaErr))
	}
	if opts.ConsumeDraft != nil {
		if draftErr := a.removeThreadDraft(clientOf(ctx), threadID, opts.ConsumeDraft); draftErr != nil {
			log.Printf("send message: delete draft for thread %s: %v", threadID, draftErr)
		}
	}
	a.restoreQueueWithSentLocked(threadID, triage.UnconfirmedFlushItem{
		Message: message.Summary, Payload: payload, EnqueuedAt: time.Now().UnixMilli(),
	})
	return errorsx.Public(transport.ErrCodeAssistantSessionGone, assistantSessionGoneMessage, err)
}
