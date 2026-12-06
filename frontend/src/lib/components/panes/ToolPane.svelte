<script module lang="ts">
  import { errString } from '../../utils/errors';
  import { createCachedComponentLoader, type CachedComponentLoader } from '../../utils/lazyComponent';
  import type { ToolPaneKind } from '../../stores/paneLayout.svelte';

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const TOOL_LOADERS: Record<ToolPaneKind, CachedComponentLoader<any>> = {
    pulls: createCachedComponentLoader(() => import('../pulls/PullsPane.svelte')),
    workflows: createCachedComponentLoader(() => import('../workflows/WorkflowsPane.svelte')),
    issues: createCachedComponentLoader(() => import('../issues/IssuesPane.svelte')),
  };
</script>

<script lang="ts">
  // The body of a tool pane (toolPanes.svelte.ts): an app-wide surface in the
  // strip with no thread behind it. PaneHost owns the section around it
  // (measuring, width, focus on pointerdown, reorder drops); this component
  // owns the render boundary and the lazily loaded tool body, which renders
  // its own ToolPaneHeader.
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import ToolPaneHeader from './ToolPaneHeader.svelte';
  import { getFocusedPaneId } from '../../stores/panes.svelte';
  import { openSettingsOverlay } from '../../stores/settingsOverlay.svelte';
  import { noteToolUsed } from '../../stores/toolPanes.svelte';
  import { anyTrackersOn } from '../../stores/trackers.svelte';

  interface Props {
    paneId: string;
    kind: ToolPaneKind;
    onPaneDragStart?: (event: DragEvent) => void;
  }

  let { paneId, kind, onPaneDragStart }: Props = $props();

  // Captured ONCE: a tool pane's kind is fixed for its lifetime, and a divider
  // drag replaces the layout item behind these props every frame.
  // svelte-ignore state_referenced_locally
  const loader = TOOL_LOADERS[kind];
  let featureDisabled = $derived(kind === 'issues' && !anyTrackersOn());
  let Body = $state.raw(loader.peek());
  let loadError = $state.raw<unknown>(null);

  $effect(() => {
    if (featureDisabled || Body) return;
    let current = true;
    loader.load().then(
      (component) => { if (current) Body = component; },
      (err: unknown) => { if (current) loadError = err; },
    );
    return () => { current = false; };
  });

  // Focusing a tool pane is using it: the sidebar's tools row labels the tool
  // used last once focus moves elsewhere.
  let focused = $derived(getFocusedPaneId() === paneId);
  $effect(() => {
    if (focused) noteToolUsed(kind);
  });
</script>

<RenderBoundary label="This tool pane" testId="pane-render-error">
  <div class="flex h-full min-h-0 flex-col" data-testid={`tool-pane-${kind}`}>
    {#if featureDisabled}
      <ToolPaneHeader {paneId} {kind} {onPaneDragStart} />
      <div class="flex flex-1 flex-col items-start gap-3 px-4 py-6 text-sm text-fg-muted" role="status" data-testid="tool-pane-disabled">
        <p>Issue trackers are turned off in Settings &gt; Experimental. Turn them on to use Issues.</p>
        <button
          type="button"
          class="cursor-pointer rounded-[var(--radius-field)] border border-border-subtle px-2.5 py-1 text-xs text-fg hover:bg-surface-2/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
          onclick={() => openSettingsOverlay('experimental')}
        >
          Open Experimental settings
        </button>
      </div>
    {:else if Body}
      <Body {paneId} {onPaneDragStart} />
    {:else if loadError}
      <ToolPaneHeader {paneId} {kind} {onPaneDragStart} />
      <div class="flex flex-1 items-center justify-center px-4 text-sm text-error" data-testid="tool-pane-load-error">
        Failed to load: {errString(loadError)}
      </div>
    {:else}
      <ToolPaneHeader {paneId} {kind} {onPaneDragStart} />
      <div class="flex flex-1 items-center justify-center text-xs text-fg-muted">Loading…</div>
    {/if}
  </div>
</RenderBoundary>
