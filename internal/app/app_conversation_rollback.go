package app

import (
	"context"
	"fmt"
	"time"

	"agent-overflow/internal/itemmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
)

// rollbackConversationLockedArgs bundles the parameters for the
// conversation-rollback tail. The caller prepares the thread, user item and
// message anchor, then hands off to rollbackConversationLocked, which owns
// the destructive sequence (provider rollback → SQLite truncate). Event
// emission and the composer draft stay with the caller.
type rollbackConversationLockedArgs struct {
	// ctx carries the request's values. rollbackConversationLocked detaches
	// it from cancellation: its history reads run after irreversible
	// effects such as the confirmed background-task kill, so a canceled
	// caller must not strand the rollback half done.
	ctx    context.Context
	thread store.Thread
	// live is the session the rollback cuts, read with thread under the
	// thread lock; userItem is one of its turns.
	live     store.LiveSession
	userItem store.Item
	anchor   store.MessageAnchor
	// errorPrefix scopes wrapped errors so the calling surface is
	// identifiable in logs and toasts.
	errorPrefix string
	// clearRunningBackgroundTasks terminates and hides still-running
	// background tray work as part of the rollback. Set only when the
	// user explicitly confirmed killing that work. Claude relies on
	// stopSession's process-group close; Codex uses its thread-wide
	// background-terminal clean RPC before the history cut.
	clearRunningBackgroundTasks bool
}

// rollbackConversationLocked is the destructive tail of the edit-and-resend
// saga (RevertConversationAndResendMessage), which mutates the thread in
// place. Fork-from-message shares the provider-slice helpers below but
// clones instead of truncating. The caller is responsible for the
// per-thread action lock, loading the user item + anchor, the composer
// draft, AND emitting whatever post-rollback event its surface needs once
// this returns nil. Only Claude and Codex threads are supported; any other
// provider is refused before anything is stopped or cut.
//
// Sequence (in order — partial failures leave a clear cleanup point):
//
//  1. Provider rollback:
//     - A live paginated Codex thread uses `thread/revert beforeTurnId`
//     on its existing connection; upstream owns persistence, the cut and
//     runtime reload. Cold/legacy fallback stops first and uses a
//     throwaway resume for `thread/revert` or `thread/fork lastTurnId`,
//     repointing SessionRef only for the fork.
//     - Claude stops the provider subprocess first, then writes a
//     sliced session file.
//  2. SQLite truncation at the provider rollback's granularity: Codex
//     deletes whole turns from the user-item's turnIndex (inclusive,
//     matching the turn-boundary cut BOTH Codex truncations make);
//     Claude deletes from the user item itself
//     (DeleteConversationFromItem, matching the session slice at the
//     message uuid).
//
// Returns the anchor turn's surviving item ids (empty for the Codex
// whole-turn cut and whenever the anchor opened its turn) so the
// caller's `user_message:reverted` event can tell the frontend exactly
// which anchor-turn rows to keep — the item-granular cut is decided by
// DeleteConversationFromItem's promoted-row predicate, which must not
// be re-derived in UI code. The post-cut history stamp travels with
// them, read inside the deleting transaction so the event attests
// exactly this cut (docs/architecture/thread-replica-sync.md §4) — a client
// that mirrors the cut keeps its replica entry instead of dropping it.
type revertedConversationCut struct {
	KeptAnchorTurnItemIDs []string
	Stamp                 store.HistoryStamp
}

// UserMessageRevertedEvent is the wire payload for the
// `user_message:reverted` event emitted at the end of a successful
// conversation revert by the edit-and-resend saga
// (RevertConversationAndResendMessage). The frontend consumes this to truncate its timeline to match the
// SQLite cut. Idempotent on the frontend: a removal of an
// already-absent id is a no-op.
type UserMessageRevertedEvent struct {
	TurnStartedSequence   uint64 `json:"turnStartedSequence"`
	TurnCompletedSequence uint64 `json:"turnCompletedSequence"`
	// Replacement is published with the cut once send preparation and persistence finish.
	Replacement *store.Item `json:"replacement,omitempty"`
	// ItemEventSequence fences item frames published before the destructive cut.
	ItemEventSequence uint64 `json:"itemEventSequence"`
	ThreadID          string `json:"threadId"`
	UserItemID        string `json:"userItemId"`
	TurnIndex         int    `json:"turnIndex"`
	// KeptAnchorTurnItemIDs lists the anchor turn's SURVIVING items.
	// Turns after TurnIndex are always fully removed; within the anchor
	// turn the frontend keeps exactly these ids and drops everything
	// else, including pane-only rows that were never persisted. Empty
	// (the common case) means the whole anchor turn is gone: Codex cuts
	// are always turn-granular, and a Claude anchor that opens its turn
	// keeps nothing. Non-empty only for Claude item-granular cuts to a
	// mid-turn anchor (a queued/steered message sharing its turn with an
	// earlier prompt), where the kept prefix is decided by
	// DeleteConversationFromItem's promoted-row predicate, carried here
	// as data so the frontend never re-derives it.
	KeptAnchorTurnItemIDs []string `json:"keptAnchorTurnItemIds,omitempty"`
	// HistoryRev / HistoryEpoch are the thread's history stamps AFTER the
	// cut, read inside the deleting transaction
	// (docs/architecture/thread-replica-sync.md §3, §4). A client that applies
	// this event has mirrored the cut exactly, so it may adopt them and
	// keep its cached window instead of dropping it. Never adopt them on
	// an event whose removal instruction was not fully applied: an
	// overstated stamp would show stale content as fresh (§3.4).
	HistoryRev   int64 `json:"historyRev"`
	HistoryEpoch int64 `json:"historyEpoch"`
	// DraftPendingResend marks the cut as a replacement that leaves the
	// composer draft alone. Always true; older clients rehydrate the
	// composer from a cut that lacks it.
	DraftPendingResend bool `json:"draftPendingResend,omitempty"`
	// ConnectionID attributes replacement recovery to the requesting page load.
	// Every client applies the cut; only that connection records its local marker.
	ConnectionID string `json:"connectionId,omitempty"`
}

func (a *App) rollbackConversationLocked(args rollbackConversationLockedArgs) (cut revertedConversationCut, err error) {
	caps := provider.CapabilitiesForProvider(args.thread.Provider)
	if !caps.SupportsConversationRollback() {
		return cut, fmt.Errorf("%s: provider %q does not support conversation rollback", args.errorPrefix, args.thread.Provider)
	}
	if err := a.store.CheckThreadExecutionAccess(args.thread); err != nil {
		return cut, err
	}
	var home provider.Home
	if providerHasThreadHome(args.thread.Provider) {
		if home, err = a.threadHome(args.thread.ProviderRef()); err != nil {
			return cut, fmt.Errorf("%s: %w", args.errorPrefix, err)
		}
	}
	// Confirmed background-task kill runs before the provider rollback:
	// the Codex terminal-clean RPC needs the session still live, and the
	// tray rows flip inactive immediately after provider-owned work is
	// terminated so killed work never stays advertised as running if a
	// later step fails.
	//
	// On Claude the mark also runs BEFORE the stop: the stop's teardown
	// settles still-running background launches with session_died
	// completion siblings (SettleBackgroundLaunchesForSessionEnd), and a
	// consented revert wants these rows flipped inactive silently instead —
	// the history tail they'd annotate is about to be truncated. An
	// inactive row is excluded from the settle's query, so the mark
	// doubles as the opt-out. The tasks themselves die with the stop's
	// process-group close one step later.
	ctx := context.WithoutCancel(args.ctx)
	if args.clearRunningBackgroundTasks {
		if err := a.killRunningBackgroundTasks(args.thread, args.errorPrefix); err != nil {
			return revertedConversationCut{}, err
		}
	}

	// startFresh is a Claude cut that keeps no message of the session: the
	// truncation clears the session reference in its own transaction.
	var startFresh bool
	switch args.thread.Provider {
	case string(provider.Codex):
		if err := a.rollbackCodexThreadToMessage(ctx, args.thread, args.live, home, args.anchor); err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: %w", args.errorPrefix, err)
		}
	case string(provider.Claude):
		if err := a.stopSessionLocked(args.thread.ID); err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: stop session: %w", args.errorPrefix, err)
		}
		if startFresh, err = a.rollbackClaudeThreadToMessage(args.thread, args.live, home, args.anchor, args.userItem); err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: %w", args.errorPrefix, err)
		}
	case string(provider.Agy):
		if err := a.stopSessionLocked(args.thread.ID); err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: stop session: %w", args.errorPrefix, err)
		}
		if err := a.rollbackAgyThreadToMessage(args.thread, args.live, args.anchor, args.userItem); err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: %w", args.errorPrefix, err)
		}
	default:
		return cut, fmt.Errorf("%s: provider %q does not support conversation rollback", args.errorPrefix, args.thread.Provider)
	}

	// The activity-rail todo list (threads.live_todo) deliberately survives
	// the cut. Claude keys its task list by the thread's live session
	// (claude.Config.TaskListID), which a cut keeps, so the next session
	// still holds the same tasks, tail ones included; clearing AO's copy
	// would only make the rail disagree with what the agent has.

	// If truncation below fails, the timeline still holds the rows and the
	// anchor, and a retry converges: the provider rollback re-runs against
	// the already-cut transcript (the already-cut detector clones it whole).

	// Truncation granularity must match the provider rollback above.
	var draft store.DraftWrite
	switch caps.RollbackGranularity {
	case provider.RollbackTurn:
		_, stamp, written, err := a.store.DeleteConversationFromTurn(args.live, args.userItem.TurnIndex)
		if err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: truncate conversation: %w", args.errorPrefix, err)
		}
		if a.triageRouter() != nil {
			// thread/revert keeps the session live across the cut.
			a.triageRouter().ForgetCutHistory(args.thread.ID, args.userItem.TurnIndex)
		}
		cut, draft = revertedConversationCut{Stamp: stamp}, written
	case provider.RollbackItem:
		// A background launch the cut keeps stays settled when the cut deletes
		// its ending sibling: it has no result card and nothing writes it one
		// (internal/store/background_settle_triggers.go).
		if startFresh {
			keptAnchorTurnItemIDs, stamp, changed, written, err := a.store.DeleteConversationFromItemStartingFresh(args.live, args.userItem.ID)
			if err != nil {
				return revertedConversationCut{}, fmt.Errorf("%s: truncate conversation: %w", args.errorPrefix, err)
			}
			if changed {
				cleared := ""
				a.announceThreadPatch(args.thread.ID, triage.ThreadUpdateEvent{SessionRef: &cleared})
			}
			cut, draft = revertedConversationCut{KeptAnchorTurnItemIDs: keptAnchorTurnItemIDs, Stamp: stamp}, written
			break
		}
		keptAnchorTurnItemIDs, stamp, written, err := a.store.DeleteConversationFromItem(args.live, args.userItem.ID)
		if err != nil {
			return revertedConversationCut{}, fmt.Errorf("%s: truncate conversation: %w", args.errorPrefix, err)
		}
		cut, draft = revertedConversationCut{KeptAnchorTurnItemIDs: keptAnchorTurnItemIDs, Stamp: stamp}, written
	case provider.RollbackNone:
		return cut, fmt.Errorf("%s: provider %q has no rollback granularity", args.errorPrefix, args.thread.Provider)
	default:
		return cut, fmt.Errorf("%s: provider %q has no rollback granularity", args.errorPrefix, args.thread.Provider)
	}
	// A cut that left the thread no turn cleared the session its draft
	// staged. The frame names no screen, so the screen that asked for the
	// cut re-reads too.
	a.announceDraftWrite(transport.ClientIdentity{}, args.thread.ID, time.Now().UnixMilli(), draft)
	return cut, nil
}

// rollbackCodexThreadToMessage cuts Codex history at the last provider-backed
// turn before the rolled-back message. A live paginated thread stays on its
// connection for thread/revert because that handler owns active-turn shutdown,
// the durable cut, and runtime reload. Cold, legacy, empty-prefix, and fork
// fallback paths stop first. Their stop is load-bearing: CleanupThread flips
// the stopped-thread gate (invariant 29) so straggler wire events cannot land
// rows on the timeline the caller is about to truncate.
//
// The cut itself is whichever of upstream's two usable truncations the
// connected app-server and this thread support — `thread/revert` in
// place where it is available (codex >= 0.148 AND a paginated-history
// thread), `thread/fork` plus repoint everywhere else. A successful in-place
// revert keeps SessionRef and the live session. A fallback stops that session
// before forking. Either way the next send sees provider history ending at the
// kept prefix.
//
// Rolling back to turn 0 — or to a prefix with no provider-backed turns of
// the live session, such as its opening prompt — needs neither cut:
// SessionRef clears and the next send starts a fresh Codex thread,
// mirroring rollbackClaudeThreadToMessage's first-turn branch.
// Deliberately NOT routed through a revert-to-empty even where one would
// work: that branch spawns no app-server today, and paying for a process
// to preserve a provider thread whose history would be empty buys
// nothing AO can observe.
func (a *App) rollbackCodexThreadToMessage(ctx context.Context, thread store.Thread, live store.LiveSession, home provider.Home, anchor store.MessageAnchor) error {
	// Which provider thread this AO thread WAS, sampled before any cut can
	// change it — see the forget below.
	previousRef := live.SessionRef()
	forkAnchor := ""
	anchorFound := false
	if anchor.TurnIndex > 0 {
		var err error
		forkAnchor, anchorFound, err = a.resolveCodexForkAnchor(ctx, live, anchor.TurnIndex-1)
		if err != nil {
			return fmt.Errorf("codex rollback: %w", err)
		}
		// The thread reference is only required when a fork is actually
		// needed. A kept prefix of local-only failed sends resolves to
		// no anchor and takes the fresh-thread path below even on a
		// thread that never obtained a SessionRef.
		if anchorFound && live.SessionRef() == "" {
			return fmt.Errorf("codex rollback: turn %d has provider-backed history but thread %s has no Codex thread reference", anchor.TurnIndex, thread.ID)
		}
	}
	// BEFORE any cut, while the connection is still live: a row in the
	// PROVIDER's queue is not in AO's flushqueue at all. It is a
	// row in codex's own SQLite that survives stopSession and that
	// `QueuedItemService::on_thread_idle` dispatches on the next resume. Left
	// alone it would re-run a message the user just rolled back, onto a thread
	// that no longer contains it.
	//
	// Its failure ABORTS the rollback, and before the stop, so nothing has
	// been mutated when it does. A purge that cannot complete leaves messages
	// armed to run against history the user is deleting; refusing is visible
	// and retryable, whereas a message replaying onto a truncated thread days
	// later is neither.
	if err := a.purgeCodexProviderQueueForRollback(thread.ID); err != nil {
		return fmt.Errorf("codex rollback: %w", err)
	}
	a.dropFlushQueue(thread.ID)
	newRef := ""
	if anchorFound {
		// The exclusive anchor the in-place cut needs. Resolved here
		// rather than inside the cut so a lookup failure aborts before
		// any app-server is spawned; not finding one is not a failure
		// (see resolveCodexRevertAnchor) and simply leaves the fork.
		revertAnchor, _, err := a.resolveCodexRevertAnchor(live, anchor.TurnIndex)
		if err != nil {
			return fmt.Errorf("codex rollback: %w", err)
		}

		cut := codexHistoryCut{}
		needsColdCut := true
		if running, ok := a.activeCodexSession(thread.ID); ok &&
			revertAnchor != "" && running.SupportsThreadRevert() {
			// thread/revert is the only Codex cut that owns active-turn
			// shutdown, persistence and runtime reload as one operation. Keep
			// this connection so upstream can enforce that ordering itself.
			var needsFork bool
			cut, needsFork, err = a.tryCodexThreadRevert(
				running, thread.ID, forkAnchor, revertAnchor,
			)
			if err != nil {
				return fmt.Errorf("codex rollback: cut history through %s: %w", forkAnchor, err)
			}
			needsColdCut = needsFork
			if needsFork {
				// A fork changes provider identity and cannot leave this
				// session bound to the source. Stop only after the in-place
				// attempt has given a definite fallback answer.
				if err := a.stopSessionLocked(thread.ID); err != nil {
					return fmt.Errorf("codex rollback: stop session for fork fallback: %w", err)
				}
				cut, err = a.forkCodexThreadHistory(thread, live, home, forkAnchor)
				if err != nil {
					return fmt.Errorf("codex rollback: fork history through %s: %w", forkAnchor, err)
				}
				needsColdCut = false
			}
		}
		if needsColdCut {
			// Cold, legacy and older Codex sessions still require the original
			// handoff. No live operation can safely keep their runtime while a
			// fork repoints the AO thread.
			if err := a.stopSessionLocked(thread.ID); err != nil {
				return fmt.Errorf("codex rollback: stop session: %w", err)
			}
			cut, err = a.cutCodexThreadHistory(thread, live, home, forkAnchor, revertAnchor)
			if err != nil {
				return fmt.Errorf("codex rollback: cut history through %s: %w", forkAnchor, err)
			}
		}
		// An in-place revert keeps the thread the user is editing: same
		// Codex thread id, so SessionRef, provider-side thread cost and
		// any external `codex resume` of it all stay pointed at it. That
		// identity is the entire reason to prefer the cut, so assert it
		// rather than trust it — the provider layer validates the
		// response echo, and this validates that nothing between here
		// and there swapped the thread out from under the rollback.
		if cut.Reverted && cut.ThreadRef != live.SessionRef() {
			return fmt.Errorf(
				"codex rollback: in-place revert of %s answered for thread %q — refusing to repoint a thread that was reverted in place",
				live.SessionRef(), cut.ThreadRef,
			)
		}
		newRef = cut.ThreadRef
	} else {
		// No provider-backed prefix survives. There is no history operation to
		// preserve, so close the active turn and let the next send start fresh.
		if err := a.stopSessionLocked(thread.ID); err != nil {
			return fmt.Errorf("codex rollback: stop empty-prefix session: %w", err)
		}
	}
	if err := a.writeSessionRef(thread.ID, newRef); err != nil {
		return fmt.Errorf("codex rollback: persist rolled-back state: %w", err)
	}
	if newRef != previousRef {
		// The stored provider-side cost is keyed by the AO thread id but
		// DESCRIBES the Codex thread it was read from. A fork moved this
		// thread onto a new one carrying a shorter history, and the turn-0
		// branch left it with no Codex thread at all — either way the figure
		// now belongs to a thread this one no longer is, and it would keep
		// being shown until some later settled turn happened to re-read it.
		// An in-place revert takes neither branch: same thread id, and its
		// next read updates the same row.
		//
		// After the persist, deliberately: a failed UpdateSessionRef leaves the
		// row still pointing at previousRef, which the stored figure still
		// correctly describes.
		a.forgetCodexThreadCost(thread.ID)
	}
	return nil
}

// knownCodexProviderTurnCountBefore counts the distinct AO turn
// indexes of live's session below beforeTurnIndex whose user message
// provably reached the provider (a stamped provider_item_id on a
// non-wire-only user row). resolveCodexForkAnchor uses it as the
// cross-check that an anchor miss really means "empty provider prefix"
// and not a legacy-data hole.
func (a *App) knownCodexProviderTurnCountBefore(ctx context.Context, live store.LiveSession, beforeTurnIndex int) (int, error) {
	rows, err := a.store.ListUserTextMetaBefore(ctx, live, beforeTurnIndex)
	if err != nil {
		return 0, err
	}
	turns := make(map[int]struct{})
	for _, row := range rows {
		if itemmeta.IsWireOnly(row.Meta) || usermessage.ReadProviderItemID(row.Meta) == "" {
			continue
		}
		turns[row.TurnIndex] = struct{}{}
	}
	return len(turns), nil
}

// rereadLiveSession reads live's thread again after a step that may have
// written its resume state (a stopped process's last frames). The thread
// must still run the same session: a cut acts on the session the caller
// checked its target against.
func (a *App) rereadLiveSession(live store.LiveSession) (store.LiveSession, error) {
	latest, err := a.store.LiveSession(live.ThreadID())
	if err != nil {
		return store.LiveSession{}, err
	}
	if latest.Seq() != live.Seq() {
		return store.LiveSession{}, fmt.Errorf("thread %s: %w", live.ThreadID(), store.ErrLiveSessionChanged)
	}
	return latest, nil
}
