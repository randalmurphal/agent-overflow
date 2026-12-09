// The host's UI render trace file (<configDir>/ui-trace), as the sink
// utils/uiRenderTrace.ts writes through, and the pane summary its
// `chat.state` records carry.

import { AppendUIRenderTraceBatch, BookmarkUIRenderTrace } from './bindings';
import { getActiveTurn } from './threadStatuses.svelte';
import type { ThreadPane } from './thread.svelte';
import type { UiTraceFile } from '../utils/uiRenderTrace';

export const uiTraceFile: UiTraceFile = Object.freeze({
  append: (lines: string[]) => AppendUIRenderTraceBatch(lines),
  bookmark: () => BookmarkUIRenderTrace(),
});

export function summarizePaneForTrace(pane: ThreadPane): Record<string, unknown> {
  return {
    threadId: pane.threadId,
    provider: pane.thread?.provider ?? null,
    mode: pane.thread?.mode ?? null,
    loading: pane.loading,
    itemCount: pane.items.length,
    timelineRevision: pane.timelineRevision,
    oldestLoadedTurnIndex: pane.oldestLoadedTurnIndex,
    hasMoreHistory: pane.hasMoreHistory,
    loadingOlder: pane.loadingOlder,
    activeTurn: ((): { turnId: string; turnIndex: number; startedAt: number } | null => {
      const turn = getActiveTurn(pane.threadId);
      return turn
        ? { turnId: turn.turnId, turnIndex: turn.turnIndex, startedAt: turn.startedAt }
        : null;
    })(),
    latestSettledTurn: pane.latestSettledTurn
      ? {
          turnId: pane.latestSettledTurn.turnId,
          turnIndex: pane.latestSettledTurn.turnIndex,
          assistantMessageId: pane.latestSettledTurn.assistantMessageId,
          stopReason: pane.latestSettledTurn.stopReason,
        }
      : null,
    pendingApprovals: pane.pendingApprovals.map((approval) => ({
      requestId: approval.requestId,
      threadId: approval.threadId,
      kind: approval.kind ?? '',
      toolName: approval.toolName,
    })),
    showTerminal: pane.showTerminal,
    showPlanSidebar: pane.showPlanSidebar,
    showReviewPane: pane.showReviewPane,
    // The items array used to live here. It dominated the trace file
    // (single chat.state snapshot averaged ~45 KB on a 228-item thread,
    // burning ~25% of the 10 MB rotation cap on data that changes very
    // slowly between consecutive emissions). The DOM traces capture
    // rendered row identity and scroll geometry; row text is intentionally
    // omitted so DEBUG tracing does not walk every mounted row's text.
  };
}
