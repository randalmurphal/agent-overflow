<script lang="ts">
  // Main and agent transcripts use the same renderer. A run renders
  // one level of rows through the same snippet.
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { ActivityRunChild, TimelineNode } from '../../utils/subagentGrouping';
  import type { UserMessageActions } from './userMessageActions';
  import ActivityRun from './ActivityRun.svelte';
  import ReadGroupRow from './ReadGroupRow.svelte';
  import SubagentGroup from './SubagentGroup.svelte';
  import TimelineLeaf from './TimelineLeaf.svelte';
  import TimelineNodeView from './TimelineNodeView.svelte';
  import WaitGroup from './WaitGroup.svelte';

  let {
    pane,
    node,
    userMessageActions,
    codexSubagentReceiverLabels = new Map<string, string>(),
  }: {
    pane: ThreadPane;
    node: TimelineNode;
    userMessageActions?: UserMessageActions;
    codexSubagentReceiverLabels?: ReadonlyMap<string, string>;
  } = $props();
</script>

{#snippet renderNode(child: ActivityRunChild)}
  <TimelineNodeView
    {pane}
    node={child}
    {userMessageActions}
    {codexSubagentReceiverLabels}
  />
{/snippet}

{#if node.kind === 'leaf'}
  <TimelineLeaf
    {pane}
    item={node.item}
    {userMessageActions}
    {codexSubagentReceiverLabels}
  />
{:else if node.kind === 'group'}
  <SubagentGroup {pane} group={node} />
{:else if node.kind === 'wait_group'}
  <WaitGroup
    {pane}
    group={node}
    {userMessageActions}
    {codexSubagentReceiverLabels}
  />
{:else if node.kind === 'read_group'}
  <ReadGroupRow {pane} group={node} />
{:else if node.kind === 'activity_run'}
  <ActivityRun
    {pane}
    run={node}
    live={node.live}
    atTail={node.atTail}
    {renderNode}
  />
{/if}
