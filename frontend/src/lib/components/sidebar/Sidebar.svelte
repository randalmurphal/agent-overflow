<script lang="ts">
  // Sidebar layout shell. Composes the sub-sections; any domain logic
  // (filtering, project creation, settings launch) lives in the children.
  // Keep this file a layout-only file — if you're tempted to add a
  // handler here, it probably belongs in the relevant child.

  import { onDestroy } from 'svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { subscribeJumpHints, trackSidebarJumpRows } from '../../stores/keyboardModifiers.svelte';
  import {
    closeSidebarPeek,
    getSidebarPeekWidth,
    getSidebarShownWidth,
    openSidebarPeek,
    persistSidebarWidth,
    pruneSidebarTransientState,
    setSidebarShownWidthLive,
    sidebarPresentation,
  } from '../../stores/sidebarLayout.svelte';
  import { onAirspaceChange, registerAirspaceSurface } from '../../utils/paneAirspace.svelte';
  import { hasOpenSurfaceOwnedBy } from '../../utils/popoverOwnership';
  import { createLifetime } from '../../utils/lifetime';
  import { createSidebarPeekIntent } from './sidebarPeek';
  import { getCompactScreen, isCompactLayout } from '../../stores/layoutMode.svelte';
  import SidebarToggleButton from './SidebarToggleButton.svelte';
  import SidebarSearch from './SidebarSearch.svelte';
  import ProjectsSection from './ProjectsSection.svelte';
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import UsageFooter from './UsageFooter.svelte';
  import SystemStatsFooter from './SystemStatsFooter.svelte';
  import ToolsRow from './ToolsRow.svelte';
  import SettingsFooter from './SettingsFooter.svelte';
  import SidebarResizer from './SidebarResizer.svelte';
  import { keepLinkedThreadSetups, releaseLinkedThreadSetups } from '../../stores/threadLinkMarks.svelte';

  interface Props {
    pane: ThreadPane | null;
    onOpenSettings?: () => void;
    /** Palette/command hook: receives a focus callback for the search input. */
    registerFocusSearch?: (focus: () => void) => void;
  }

  let {
    pane,
    onOpenSettings,
    registerFocusSearch,
  }: Props = $props();

  // No read of its own: the projects, their threads and their groups are one
  // tree, read as one round from boot and from every hello and gap
  // (stores/sidebarCatalogs.ts). A read here would supersede that round's
  // project read and leave its tree held.

  // Install the global Cmd/Ctrl modifier listener for the Cmd+1..9 jump
  // hints. The store refcounts subscribers so multiple sidebar mounts
  // (HMR, tests) don't duplicate listeners.
  const releaseJumpHints = subscribeJumpHints();
  onDestroy(releaseJumpHints);
  // The linked tickets' marks read their projects' status groups.
  $effect(() => keepLinkedThreadSetups());
  onDestroy(releaseLinkedThreadSetups);

  let compact = $derived(isCompactLayout());
  // Compact has no rail and no resizer: the list IS the root screen, so
  // collapsing it would leave nothing (sidebarPresentation is `docked`
  // there). The stored flag is kept, not cleared, so a window widened
  // back honours the user's choice. A narrow desktop window shows the
  // rail without touching the stored flag.
  let presentation = $derived(sidebarPresentation());
  // A pin made while narrow lasts until the window is wide again, and a
  // peek until the rail goes.
  $effect(() => {
    pruneSidebarTransientState();
  });
  let listInert = $derived(compact && getCompactScreen() !== 'list');

  // One body serves the docked sidebar and the peek, so moving between them
  // keeps its scroll, focus, inline edits and the dialogs it opened. A
  // window that narrows under an open dialog the sidebar opened (or a zoom
  // step that raises the floor) lays it over the panes as a peek instead
  // of unmounting the dialog; the dialog's close then lets the peek go.
  // Before the DOM updates, so the body is never torn down in between.
  let bodyEl: HTMLElement | null = null;
  $effect.pre(() => {
    if (presentation === 'rail' && bodyEl !== null && hasOpenSurfaceOwnedBy(bodyEl)) openSidebarPeek();
  });

  function sidebarBody(node: HTMLElement): () => void {
    bodyEl = node;
    return () => {
      bodyEl = null;
    };
  }

  // ─── Peek ──────────────────────────────────────────────────────────────
  // While the rail shows, a mouse resting on it lays the whole sidebar over
  // the panes (sidebarPeek.ts owns the timing). The peek stays while the
  // pointer is inside it, while a field in it is being typed in or the
  // keyboard is moving through it, while a menu, popover or dialog it
  // opened is up (it would unmount its opener), and while a drag from it is
  // in flight. A drag that leaves it hides it without unmounting the row
  // being dragged; the drag's end closes it.
  let railEl: HTMLElement | null = null;
  let peekEl: HTMLElement | null = null;
  let pointerOnRail = false;
  let pointerInPeek = false;
  let dragFromPeek = $state(false);
  let dragLeftPeek = $state(false);
  // Where focus was before the peek: an Escape out of it goes back there
  // (search opened it and took focus, or a row button took it).
  let peekReturnFocus: HTMLElement | null = null;
  const sidebarLife = createLifetime();
  onDestroy(sidebarLife.dispose);
  let stopAwayWatch: (() => void) | null = null;

  const peek = createSidebarPeekIntent({
    open: openSidebarPeek,
    close: closeSidebarPeek,
    held: () =>
      pointerInPeek
      || dragFromPeek
      || (peekEl !== null && (focusHoldsPeek(peekEl) || hasOpenSurfaceOwnedBy(peekEl))),
  });
  onDestroy(peek.dispose);

  // A mouse click focuses a button in Chromium (not in WebKit), and that
  // focus must not keep the peek up once the pointer has gone: only a field
  // being typed in, or keyboard navigation (`:focus-visible`), holds it.
  function focusHoldsPeek(node: HTMLElement): boolean {
    const el = document.activeElement;
    if (!(el instanceof HTMLElement) || !node.contains(el)) return false;
    return el.isContentEditable || el.matches('input, textarea, select, :focus-visible');
  }

  function onRailPointerOver(event: PointerEvent): void {
    pointerOnRail = event.pointerType === 'mouse';
    const onToggle = event.target instanceof Element
      && event.target.closest('[data-testid="sidebar-collapse-toggle"]') !== null;
    peek.railHover(event, onToggle);
  }

  function stopAwayWatching(): void {
    stopAwayWatch?.();
    stopAwayWatch = null;
  }

  function onRailPointerLeave(): void {
    pointerOnRail = false;
    peek.railLeave();
    stopAwayWatching();
    // The peek opened over a pointer that had not moved, so the browser
    // still had the rail hovered: the pointer leaving is reported here, not
    // on the peek. Into the peek, its own pointerenter follows at once.
    if (peekEl !== null && pointerInPeek) {
      pointerInPeek = false;
      peek.release();
    }
  }

  function railPanel(node: HTMLElement): () => void {
    railEl = node;
    return () => {
      railEl = null;
      // Unmounted under the pointer (Expand clicked): no pointerleave comes.
      pointerOnRail = false;
      stopAwayWatching();
    };
  }

  // The peek closed under a pointer that has not moved: the rail comes back
  // beneath it, and must not open the peek again until the pointer has left
  // the rail (or is seen anywhere else).
  function suppressRailUntilAway(): void {
    peek.suppressUntilRailLeave();
    stopAwayWatching();
    stopAwayWatch = sidebarLife.listen(window, 'pointermove', (event: PointerEvent) => {
      if (!peek.suppressed || !(event.target instanceof Node && railEl?.contains(event.target))) {
        peek.pointerAwayFromRail();
        stopAwayWatching();
      }
    }, true);
  }

  function peekPanel(node: HTMLElement): () => void {
    peekEl = node;
    // Opened from the rail, the peek appears under a pointer that has not
    // moved; boundary events only follow the next move.
    pointerInPeek = pointerOnRail;
    const before = document.activeElement;
    peekReturnFocus = before instanceof HTMLElement && before !== document.body && !node.contains(before)
      ? before
      : null;
    const life = createLifetime();
    // A layer in the airspace registry, not an overlay: it hides a native
    // browser view it covers without counting as an open overlay that
    // disables commands.
    life.add(registerAirspaceSurface(node, { overlay: false }));
    let stopDragWatch: (() => void) | null = null;
    life.listen(node, 'pointerenter', (event: PointerEvent) => {
      if (event.pointerType !== 'mouse') return;
      pointerInPeek = true;
      peek.panelEnter();
    });
    life.listen(node, 'pointerleave', (event: PointerEvent) => {
      if (event.pointerType !== 'mouse') return;
      pointerInPeek = false;
      peek.release();
    });
    life.listen(node, 'focusout', (event: FocusEvent) => {
      if (!(event.relatedTarget instanceof Node && node.contains(event.relatedTarget))) peek.release();
    });
    // WebKit removes a focused field (a rename committed) without a
    // focusout, so a field gone from under the focus can leave the peek
    // up with nothing holding it: a press anywhere else asks again.
    life.listen(window, 'pointerdown', (event: PointerEvent) => {
      if (!(event.target instanceof Node && node.contains(event.target))) peek.release();
    }, true);
    // The drag's end, however it reaches here: `dragend` from a row still
    // in the peek, a drop anywhere (an in-sidebar drop can unmount the row
    // first, and `dragend` on a detached row reaches no listener), or the
    // first pointer move after a drag cancelled with its row gone (the
    // browser sends no pointer events while dragging). The engine may start
    // the OS drag after `dragstart`, so a pointer move counts only once the
    // drag session delivered a `dragover` (usePaneThreadDrag's rule).
    //
    // The drag's start cancelled the pointer, which left the peek, so a drop
    // inside it ends with the pointer resting there unannounced: it holds
    // the peek until the next move says where the pointer is.
    let sessionSeen = false;
    const endDrag = (event: Event): void => {
      if (!dragFromPeek) return;
      if (event.type === 'pointermove' && !sessionSeen) return;
      stopDragWatch?.();
      stopDragWatch = null;
      const left = dragLeftPeek;
      dragFromPeek = false;
      dragLeftPeek = false;
      if (left) {
        peek.closeNow();
        return;
      }
      if (event.type === 'drop' && event.target instanceof Node && node.contains(event.target)) {
        pointerInPeek = true;
        stopDragWatch = life.listen(window, 'pointermove', (move: PointerEvent) => {
          stopDragWatch?.();
          stopDragWatch = null;
          if (move.target instanceof Node && node.contains(move.target)) return;
          pointerInPeek = false;
          peek.release();
        }, true);
        return;
      }
      peek.release();
    };
    life.listen(node, 'dragstart', () => {
      dragFromPeek = true;
      sessionSeen = false;
      stopDragWatch?.();
      const watch = createLifetime();
      watch.listen(window, 'dragover', (event: DragEvent) => {
        sessionSeen = true;
        if (!(event.target instanceof Node && node.contains(event.target))) dragLeftPeek = true;
      }, true);
      watch.listen(window, 'drop', endDrag, true);
      watch.listen(window, 'pointermove', endDrag, true);
      stopDragWatch = watch.dispose;
    });
    life.listen(node, 'dragend', endDrag);
    // Switching to another app keeps a dialog the peek opened (and its
    // state); the dialog's close releases the peek.
    life.listen(window, 'blur', () => {
      if (!hasOpenSurfaceOwnedBy(node)) peek.closeNow();
    });
    // A menu or dialog the peek opened closing is a release too.
    life.add(onAirspaceChange(() => peek.release()));
    return () => {
      if (pointerInPeek) suppressRailUntilAway();
      stopDragWatch?.();
      life.dispose();
      peekEl = null;
      peekReturnFocus = null;
      pointerInPeek = false;
      dragFromPeek = false;
      dragLeftPeek = false;
    };
  }

  // Delegated, so it runs after the handlers of what is inside: a rename
  // field, search or menu that claimed the press first keeps it, and an
  // Escape anywhere else (the composer's Interrupt) never reaches here.
  function onBodyKeydown(event: KeyboardEvent): void {
    if (presentation !== 'peek' || event.key !== 'Escape' || event.defaultPrevented) return;
    event.preventDefault();
    const returnFocus = peekReturnFocus;
    peek.closeNow();
    if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
  }
</script>

<!--
  Collapsed renders a rail, not nothing. It is the one piece of chrome
  guaranteed to exist in every app state — no thread open, settings
  surface up, no pane open at all — so the way
  back is never conditional on what happens to be mounted next to it.
  A "show sidebar" button in the chat header would have been the closer
  parallel to how companion panes reopen, but ChatHeader renders only
  `{#if pane.thread}` and once per pane: it would vanish exactly when
  the user has no thread and needs the sidebar most, and triple itself
  in a three-pane layout.

  The branch lives in the template, not around the component, so the
  script's jump-hint subscription and the PR-dialog registration the
  palette owns both survive a collapse.
-->
{#snippet body()}
  <div class="flex items-center gap-1 px-3 pt-3 pb-2 compact:pt-[max(0.75rem,env(safe-area-inset-top))]">
    <SidebarSearch {registerFocusSearch} />
    {#if !compact}
      <SidebarToggleButton />
    {/if}
  </div>
  <!-- The thread list is the sidebar's one deep tree; a render throw in
       it reports and retries here instead of freezing the page. -->
  <RenderBoundary label="The thread list" testId="sidebar-render-error">
    <ProjectsSection {pane} />
  </RenderBoundary>
  <UsageFooter />
  <SystemStatsFooter />
  <ToolsRow />
  <SettingsFooter {onOpenSettings} />
{/snippet}

{#if presentation !== 'docked'}
  <aside
    class="relative w-9 shrink-0 border-r border-border-subtle bg-transparent flex flex-col h-full items-center pt-3"
    data-testid="sidebar-rail"
    onpointerover={onRailPointerOver}
    onpointerleave={onRailPointerLeave}
    {@attach railPanel}
  >
    <SidebarToggleButton />
  </aside>
{/if}
{#if presentation !== 'rail'}
  <!-- Docked, in the shell's row. As a peek, over the rail and the panes
       from the shell's left edge, so there is no gap to cross: above a
       promoted pane (z-30, PaneHost) and below the Settings and Workflows
       surfaces (z-40) it can open; while a drag from it is in flight, above
       the pane strip's drag shield (z-50, PaneHost), so a row dropped
       inside the peek lands inside it. A drag that left it hides it with
       visibility, so nothing inside, a row control that sets its own
       pointer-events included, takes the drop meant for what is under it. -->
  <!-- svelte-ignore a11y_no_noninteractive_element_interactions (Escape bubbling out of the peek's controls) -->
  <aside
    class={presentation === 'docked'
      ? 'compact-screen compact-screen-list relative shrink-0 border-r border-border-subtle bg-transparent flex flex-col h-full compact:border-r-0'
      : [
        'absolute inset-y-0 left-0 flex flex-col border-r border-border-subtle bg-surface-0 shadow-menu',
        dragFromPeek ? 'z-[55]' : 'z-[35]',
        dragLeftPeek ? 'invisible pointer-events-none opacity-0' : '',
      ].join(' ')}
    style={presentation === 'peek'
      ? `width: ${getSidebarPeekWidth()}px`
      : compact ? undefined : `width: ${getSidebarShownWidth()}px`}
    inert={listInert}
    data-testid={presentation === 'peek' ? 'sidebar-peek' : 'sidebar'}
    data-transport-tap-hold
    onkeydown={onBodyKeydown}
    use:trackSidebarJumpRows
    {@attach sidebarBody}
    {@attach presentation === 'peek' && peekPanel}
  >
    {@render body()}
    <!--
      The divider is mounted only while docked. A grabbable edge on a
      36px rail would be a second, ambiguous way to expand — it would
      have to either fight the collapsed flag or leave the store saying
      "collapsed" at 250px. mod+b and the rail button are the only two
      ways out, and both restore the stored width exactly. The peek has
      none either: it is a glance, not a layout.
    -->
    {#if presentation === 'docked' && !compact}
      <SidebarResizer
        width={getSidebarShownWidth()}
        onResizeLive={setSidebarShownWidthLive}
        onResizeEnd={persistSidebarWidth}
        pane={pane ?? undefined}
      />
    {/if}
  </aside>
{/if}
