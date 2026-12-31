<script lang="ts">
  // Sidebar layout shell. Composes the sub-sections; any domain logic
  // (filtering, project creation, settings launch) lives in the children.
  // Keep this file a layout-only file — if you're tempted to add a
  // handler here, it probably belongs in the relevant child.

  import { flushSync, onDestroy, onMount, tick, untrack } from 'svelte';
  import Search from '@lucide/svelte/icons/search';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { subscribeJumpHints, trackSidebarJumpRows } from '../../stores/keyboardModifiers.svelte';
  import {
    closeSidebarPeek,
    getSidebarPeek,
    getSidebarPeekWidth,
    getSidebarShownWidth,
    isSamePeek,
    isSidebarPeekHeld,
    keepSidebarPeek,
    openSidebarPeek,
    persistSidebarWidth,
    pruneSidebarTransientState,
    registerSidebarRailNavigator,
    setSidebarShownWidthLive,
    sidebarPresentation,
    type SidebarPeekState,
    type SidebarPeekTarget,
  } from '../../stores/sidebarLayout.svelte';
  import {
    clearSidebarCursor,
    clearSidebarCursorScope,
    getSidebarCursorThreadId,
    isSidebarCursorActivatable,
    landSidebarCursorInScope,
    stepSidebarCursor,
    stepSidebarCursorInScope,
  } from '../../stores/sidebarCursor.svelte';
  import { getVisibleSidebarThreadIds } from '../../stores/sidebarThreadOrder';
  import { openThreadFromNavigation } from '../../stores/panes.svelte';
  import { getThreadById } from '../../stores/threads.svelte';
  import type { Thread } from '../../types/models';
  import { airspaceSurfaces, onAirspaceChange, registerAirspaceSurface } from '../../utils/paneAirspace.svelte';
  import { hasOpenSurfaceOwnedBy } from '../../utils/popoverOwnership';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { isLocalEnter } from '../../utils/localEnter';
  import { createLifetime } from '../../utils/lifetime';
  import { createSurfaceEnter } from '../../utils/sidebarAnimate.svelte';
  import { anyAssistantsOn } from '../../stores/assistants.svelte';
  import { chordHintSuffix } from '../../stores/keybindings.svelte';
  import { getThreadFilterQuery } from '../../stores/threadFilter.svelte';
  import { createSidebarPeekIntent } from './sidebarPeek';
  import { getCompactScreen, isCompactLayout } from '../../stores/layoutMode.svelte';
  import { sidebarSearchQuery } from './sidebarListing';
  import { createSidebarModel, threadShownIn } from './sidebarModel.svelte';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import SidebarRail from './SidebarRail.svelte';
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
  let peek = $derived(getSidebarPeek());
  // A peek at one project or at the assistants, not the whole sidebar.
  let scopedPeek = $derived(peek !== null && peek.kind !== 'all');

  // Every presentation lists from this one model. The rail and a scoped peek
  // have no search field, so the search does not filter what they show.
  const model = createSidebarModel(() => (presentation === 'rail' || scopedPeek ? '' : sidebarSearchQuery()));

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
  // A scoped peek lists a part of the sidebar, so whatever replaces it (the
  // sidebar docking as the window widens, say) would unmount a dialog opened
  // in it: it stays as it is until the dialog closes.
  // Before the DOM updates, so the body is never torn down in between.
  let bodyEl: HTMLElement | null = null;
  // The peek the DOM shows, which the store may have left behind.
  let shownPeek: SidebarPeekState = null;
  let peekKept = false;
  $effect.pre(() => {
    const nextPresentation = sidebarPresentation();
    const nextPeek = getSidebarPeek();
    if (bodyEl === null || !hasOpenSurfaceOwnedBy(bodyEl)) return;
    if (shownPeek !== null && shownPeek.kind !== 'all') {
      if (!isSamePeek(nextPeek, shownPeek)) {
        peekKept = true;
        keepSidebarPeek(shownPeek);
      }
    } else if (nextPresentation === 'rail') openSidebarPeek();
  });
  $effect(() => {
    shownPeek = peek;
  });

  // Once the closed dialog has left the DOM, which its release can precede.
  async function releaseKeptPeek(): Promise<void> {
    await tick();
    if (bodyEl !== null && hasOpenSurfaceOwnedBy(bodyEl)) return;
    peekKept = false;
    keepSidebarPeek(null);
  }
  onDestroy(() => keepSidebarPeek(null));

  function sidebarBody(node: HTMLElement): () => void {
    bodyEl = node;
    return () => {
      bodyEl = null;
      searchOpen = false;
    };
  }

  // ─── Search ────────────────────────────────────────────────────────────
  // On desktop the field shows while it is being used and for as long as it
  // filters the list, so a filter is never hidden. Compact always shows it.
  let searchOpen = $state(false);
  let searchShown = $derived(compact || searchOpen || getThreadFilterQuery() !== '');
  let searchField = $state.raw<SidebarSearch>();
  // Where focus was before the search took it: Escape goes back there.
  let searchReturnFocus: HTMLElement | null = null;

  async function focusSearch(): Promise<void> {
    peekIntent.cancelHover();
    if (!searchOpen) searchReturnFocus = focusOutside(null);
    const beforePeek = focusOutside(peekEl);
    if (beforePeek) peekReturnFocus = beforePeek;
    searchOpen = true;
    await tick();
    searchField?.focus();
  }
  onMount(() => registerFocusSearch?.(() => void focusSearch()));

  // A search asked for while a peek is kept for its dialog has no field to
  // focus until the dialog is gone: the field takes the focus as it comes.
  function searchRow(): () => void {
    if (untrack(() => searchOpen)) void tick().then(() => searchField?.focus());
    return () => {
      searchReturnFocus = null;
    };
  }

  function searchFromRail(): void {
    peekIntent.cancelHover();
    openSidebarPeek();
    void focusSearch();
  }

  /** The focused element, when it is a real one outside `node`. */
  function focusOutside(node: HTMLElement | null): HTMLElement | null {
    const el = document.activeElement;
    return el instanceof HTMLElement && el !== document.body && !node?.contains(el) ? el : null;
  }

  // ─── Peek ──────────────────────────────────────────────────────────────
  // While the rail shows, its Search (or the search command) lays the whole
  // sidebar over the panes, and hovering or clicking a tile lays its own
  // project or the assistants beside the rail.
  //
  // A hover-opened scoped peek or full peek stays while the pointer is inside
  // it (or resting on the tile that opened it), while a field in it is being
  // typed in or keyboard focus is inside it, while a menu, popover or dialog
  // it opened is up (it would unmount its opener), and while a drag from it is
  // in flight (sidebarPeek.ts owns the dwell and leave-grace timers). A
  // click-opened (or click-promoted) scoped peek stays pinned until dismissed:
  // a press outside it, its tile again, Escape, opening a thread, window blur,
  // or its entry going. A drag that leaves it hides it without unmounting the
  // row being dragged and the drag's end closes it.
  let railEl: HTMLElement | null = null;
  let peekEl: HTMLElement | null = null;
  let pointerInPeek = false;
  let hoveredTarget: SidebarPeekTarget | null = null;
  let peekOpenedBy: 'hover' | 'click' | null = null;
  let dragFromPeek = $state(false);
  let dragLeftPeek = $state(false);
  // Where focus was before the peek: an Escape out of it goes back there
  // (search opened it and took focus, or a row button took it).
  let peekReturnFocus: HTMLElement | null = null;
  // Where a scoped peek sits, level with the tile that opened it.
  let peekPlacement = $state('');
  const PEEK_EDGE_GAP_PX = 8;
  const ASSISTANTS_TARGET: SidebarPeekTarget = { kind: 'assistants' };

  function isEditableTarget(target: EventTarget | null): boolean {
    return target instanceof HTMLElement && (target.isContentEditable || target.matches('input, textarea, select'));
  }

  function isEditingIn(node: HTMLElement): boolean {
    const el = document.activeElement;
    return el instanceof HTMLElement && node.contains(el) && isEditableTarget(el);
  }

  /** Inline rename or text field inside `node`, excluding the sidebar search input. */
  function isRenameEditingIn(node: HTMLElement): boolean {
    const el = document.activeElement;
    if (!(el instanceof HTMLElement) || !node.contains(el)) return false;
    if (el instanceof HTMLInputElement && el.type === 'search') return false;
    return isEditableTarget(el);
  }

  function scopedHoverBlocked(): boolean {
    return peek?.kind === 'all'
      || (scopedPeek && peekOpenedBy === 'click')
      || peekKept
      || isSidebarPeekHeld()
      || dragFromPeek
      || (peekEl !== null && (hasOpenSurfaceOwnedBy(peekEl) || isEditingIn(peekEl)));
  }

  interface RailTileRef {
    target: SidebarPeekTarget;
    el: HTMLElement;
    threads: readonly Thread[];
  }

  function orderedRailTiles(): RailTileRef[] {
    if (!railEl) return [];
    const out: RailTileRef[] = [];
    for (const el of railEl.querySelectorAll<HTMLElement>('[data-rail-key]')) {
      const key = el.dataset.railKey;
      if (!key) continue;
      if (key === 'assistants') {
        out.push({ target: ASSISTANTS_TARGET, el, threads: model.assistants });
      } else {
        out.push({ target: { kind: 'project', rowKey: key }, el, threads: model.threadsByProject.get(key) ?? [] });
      }
    }
    return out;
  }

  function tileMayHaveRows(tile: RailTileRef): boolean {
    return tile.threads.some((thread) => !thread.forkPreparing);
  }

  function railNavigationBlocked(): boolean {
    // Global modal/overlay suppression lives on the commands' `!anyModalOpen && !overlayOpen`
    // gate so a command picked from the Command Palette still runs during the
    // palette Modal's outro; local ownership and rename guards remain here.
    return peekKept
      || isSidebarPeekHeld()
      || dragFromPeek
      || (railEl !== null && hasOpenSurfaceOwnedBy(railEl))
      || (peekEl !== null && (hasOpenSurfaceOwnedBy(peekEl) || isRenameEditingIn(peekEl)));
  }

  function scrollCursorRowIntoView(root: ParentNode | null): void {
    const id = getSidebarCursorThreadId();
    if (!id || !root) return;
    for (const el of root.querySelectorAll<HTMLElement>('[data-sidebar-thread-id]')) {
      if (el.dataset.sidebarThreadId === id) {
        el.scrollIntoView({ block: 'nearest' });
        return;
      }
    }
  }

  function stepTile(delta: -1 | 1): void {
    if (presentation === 'docked' || compact || peek?.kind === 'all' || railNavigationBlocked()) return;
    const tiles = orderedRailTiles();
    if (tiles.length === 0) return;
    let nextIndex: number;
    if (scopedPeek && peek !== null) {
      const currentIndex = tiles.findIndex((tile) => isSamePeek(peek, tile.target));
      nextIndex = currentIndex === -1
        ? (delta > 0 ? 0 : tiles.length - 1)
        : (currentIndex + delta + tiles.length) % tiles.length;
    } else {
      const activeIndex = tiles.findIndex((tile) => threadShownIn(pane, tile.threads) !== null);
      nextIndex = activeIndex !== -1 ? activeIndex : (delta > 0 ? 0 : tiles.length - 1);
    }
    const next = tiles[nextIndex];
    // Preserve what had focus before the first keyboard step across repeated Alt+J/K presses.
    const returnFocus = scopedPeek && peekOpenedBy !== 'hover'
      ? peekReturnFocus
      : (focusOutside(peekEl) ?? next.el);
    peekIntent.cancelHover();
    void openPeekBeside(next.target, next.el, { focus: true, by: 'click', returnFocus });
  }

  function jumpTile(index: number): void {
    if (presentation === 'docked' || compact || peek?.kind === 'all' || railNavigationBlocked()) return;
    const tiles = orderedRailTiles();
    const match = index === 0
      ? tiles.find((tile) => tile.target.kind === 'assistants')
      : tiles.filter((tile) => tile.target.kind === 'project')[index - 1];
    if (!match) return;
    if (scopedPeek && isSamePeek(peek, match.target)) {
      if (peekOpenedBy === 'hover') {
        const outside = focusOutside(peekEl);
        if (outside) peekReturnFocus = outside;
        clearSidebarCursorScope();
        peekOpenedBy = 'click';
        if (peekEl) {
          peekEl.focus({ preventScroll: true });
        } else {
          void tick().then(() => {
            if (peekOpenedBy === 'click' && isSamePeek(peek, match.target)) {
              peekEl?.focus({ preventScroll: true });
            }
          });
        }
        return;
      }
      const returnFocus = peekReturnFocus;
      peekIntent.closeNow();
      flushSync();
      if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
      return;
    }
    const returnFocus = scopedPeek && peekOpenedBy !== 'hover'
      ? peekReturnFocus
      : (focusOutside(peekEl) ?? match.el);
    peekIntent.cancelHover();
    void openPeekBeside(match.target, match.el, { focus: true, by: 'click', returnFocus });
  }

  let cursorStepSeq = 0;

  async function stepCursor(delta: -1 | 1, fallbackThreadId: string | null): Promise<void> {
    if (railNavigationBlocked()) return;
    if (presentation === 'docked' || peek?.kind === 'all') {
      const root = peekEl ?? bodyEl ?? document;
      stepSidebarCursor(delta, fallbackThreadId, root);
      scrollCursorRowIntoView(root);
      return;
    }
    const seq = ++cursorStepSeq;
    const tiles = orderedRailTiles();
    if (tiles.length === 0) return;

    const startedFromRail = !scopedPeek || peek === null || peekEl === null;
    const originPeek = startedFromRail ? null : peek;
    let returnFocus = startedFromRail ? focusOutside(peekEl) : peekReturnFocus;

    // Scoped peek already open: promote hover peek if needed, then step in place.
    if (!startedFromRail && peek !== null && peekEl !== null) {
      if (peekOpenedBy === 'hover') {
        const outside = focusOutside(peekEl);
        if (outside) {
          peekReturnFocus = outside;
          returnFocus = outside;
        }
        peekOpenedBy = 'click';
        peekEl.focus({ preventScroll: true });
      }
      if (stepSidebarCursorInScope(delta, fallbackThreadId, peekEl, peek) === 'moved') {
        scrollCursorRowIntoView(peekEl);
        return;
      }
    }

    // Build one bounded candidate traversal for both initial rail landing and
    // crossing past an edge / folded-only project with zero rendered rows.
    const candidates: RailTileRef[] = [];
    let initialActiveTile: RailTileRef | null = null;
    if (startedFromRail) {
      const activeIdx = fallbackThreadId
        ? tiles.findIndex((tile) => tile.threads.some((t) => t.id === fallbackThreadId && !t.forkPreparing))
        : -1;
      const start = activeIdx !== -1 ? activeIdx : (delta > 0 ? 0 : tiles.length - 1);
      if (activeIdx !== -1) initialActiveTile = tiles[activeIdx];
      for (let step = 0; step < tiles.length; step++) {
        const cand = tiles[((start + delta * step) % tiles.length + tiles.length) % tiles.length];
        if (tileMayHaveRows(cand)) candidates.push(cand);
      }
    } else {
      const currentIndex = tiles.findIndex((tile) => isSamePeek(originPeek, tile.target));
      const start = currentIndex === -1 ? (delta > 0 ? -1 : tiles.length) : currentIndex;
      for (let step = 1; step <= tiles.length; step++) {
        const cand = tiles[((start + delta * step) % tiles.length + tiles.length) % tiles.length];
        if (tileMayHaveRows(cand)) candidates.push(cand);
      }
    }

    for (const cand of candidates) {
      if (seq !== cursorStepSeq) return;
      if (peekEl !== null && isSamePeek(peek, cand.target)) {
        const ids = getVisibleSidebarThreadIds(peekEl);
        if (ids.length > 0) {
          landSidebarCursorInScope(ids[delta > 0 ? 0 : ids.length - 1], cand.target);
          scrollCursorRowIntoView(peekEl);
          return;
        }
        continue;
      }
      peekIntent.cancelHover();
      const opened = await openPeekBeside(cand.target, cand.el, {
        focus: true,
        by: 'click',
        returnFocus: returnFocus ?? cand.el,
        keepCursorScope: true,
      });
      if (!opened || seq !== cursorStepSeq || peekEl === null) return;
      const ids = getVisibleSidebarThreadIds(peekEl);
      if (ids.length === 0) continue;
      if (startedFromRail && cand === initialActiveTile && fallbackThreadId) {
        stepSidebarCursorInScope(delta, fallbackThreadId, peekEl, cand.target);
      } else {
        landSidebarCursorInScope(ids[delta > 0 ? 0 : ids.length - 1], cand.target);
      }
      scrollCursorRowIntoView(peekEl);
      return;
    }

    // Every candidate rendered zero cursor rows (all empty or folded-only).
    clearSidebarCursorScope();
    if (startedFromRail && peek !== null) {
      closeSidebarPeek();
      flushSync();
      if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
    }
  }

  onMount(() => registerSidebarRailNavigator({
    stepTile,
    jumpTile,
    stepCursor: (delta, fallbackThreadId) => void stepCursor(delta, fallbackThreadId),
  }));

  const peekIntent = createSidebarPeekIntent<SidebarPeekTarget>({
    open: (target, tile) => {
      if (scopedHoverBlocked()) return;
      void openPeekBeside(target, tile, { focus: false, by: 'hover' });
    },
    close: closeSidebarPeek,
    isScopedOpen: () => scopedPeek,
    isShowing: (target) => isSamePeek(peek, target),
    held: () =>
      (scopedPeek && peekOpenedBy === 'click')
      || isSidebarPeekHeld()
      || pointerInPeek
      || (scopedPeek && hoveredTarget !== null && isSamePeek(peek, hoveredTarget))
      || dragFromPeek
      || (peekEl !== null && (focusHoldsPeek(peekEl) || hasOpenSurfaceOwnedBy(peekEl))),
  });
  onDestroy(peekIntent.dispose);

  $effect(() => {
    if (!isSidebarPeekHeld() && peekEl !== null) peekIntent.release();
  });

  // The project was removed, archived or filtered away, or every computer
  // turned its assistants off.
  let peekTargetGone = $derived(
    peek?.kind === 'project' ? !model.entries.some((entry) => entry.rowKey === peek.rowKey)
      : peek?.kind === 'assistants' && !anyAssistantsOn(),
  );
  $effect(() => {
    if (peekTargetGone) closeSidebarPeek();
  });

  // Centered on the tile's first header row in the upper half of the rail and
  // stood on the tile's bottom in the lower half, never past the middle of a
  // window made shorter since, so a list that grows has at least half the
  // height to do it in and nothing has to measure it.
  function placeBeside(tile: HTMLElement): string {
    const rail = tile.closest('aside')!.getBoundingClientRect();
    const box = tile.getBoundingClientRect();
    const above = box.top - rail.top;
    const below = rail.bottom - box.bottom;
    const band = 'var(--ao-mac-titlebar-h)';
    if (above <= below) {
      const center = Math.round(above + box.height / 2);
      const offset = `clamp(${PEEK_EDGE_GAP_PX}px, calc(${center}px - 1.25rem - 1px), (100% - ${band}) / 2)`;
      return `top:calc(${band} + ${offset});max-height:calc(100% - ${band} - ${offset} - ${PEEK_EDGE_GAP_PX}px)`;
    }
    const offset = `min(${Math.max(PEEK_EDGE_GAP_PX, Math.round(below))}px,(100% - ${band}) / 2)`;
    return `bottom:${offset};max-height:calc(100% - ${band} - ${offset} - ${PEEK_EDGE_GAP_PX}px)`;
  }

  async function openPeekBeside(
    target: SidebarPeekTarget,
    tile: HTMLElement,
    opts: { focus?: boolean; by?: 'hover' | 'click'; returnFocus?: HTMLElement | null; keepCursorScope?: boolean } = {},
  ): Promise<boolean> {
    if (!tile.isConnected || tile.closest('aside') === null) return false;
    const { focus = true, by = 'click', returnFocus, keepCursorScope = false } = opts;
    if (!keepCursorScope) clearSidebarCursorScope();
    if (by !== 'hover') tile.scrollIntoView({ block: 'nearest' });
    peekPlacement = placeBeside(tile);
    peekOpenedBy = by;
    if (returnFocus !== undefined) peekReturnFocus = returnFocus;
    openSidebarPeek(target);
    await tick();
    if (peekEl === null || !isSamePeek(peek, target)) return false;
    if (returnFocus === undefined) peekReturnFocus = tile;
    // Into the peek on click/keyboard, so Tab and Escape are its own from the
    // start; hover leaves focus wherever the user is working.
    if (focus) peekEl.focus({ preventScroll: true });
    return true;
  }

  function togglePeekBeside(target: SidebarPeekTarget, tile: HTMLElement): void {
    peekIntent.cancelHover();
    if (isSamePeek(peek, target)) {
      if (peekOpenedBy === 'hover') {
        // Clicking a card hover just opened promotes and focuses it instead of
        // blinking it closed in the user's face; a second click closes it.
        clearSidebarCursorScope();
        peekOpenedBy = 'click';
        peekReturnFocus = tile;
        peekEl?.focus({ preventScroll: true });
        return;
      }
      peekIntent.closeNow();
    } else {
      void openPeekBeside(target, tile, { focus: true, by: 'click' });
    }
  }

  function hoverPeekTile(event: PointerEvent, target: SidebarPeekTarget, tile: HTMLElement): void {
    if (event.pointerType !== 'mouse' || event.buttons !== 0 || scopedHoverBlocked()) return;
    hoveredTarget = target;
    peekIntent.tileHover(event, target, tile);
  }

  function leavePeekTile(event: PointerEvent): void {
    if (event.pointerType !== 'mouse') return;
    hoveredTarget = null;
    peekIntent.tileLeave(event);
  }

  const enter = createSurfaceEnter('left');
  const enterSearch = createSurfaceEnter('above');

  // Each peek covers the panes anew: it enters, and a native browser view
  // under it is judged again where it now sits. A layer in the airspace
  // registry, not an overlay: it hides a view it covers without counting as
  // an open overlay that disables commands. Its rect is its layout box, not
  // where the entrance has it for the moment.
  let enterBody = $derived.by(() => {
    if (peek === null) return compact ? undefined : enter;
    return (node: HTMLElement): (() => void) => {
      const life = createLifetime();
      life.add(registerAirspaceSurface(node, {
        overlay: false,
        rect: () => {
          const shell = node.offsetParent?.getBoundingClientRect();
          if (!shell) return null;
          const left = shell.left + node.offsetLeft;
          const top = shell.top + node.offsetTop;
          return { left, top, right: left + node.offsetWidth, bottom: top + node.offsetHeight };
        },
      }));
      const release = enter(node);
      if (release) life.add(release);
      return life.dispose;
    };
  });

  // A mouse click focuses a button in Chromium (not in WebKit), and that
  // focus must not keep the peek up once the pointer has gone: only a field
  // being typed in, or keyboard navigation (`:focus-visible`), holds it.
  function focusHoldsPeek(node: HTMLElement): boolean {
    const el = document.activeElement;
    if (!(el instanceof HTMLElement) || !node.contains(el)) return false;
    return el.isContentEditable || el.matches('input, textarea, select, :focus-visible');
  }

  function peekPanel(node: HTMLElement): () => void {
    peekEl = node;
    peekReturnFocus ??= focusOutside(node);
    const life = createLifetime();
    let stopDragWatch: (() => void) | null = null;
    life.listen(node, 'pointerenter', (event: PointerEvent) => {
      if (event.pointerType !== 'mouse') return;
      pointerInPeek = true;
      peekIntent.panelEnter();
    });
    life.listen(node, 'pointerleave', (event: PointerEvent) => {
      if (event.pointerType !== 'mouse') return;
      pointerInPeek = false;
      peekIntent.release();
    });
    life.listen(node, 'focusout', (event: FocusEvent) => {
      if (!(event.relatedTarget instanceof Node && node.contains(event.relatedTarget))) peekIntent.release();
    });
    // WebKit removes a focused field (a rename committed) without a
    // focusout, so a field gone from under the focus can leave the peek
    // up with nothing holding it: a press anywhere else asks again.
    //
    // A press outside dismisses a scoped peek, except on a tile, which
    // closes or moves it itself, and while a menu or dialog it opened is up:
    // that press is the menu's to dismiss or lands in it.
    life.listen(window, 'pointerdown', (event: PointerEvent) => {
      if (event.target instanceof Node && node.contains(event.target)) return;
      if (!scopedPeek) {
        peekIntent.release();
        return;
      }
      if (event.target instanceof Element && event.target.closest('[data-sidebar-peek-tile]')) return;
      if (!hasOpenSurfaceOwnedBy(node)) peekIntent.closeNow();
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
        peekIntent.closeNow();
        return;
      }
      if (event.type === 'drop' && event.target instanceof Node && node.contains(event.target)) {
        pointerInPeek = true;
        stopDragWatch = life.listen(window, 'pointermove', (move: PointerEvent) => {
          stopDragWatch?.();
          stopDragWatch = null;
          if (move.target instanceof Node && node.contains(move.target)) return;
          pointerInPeek = false;
          peekIntent.release();
        }, true);
        return;
      }
      peekIntent.release();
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
      if (!hasOpenSurfaceOwnedBy(node)) peekIntent.closeNow();
    });
    // A menu or dialog the peek opened closing is a release too; opening one
    // drops any scoped cursor so Mod+Enter cannot fire behind the surface.
    life.add(onAirspaceChange(() => {
      if (hasOpenSurfaceOwnedBy(node)) {
        clearSidebarCursorScope();
      } else {
        // Child `use:airspaceSurface` can fire before parent `portalToBodyAnchored`
        // moves the surface onto <body>; recheck once the mount flush finishes.
        queueMicrotask(() => {
          if (peekEl === node && hasOpenSurfaceOwnedBy(node)) clearSidebarCursorScope();
        });
      }
      if (peekKept) void releaseKeptPeek();
      peekIntent.release();
    }));
    return () => {
      stopDragWatch?.();
      life.dispose();
      clearSidebarCursorScope();
      peekEl = null;
      peekReturnFocus = null;
      pointerInPeek = false;
      peekOpenedBy = null;
      dragFromPeek = false;
      dragLeftPeek = false;
    };
  }

  // Delegated, so it runs after the handlers of what is inside: a rename
  // field, search or menu that claimed the press first keeps it, and an
  // Escape anywhere else (the composer's Interrupt) never reaches here.
  function onBodyKeydown(event: KeyboardEvent): void {
    if (event.key === 'Escape') {
      // An Escape that ends an IME composition belongs to the composition, and
      // stops here: on the window it is the thread's Interrupt.
      if (isImeComposingEvent(event)) {
        event.stopPropagation();
        return;
      }
      if (event.defaultPrevented) return;
      let returnFocus: HTMLElement | null;
      if (presentation === 'peek') {
        returnFocus = peekReturnFocus;
        peekIntent.closeNow();
      } else if (!compact && event.target instanceof HTMLInputElement && event.target.type === 'search') {
        returnFocus = searchReturnFocus;
        event.target.blur();
      } else {
        return;
      }
      event.preventDefault();
      // The full peek leaves the rail inert, where nothing takes focus, until
      // the DOM has it closed.
      flushSync();
      if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
      return;
    }

    if (!scopedPeek || peekEl === null || peek === null) return;
    if (
      event.defaultPrevented
      || isImeComposingEvent(event)
      || isEditableTarget(event.target)
      || airspaceSurfaces().length > 0
      || hasOpenSurfaceOwnedBy(peekEl)
    ) {
      return;
    }

    if (
      (event.key === 'ArrowDown' || event.key === 'ArrowUp')
      && !event.altKey && !event.ctrlKey && !event.metaKey && !event.shiftKey
    ) {
      event.preventDefault();
      const delta = event.key === 'ArrowDown' ? 1 : -1;
      if (event.target instanceof Element) {
        const row = event.target.closest<HTMLElement>('[data-sidebar-thread-id]');
        const rowId = row?.dataset.sidebarThreadId;
        if (rowId) {
          landSidebarCursorInScope(rowId, peek);
          peekEl.focus({ preventScroll: true });
        }
      }
      void stepCursor(delta, pane?.threadId ?? null);
      return;
    }

    if (isLocalEnter(event) && !event.shiftKey && event.target === peekEl) {
      if (!isSidebarCursorActivatable(peekEl)) return;
      const id = getSidebarCursorThreadId();
      if (!id) return;
      const thread = getThreadById(id);
      if (!thread) return;
      event.preventDefault();
      clearSidebarCursor();
      void openThreadFromNavigation(thread, pane);
    }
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
{#snippet fullBody()}
  {#if !compact}
    <div class="sidebar-toolbar flex items-center gap-1 px-2.5 pt-3 pb-1">
      <SidebarToggleButton />
      <IconButton
        label={`Search${chordHintSuffix('sidebar.focus-search')}`}
        size="sm"
        ariaExpanded={searchShown}
        testId="sidebar-search-button"
        onClick={() => void focusSearch()}
      >
        <Icon icon={Search} size={14} strokeWidth={2} />
      </IconButton>
    </div>
  {/if}
  {#if searchShown}
    <div
      class="flex px-3 pb-2 compact:pt-[max(0.75rem,env(safe-area-inset-top))]"
      {@attach !compact && enterSearch}
      {@attach searchRow}
    >
      <SidebarSearch bind:this={searchField} onFocusWithin={(within) => { searchOpen = within; }} />
    </div>
  {/if}
  <!-- The thread list is the sidebar's one deep tree; a render throw in
       it reports and retries here instead of freezing the page. -->
  <RenderBoundary label="The thread list" testId="sidebar-render-error">
    <ProjectsSection {model} {pane} />
  </RenderBoundary>
  <UsageFooter />
  <SystemStatsFooter />
  <ToolsRow />
  <SettingsFooter {onOpenSettings} />
{/snippet}

{#snippet scopedBody()}
  <RenderBoundary label="The thread list" testId="sidebar-render-error">
    <ProjectsSection
      {model}
      {pane}
      onlyRowKey={peek?.kind === 'project' ? peek.rowKey : null}
      onlyAssistants={peek?.kind === 'assistants'}
    />
  </RenderBoundary>
{/snippet}

<SidebarRail
  {model}
  {pane}
  shown={presentation !== 'docked'}
  covered={peek?.kind === 'all' && !dragLeftPeek}
  {peek}
  onTogglePeek={togglePeekBeside}
  onOpenPeek={(target, tile) => {
    peekIntent.cancelHover();
    void openPeekBeside(target, tile, { focus: true, by: 'click' });
  }}
  onHoverPeek={hoverPeekTile}
  onLeavePeek={leavePeekTile}
  onCancelHover={() => {
    hoveredTarget = null;
    peekIntent.cancelHover();
  }}
  onRailMount={(el) => { railEl = el; }}
  onSearch={searchFromRail}
  {onOpenSettings}
/>
{#if presentation !== 'rail'}
  <!-- Docked, in the shell's row. As the full peek, over the rail and the
       panes from the shell's left edge; as a scoped one, a card beside the
       rail as tall as what it holds. Both are laid above a
       promoted pane (z-30, PaneHost) and below the Settings and Workflows
       surfaces (z-40) it can open; while a drag from it is in flight, above
       the pane strip's drag shield (z-50, PaneHost), so a row dropped
       inside the peek lands inside it. A drag that left it hides it with
       visibility, so nothing inside, a row control that sets its own
       pointer-events included, takes the drop meant for what is under it. -->
  <!-- svelte-ignore a11y_no_noninteractive_element_interactions (Escape bubbling out of the peek's controls) -->
  <!-- svelte-ignore a11y_no_noninteractive_tabindex (a scoped peek takes focus as it opens) -->
  <aside
    class={presentation === 'docked'
      ? 'compact-screen compact-screen-list relative shrink-0 border-r border-border-subtle bg-transparent flex flex-col h-full compact:border-r-0'
      : [
        'absolute flex flex-col bg-surface-1 shadow-menu focus:outline-none',
        scopedPeek
          ? 'sidebar-scoped-peek left-14 max-w-[calc(100%-4rem)] overflow-hidden rounded-[var(--radius-card)] border border-border'
          : 'inset-y-0 left-0 border-r border-border-subtle',
        dragFromPeek ? 'z-[55]' : 'z-[35]',
        dragLeftPeek ? 'invisible pointer-events-none opacity-0' : '',
      ].join(' ')}
    style={presentation === 'peek'
      ? `width: ${getSidebarPeekWidth()}px;${scopedPeek ? peekPlacement : ''}`
      : compact ? undefined : `width: ${getSidebarShownWidth()}px`}
    inert={listInert}
    tabindex={scopedPeek ? -1 : undefined}
    data-testid={presentation === 'peek' ? 'sidebar-peek' : 'sidebar'}
    data-transport-tap-hold
    onkeydown={onBodyKeydown}
    use:trackSidebarJumpRows
    {@attach sidebarBody}
    {@attach presentation === 'peek' && peekPanel}
    {@attach enterBody}
  >
    {@render (scopedPeek ? scopedBody : fullBody)()}
    <!--
      The divider is mounted only while docked. A grabbable edge on a
      rail would be a second, ambiguous way to expand — it would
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
