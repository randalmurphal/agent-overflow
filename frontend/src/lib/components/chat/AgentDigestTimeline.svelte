<script lang="ts">
  import { untrack } from 'svelte';
  import { SvelteSet } from 'svelte/reactivity';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { createAgentScopeView, type AgentScopeView } from '../../stores/agentScopeView.svelte';
  import { collectTimelineNodeItemIds, groupItemsBySubagent, timelineNodeKey, type ActivityRunChild } from '../../utils/subagentGrouping';
  import { ACTIVITY_RUN_CHUNK_ROWS } from '../../utils/activityRunWindow';
  import { groupActivityRuns } from '../../utils/activityRunGrouping';
  import { subagentDisplayLabels } from '../../utils/subagentLaunch';
  import { createLifetime } from '../../utils/lifetime';
  import SubagentBodyClip from './SubagentBodyClip.svelte';
  import TimelineNodeView from './TimelineNodeView.svelte';

  let { pane, scopeId, id, viewKey, digestItemId, keepFinalText = true, live, maxHeight }: {
    pane: ThreadPane; scopeId: string; id: string; viewKey: string; digestItemId?: string;
    keepFinalText?: boolean; live: boolean; maxHeight?: string;
  } = $props();
  let sourceThreadId = $derived(pane.threadId);
  let view = $state.raw<AgentScopeView | null>(null);
  $effect(() => {
    const source = pane;
    const scope = scopeId;
    const rowId = viewKey;
    const execution = digestItemId;
    if (!sourceThreadId) return;
    const current = untrack(() => createAgentScopeView(source, scope, {
      viewKey: rowId, toolsOnly: !execution, digestItemId: execution,
      openAgentPane: (id, label) => source.openAgentPane(id, label),
    }));
    view = current;
    untrack(() => fetching.clear());
    untrack(() => current.start());
    return () => { current.dispose(); if (view === current) view = null; };
  });
  type Boundary = { kind: 'boundary'; id: string; runId?: string; direction: 'before' | 'after'; count?: number };
  type DigestNode = ActivityRunChild | Boundary;
  const fetching = new SvelteSet<string>();
  // A launch can replace a tool in place. Grouping and receiver labels
  // follow the same structural change, independent of text updates.
  const transcript = $derived.by(() => {
    if (!view) return;
    void view.pane.timelineRevision;
    return { pane: view.pane, items: view.items };
  });
  let nodes = $derived.by<DigestNode[]>(() => {
    if (!transcript) return [];
    const scoped = transcript.pane;
    void scoped.activityRuns.revision;
    void scoped.loading;
    const items = scoped.activityRuns.loadedItems(transcript.items);
    const groups = untrack(() => groupActivityRuns(groupItemsBySubagent(items), {
      identity: scoped.activityRuns, getItem: scoped.getItemById, withheld: [],
      windowReachesTail: !scoped.hasMoreNewer, promptedItemIds: scoped.promptedItemIds,
    }));
    const result: DigestNode[] = [];
    // The scope selects the execution's prompt, activity and answer.
    // A card can withhold unfinished or separately displayed text, and
    // nested cards belong in the agent pane. The tray has a tools scope.
    function append(row: ActivityRunChild) {
      if (digestItemId) {
        if (row.kind === 'group') return;
        if (row.kind === 'leaf' && row.item.kind === 'assistant_text' && !keepFinalText) return;
        if (row.kind === 'wait_group' && row.children.some(child => child.kind === 'group')) {
          row = { ...row, children: row.children.filter(child => child.kind === 'leaf') };
        }
      }
      result.push(row);
    }
    if (scoped.hasMoreHistory) result.push({ kind: 'boundary', id: 'older', direction: 'before' });
    for (const node of groups) {
      if (node.kind !== 'activity_run') {
        append(node);
        continue;
      }
      // A boundary belongs to its loaded edge. When that edge moves, the
      // virtualizer anchors the surviving tool row through the prepend.
      if (node.unshippedBefore) result.push({ kind: 'boundary', id: `${node.runId}:before:${node.loadedFirstItemId}`, runId: node.runId, direction: 'before', count: node.unshippedBefore });
      for (const row of node.children) append(row);
      if (node.unshippedAfter) result.push({ kind: 'boundary', id: `${node.runId}:after:${node.loadedLastItemId}`, runId: node.runId, direction: 'after', count: node.unshippedAfter });
    }
    if (scoped.hasMoreNewer) result.push({ kind: 'boundary', id: 'newer', direction: 'after' });
    return result;
  });
  async function loadBoundary(boundary: Boundary) {
    const current = view;
    if (!current || fetching.has(boundary.id)) return;
    fetching.add(boundary.id);
    try {
      if (boundary.runId) await current.pane.activityRuns.fetchMembers(boundary.runId, {
        direction: boundary.direction, limit: ACTIVITY_RUN_CHUNK_ROWS,
      });
      else if (boundary.direction === 'before') await current.pane.loadOlder();
      else await current.pane.loadNewer();
    } finally {
      if (view === current) fetching.delete(boundary.id);
    }
  }
  // A window edge whose last page failed or went nowhere: automatic paging
  // leaves it until the edge moves (`olderStalled` / `newerStalled`), and a
  // click still asks.
  function edgeStalled(boundary: Boundary): boolean {
    if (boundary.runId || !view) return false;
    return boundary.direction === 'before' ? view.pane.olderStalled : view.pane.newerStalled;
  }
  // A boundary loads when it reaches the clip viewport, independently of the
  // virtualizer's overscan. Each run retains its own membership cursor.
  function observeBoundary(element: HTMLElement, getBoundary: () => Boundary) {
    const life = createLifetime();
    life.observe(new IntersectionObserver(entries => {
      if (!entries.some(entry => entry.isIntersecting)) return;
      const boundary = getBoundary();
      if (!edgeStalled(boundary)) void loadBoundary(boundary);
    }, { root: element.closest('[data-testid="subagent-group-scroll"]') }), element);
    return { destroy: life.dispose };
  }
  const receiverLabels = $derived(subagentDisplayLabels(transcript?.items ?? [], view?.pane.thread?.provider));
  let windowOwner = $derived(view ? {
    get lastLiveContentAt() { return live ? view?.pane.lastLiveContentAt : undefined; },
    attach: view.pane.attachScrollController,
    detach: view.pane.detachScrollController,
    itemIds(node: DigestNode): Iterable<string> {
      const ids = new Set<string>();
      if (node.kind !== 'boundary') collectTimelineNodeItemIds(node, ids);
      return ids;
    },
  } : undefined);
</script>

{#snippet renderNode(node: DigestNode)}
  {#if node.kind === 'boundary'}
    <button class="block w-full py-1 text-left text-xs text-accent" use:observeBoundary={() => node}
      disabled={fetching.has(node.id)} onclick={() => loadBoundary(node)}>
      {#if fetching.has(node.id)}
        Loading…
      {:else}
        {node.count ?? 'Load'} {node.direction === 'before' ? 'earlier' : 'newer'} {node.count === 1 ? 'activity' : 'activities'}
      {/if}
    </button>
  {:else if view}
    <TimelineNodeView pane={view.pane} {node} codexSubagentReceiverLabels={receiverLabels} />
  {/if}
{/snippet}

<div {id} class="ml-5 border-l border-border-subtle bg-surface-0/35 px-3 py-2" role="region" aria-label="Subagent Timeline" data-testid="subagent-group-body">
    {#if view?.gone}
      <p role="status" class="text-xs text-text-secondary">Agent activity is no longer available.</p>
    {:else if view?.error}
      <p role="alert" class="text-xs text-text-secondary">{view.error}</p>
      <button class="text-xs text-accent" onclick={() => view?.pane.retryHistoryLoad()}>Retry</button>
    {/if}
    {#if !view?.gone && nodes.length > 0}
      <SubagentBodyClip getKey={node => node.kind === 'boundary' ? `boundary:${node.id}` : timelineNodeKey(node)} {nodes} {maxHeight} {renderNode} {windowOwner} />
    {:else if !view?.gone && !view?.error}
      <p class="text-xs text-text-secondary italic">{view?.pane.loading ? 'Loading activity…' : digestItemId ? 'No activity yet.' : 'No tool activity yet.'}</p>
    {/if}
</div>
