<script lang="ts">
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { Item } from '../../types/models';
  import AbandonedBlocksNotification from './AbandonedBlocksNotification.svelte';
  import APIErrorRow from './APIErrorRow.svelte';
  import APIRetryRow from './APIRetryRow.svelte';
  import AssistantMessage from './AssistantMessage.svelte';
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import AsyncQuestionCard from './AsyncQuestionCard.svelte';
  import CompactionDivider from './CompactionDivider.svelte';
  import SessionDivider from './SessionDivider.svelte';
  import CompactionReasoning from './CompactionReasoning.svelte';
  import CommandResultRow from './CommandResultRow.svelte';
  import GeneratedImageMessage from './GeneratedImageMessage.svelte';
  import NotificationRow from './NotificationRow.svelte';
  import SessionDiedNotification from './SessionDiedNotification.svelte';
  import TerminalInteractionRow from './TerminalInteractionRow.svelte';
  import ThinkingBlock from './ThinkingBlock.svelte';
  import ToolCallCard from './ToolCallCard.svelte';
  import UserMessage from './UserMessage.svelte';
  import AgentMessageRow from './AgentMessageRow.svelte';
  import { agentMessageFromItem } from '../../utils/agentMessage';
  import { parseJsonObject } from '../../utils/parseJsonObject';
  import { notificationKindOf } from '../../utils/notificationKind';
  import { generatedImageRow } from '../../utils/generatedImageMeta';
  import { ABANDONED_BLOCKS_NOTIFICATION_KIND, discardedItemIds } from '../../utils/discardedItems';
  import type { UserMessageActions } from './userMessageActions';

  let {
    pane,
    item,
    orphan = false,
    userMessageActions,
    codexSubagentReceiverLabels = new Map<string, string>(),
  }: {
    pane: ThreadPane;
    item: Item;
    orphan?: boolean;
    userMessageActions?: UserMessageActions;
    codexSubagentReceiverLabels?: ReadonlyMap<string, string>;
  } = $props();

  // Resolve by id at the row boundary so ordinary leaf streams can update
  // this row without forcing MessageTimeline to rebuild the whole
  // virtualizer data array. The prop remains the structural fallback for the
  // brief teardown / prune window where the row outlives the pane item.
  const displayItem = $derived(pane.getItemById(item.id) ?? item);

  // A notification's kind picks its renderer: session-died notifications
  // carry their own (the historical record of a process exit), and so does
  // the abandoned-blocks record. Plain `notification` rows fall back to
  // NotificationRow's generic shape.
  const notificationKind = $derived(
    displayItem.kind === 'notification' ? notificationKindOf(displayItem) : '',
  );

  // A generated picture is an assistant_text row carrying an imported
  // attachment (utils/generatedImageMeta.ts). It renders at prose level like
  // any other assistant row, with its own body; a row that is not one falls
  // through to AssistantMessage untouched.
  const isGeneratedImage = $derived(generatedImageRow(displayItem) !== null);

  // A user_text another agent wrote is not the person speaking: it renders
  // as an agent-message row (utils/agentMessage.ts), keyed on its origin.
  const agentMessage = $derived(agentMessageFromItem(displayItem));

  // A streamed row Claude discarded after a stalled response. The server
  // marks the row when it serves it (`discardedBy`), so the mark holds
  // through reload, paging and window trimming whether or not the record
  // row is loaded; a row still in the live window before the wire refresh
  // re-pushes it is marked from the record (utils/discardedItems.ts).
  const discarded = $derived(
    (displayItem.kind === 'assistant_text' || displayItem.kind === 'thinking')
      && (
        Boolean(displayItem.discardedBy)
        || (pane.discardedItemIds ?? discardedItemIds(pane.items)).has(displayItem.id)
      ),
  );
</script>

<!-- kind / role / status ride the row root beside the id because the
     harness bridge's viewport snapshot (lib/harness/snapshot.ts) has to
     answer "what is on screen" WITHOUT re-deriving item semantics from
     class names or renderer shapes. They are the row's own discriminators
     (frontend/AGENTS.md: discriminate by `kind`, never role or content),
     read straight off the resolved item so the DOM cannot disagree with
     what the pane thinks it rendered. Three attributes, no state, no
     cost: keep it that way rather than growing a per-renderer vocabulary
     here. `data-discarded` is the one derived fact beside them: it is not
     on the item (the row is immutable history) but on the record row that
     follows it, so a reader of the DOM can tell a discarded row without
     reading two rows. -->
<div
  data-item-id={displayItem.id}
  data-item-kind={displayItem.kind}
  data-item-role={displayItem.role}
  data-item-status={displayItem.status}
  data-discarded={discarded ? 'true' : undefined}
>
  {#if orphan}
    <div
      class="mb-1 flex items-center gap-2 text-xs text-warning"
      role="status"
      aria-label="Orphan Subagent Item"
    >
      <span aria-hidden="true">⚠</span>
      <span>Orphan subagent entry — parent tool call not found.</span>
    </div>
  {/if}
  <!-- AskUserQuestion no longer suppressed: the backend now persists
       it as a normal tool_call → tool_completion lifecycle. The
       in-composer ComposerPendingUserInputPanel still drives the live
       interaction; the timeline row (rendered by AskUserQuestionCard
       inside ToolCallCard) is the persisted historical record that
       survives reloads, forks, and restores. See
       internal/provider/claude/parse_assistant.go and parse_user.go. -->
  {#if agentMessage}
    <AgentMessageRow {pane} item={displayItem} message={agentMessage} />
  {:else if displayItem.kind === 'user_text'}
    <UserMessage
      {pane}
      item={displayItem}
      actions={userMessageActions}
    />
  {:else if displayItem.kind === 'tool_call' || displayItem.kind === 'tool_completion'}
    <ToolCallCard {pane} item={displayItem} {codexSubagentReceiverLabels} />
  {:else if displayItem.kind === 'thinking'}
    <ThinkingBlock {pane} item={displayItem} {discarded} />
  {:else if displayItem.kind === 'compaction_reasoning'}
    <CompactionReasoning {pane} item={displayItem} />
  {:else if displayItem.kind === 'command_result'}
    <!-- Output of a CLI-executed slash command. Explicit branch, because the
         fallback below is the assistant bubble and this row has no model
         behind it at all. -->
    <CommandResultRow {pane} item={displayItem} />
  {:else if displayItem.kind === 'terminal_interaction'}
    <TerminalInteractionRow {pane} item={displayItem} />
  {:else if displayItem.kind === 'notification'}
    {#if notificationKind === 'session_died'}
      <SessionDiedNotification item={displayItem} />
    {:else if notificationKind === ABANDONED_BLOCKS_NOTIFICATION_KIND}
      <AbandonedBlocksNotification {pane} item={displayItem} />
    {:else}
      <NotificationRow item={displayItem} />
    {/if}
  {:else if displayItem.kind === 'api_retry'}
    <APIRetryRow item={displayItem} />
  {:else if displayItem.kind === 'api_error'}
    <APIErrorRow item={displayItem} provider={pane.thread?.provider} />
  {:else if displayItem.kind === 'error'}
    <div class="mb-4 rounded-[var(--radius-control)] border border-error/30 bg-error/10 px-3 py-2 text-sm text-error" data-find-text>
      {displayItem.summary}
    </div>
  {:else if displayItem.kind === 'compaction'}
    <CompactionDivider {pane} item={displayItem} />
  {:else if displayItem.kind === 'session'}
    <SessionDivider {pane} item={displayItem} />
  {:else if isGeneratedImage}
    <GeneratedImageMessage {pane} item={displayItem} />
  {:else if displayItem.kind === 'assistant_text' && Array.isArray(parseJsonObject(displayItem.meta)?.questions)}
    <RenderBoundary label="Agent questions" testId="async-question-card-error"><AsyncQuestionCard item={displayItem} workspacePath={pane.thread?.worktreePath || pane.thread?.workspacePath || ''} /></RenderBoundary>
  {:else}
    <AssistantMessage {pane} item={displayItem} {discarded} />
  {/if}
</div>
