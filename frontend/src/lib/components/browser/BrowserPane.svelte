<script lang="ts">
  import type { PanelContext } from '../../stores/panelContext.svelte';
  import {
    attachBrowserCompanion,
    browserActionError,
    browserPaneAttachment,
    browserPaneMountId,
    browserShownPage,
    browserThreadState,
    canUseNativeBrowser,
    noteBrowserPaneError,
    noteBrowserFindCleanupError,
    browserFindCleanupError,
  } from '../../stores/browserCompanion.svelte';
  import { actInPane, openBrowserTabInPane, tabTakesAddress } from '../../stores/browserActions';
  import { browserAction, pageIdOf, revealPageFile as revealBrowserPageFile, type BrowserAction } from '../../stores/browserActionWire';
  import { addressFocusIntent, registerBrowserAddressBar, takeAddressFocus } from '../../stores/browserAddressFocus.svelte';
  import { focusBrowserPage } from '../../stores/browserPageFocus';
  import { untrack } from 'svelte';
  import PaneFindBar from '../panes/PaneFindBar.svelte';
  import { companionForSource } from '../../stores/companionPanes.svelte';
  import { closePaneFind, registerPaneFindProvider } from '../../stores/paneFind.svelte';
  import { createBrowserFind } from '../../stores/browserFind.svelte';
  import BrowserAddressBar from './BrowserAddressBar.svelte';
  import BrowserFilePicker from './BrowserFilePicker.svelte';
  import { togglePanePromotion } from '../../stores/panes.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { threadBackend } from '../../transport/entityIndex';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import BrowserTabStrip from './BrowserTabStrip.svelte';
  import Button from '../primitives/Button.svelte';
  import { createBrowserPaneGeometry } from './browserPaneGeometry.svelte';
  import { provideBrowserPaneThread } from './browserPaneThread';

  // The pane surface is an empty HOST RECT: the platform positions a real
  // native browser view over it (spec docs/specs/embedded-browser.md §7).
  // This component's job is the chrome around it and the geometry under it —
  // it forwards no input and paints no page pixels. The native view receives
  // real OS input when focused; overlays that must paint above it hide it
  // through the airspace registry.

  let { ctx }: { ctx: PanelContext } = $props();
  provideBrowserPaneThread(() => ctx.threadId);
  let surface: HTMLDivElement | undefined = $state(undefined);
  let attachment = $state<ReturnType<typeof attachBrowserCompanion> | null>(null);

  // The thread's admitted state (the header and the keyboard read the same
  // one) while this window may host the thread's browser: its tabs are the
  // home computer's, so a thread another computer claims too shows none.
  // Before the attach answers the strip shows them in the inert chrome.
  let mayHost = $derived(ctx.threadId ? canUseNativeBrowser(ctx.threadId) : false);
  let threadState = $derived(mayHost && ctx.threadId ? browserThreadState(ctx.threadId) : null);
  let actionError = $derived(ctx.threadId ? browserActionError(ctx.threadId) : '');
  let findCleanupError = $derived(ctx.threadId ? browserFindCleanupError(ctx.threadId) : '');
  let pages = $derived(threadState?.pages ?? []);
  let sessionName = $derived(threadState?.sessionName ?? '');
  let activePageId = $derived(threadState?.activePageId ?? '');
  let closedTabs = $derived(threadState?.closedTabs ?? 0);
  let activePage = $derived(browserShownPage(threadState));
  // The validated attachment the pane's actions are sent from and its
  // surfaces read through (browserPaneAttachment): null until the attach
  // answers and while this window may not host the thread's browser, and
  // the chrome is unavailable then.
  let pane = $derived(ctx.threadId ? browserPaneAttachment(ctx.threadId) : null);
  let attached = $derived(pane !== null);

  // The pane's mount, held only while this window may host the thread's
  // browser: losing that (the owner moving, or two computers claiming the
  // thread) releases it, which detaches the native view the mount
  // presents, and a verified owner again attaches afresh.
  $effect(() => {
    const threadId = ctx.threadId;
    if (!threadId || !mayHost) return;
    attachment = attachBrowserCompanion(threadId);
    return () => {
      attachment?.release();
      attachment = null;
    };
  });

  // Find in the page, through the engine's own find (stores/browserFind). It
  // belongs to this companion's layout pane, and exists only while the pane
  // has a mount to address and the shown page's engine has one: "bar" drives
  // the shared bar, "engine" opens the engine's own find UI.
  let browserPaneId = $derived(companionForSource(ctx.paneId, 'browser')?.paneId ?? null);
  let findMode = $derived(attached ? (threadState?.findMode ?? '') : '');
  $effect(() => {
    const paneId = browserPaneId;
    const threadId = ctx.threadId;
    const mode = findMode;
    if (!paneId || !threadId || (mode !== 'bar' && mode !== 'engine')) return;
    return untrack(() => {
      const find = createBrowserFind({
        threadId,
        paneId,
        mode,
        pageId: () => activePageId,
        mount: () => browserPaneMountId(threadId),
        closeBar: () => closePaneFind(paneId),
        onCleanupError: (message) => noteBrowserFindCleanupError(threadId, message),
      });
      const release = registerPaneFindProvider(paneId, find);
      return () => {
        release();
        find.dispose();
      };
    });
  });

  const geometry = createBrowserPaneGeometry({
    surface: () => surface,
    threadId: () => ctx.threadId,
    mount: () => (ctx.threadId ? browserPaneMountId(ctx.threadId) : null),
  });

  // The page lays out at the thread's viewport. By default that is this host
  // rect, so the page fills the pane at 1:1 and nothing needs saying. The
  // label appears when the size is not the pane's: the agent pinned one, or
  // the pane is below the viewport minimum, and then carries the size and,
  // when the host rect is smaller, the percentage it is shown at.
  let viewportWidth = $derived(threadState?.viewportWidth ?? 0);
  let viewportHeight = $derived(threadState?.viewportHeight ?? 0);
  let viewportPinned = $derived(threadState?.viewportSet === true);
  let viewScale = $derived(
    viewportWidth > 0 && viewportHeight > 0 && geometry.hostWidth > 0 && geometry.hostHeight > 0
      ? Math.min(1, geometry.hostWidth / viewportWidth, geometry.hostHeight / viewportHeight)
      : 1,
  );
  let sizeLabel = $derived(
    viewportWidth > 0 && viewportHeight > 0 && (viewportPinned || viewScale < 1)
      ? `${viewportWidth} × ${viewportHeight}` + (viewScale < 1 ? ` · ${Math.round(viewScale * 100)}%` : '')
      : '',
  );

  async function act(action: BrowserAction): Promise<void> {
    if (pane) await actInPane(pane, action);
  }

  // A suspended page (its session went idle, or the app restarted) has no
  // native view. Presenting it restores it: the pane asks once each time the
  // active page is found suspended, so a refusal stays in the banner until
  // the user acts on the page. A page that crashed (suspended, with its
  // error) waits for its Reload instead, so it is not loaded again unasked.
  let restoreAsked = '';
  $effect(() => {
    const page = attached ? activePage : null;
    const pageId = pageIdOf(page?.id);
    if (!page?.suspended || page.error || !pageId) {
      restoreAsked = '';
      return;
    }
    if (pageId === restoreAsked) return;
    restoreAsked = pageId;
    // Not a selection: the backend restores the tab only while it is the
    // active one, so this cannot undo a tab the user picked since.
    void act(browserAction.onTab('restore', pageId));
  });

  // A new tab the user opened takes the address bar's focus once it is ready
  // (stores/browserActions#openBrowserTab) and the pane's attach answered,
  // which makes the bar available; the store withdraws the intent when the
  // user does anything else first or another tab is shown.
  let addressBar: ReturnType<typeof BrowserAddressBar> | undefined = $state(undefined);
  function focusAddress(): void {
    addressBar?.focusAddress();
  }
  $effect(() => {
    const threadId = ctx.threadId;
    const page = activePage;
    if (!threadId || !attached || addressFocusIntent(threadId) === null) return;
    if (!untrack(() => takeAddressFocus(threadId, page))) return;
    // Effects run after the render effects of this flush, so the chrome
    // is no longer inert and the bar is enabled for the ready page.
    focusAddress();
  });

  // The focus-address command (mod+l) reaches the bar through the store.
  $effect(() => {
    const threadId = ctx.threadId;
    if (!threadId) return;
    return registerBrowserAddressBar(threadId, focusAddress);
  });

  function openNewTab(): void {
    if (pane) void openBrowserTabInPane(pane, { focusAddress: true });
  }

  /**
   * Leaves the address for the page. The host rect takes DOM focus first so
   * the address field blurs at once and a pane with no page shown still
   * holds focus; the engine then gives the active page the keyboard once it
   * is shown, unless the user focuses or presses anywhere outside the host
   * rect first.
   */
  function leaveAddress(): void {
    surface?.focus();
    const threadId = ctx.threadId;
    if (threadId && surface && activePageId) void focusBrowserPage(threadId, activePageId, surface);
  }

  function togglePromotion(): void {
    if (browserPaneId && !isCompactLayout()) togglePanePromotion(browserPaneId);
  }

  // The file picker. A chosen file opens in the active tab, or in a new tab
  // when no tab can take an address, through the companion's navigation, so
  // the backend's file authorization decides and its refusal is the banner.
  let pickingFile = $state(false);
  let pickerBackend = $derived(ctx.threadId ? (threadBackend(ctx.threadId) ?? HOME_BACKEND) : HOME_BACKEND);

  function openPickedFile(path: string): void {
    pickingFile = false;
    if (!pane) return;
    const page = activePage;
    const pageId = pageIdOf(page?.id);
    if (pageId && tabTakesAddress(page)) void act(browserAction.navigate(pageId, path));
    else void openBrowserTabInPane(pane, { address: path });
  }

  // What the host rect says while the active tab has no page to present.
  let crashed = $derived(activePage?.suspended === true && !!activePage.error && !activePage.restoring);
  let pendingNote = $derived(
    crashed
      ? `This page stopped: ${activePage?.error}`
      : activePage?.error && !activePage.suspended
      ? `This tab could not be opened: ${activePage.error}`
      : activePage?.creating
        ? 'Opening…'
        : activePage?.restoring
          ? 'Restoring…'
          : '',
  );

  async function revealPageFile(): Promise<void> {
    const from = pane;
    const pageId = pageIdOf(activePageId);
    if (!from || !pageId) return;
    noteBrowserPaneError(from, '');
    const answer = await revealBrowserPageFile(from, pageId);
    if (answer.kind === 'refused') noteBrowserPaneError(from, answer.error);
  }
</script>

<div class="flex h-full min-h-0 flex-col bg-surface-0" data-testid="browser-pane">
  <!-- Until the attach answers the pane has nothing to send from: its
       chrome takes no input, and dims if the wait is long enough to see. -->
  <div
    class="flex shrink-0 flex-col {attached ? '' : 'opacity-60 transition-opacity delay-150 duration-150'}"
    data-testid="browser-pane-chrome"
    inert={!attached}
    aria-busy={!attached}
  >
    <BrowserTabStrip {sessionName} {pages} {activePageId} {closedTabs} onAct={act} onNewTab={openNewTab} onEmptyDoubleClick={togglePromotion} />

    <BrowserAddressBar
      bind:this={addressBar}
      {activePage}
      {sizeLabel}
      promotePaneId={browserPaneId}
      onAct={act}
      onRevealPageFile={revealPageFile}
      onOpenFile={() => (pickingFile = true)}
      onLeave={leaveAddress}
    />
  </div>

  {#if pickingFile}
    <BrowserFilePicker
      workspace={ctx.workspace}
      rootPath={ctx.workspacePath ?? '~'}
      backend={pickerBackend}
      onChoose={openPickedFile}
      onClose={() => (pickingFile = false)}
    />
  {/if}

  {#if browserPaneId}
    <PaneFindBar paneId={browserPaneId} title={activePage?.title || 'Browser'} fallbackFocus={() => surface ?? null} />
  {/if}

  {#if actionError}
    <div class="shrink-0 border-b border-error/25 bg-error/10 px-3 py-1.5 text-[0.7rem] text-error" role="alert">{actionError}</div>
  {/if}
  {#if findCleanupError}
    <div class="shrink-0 border-b border-error/25 bg-error/10 px-3 py-1.5 text-[0.7rem] text-error" role="alert" data-testid="browser-find-cleanup-error">Find could not clear the page: {findCleanupError}</div>
  {/if}

  <!-- The host rect. The native browser view is positioned exactly over this
       element by the platform host; what renders HERE is only visible when
       no view is presented (no engine, or the page is hidden). It takes DOM
       focus only as a stand-in for the page, so it draws no focus ring. -->
  <div
    bind:this={surface}
    class="relative min-h-0 flex-1 overflow-hidden bg-surface-0 outline-none"
    data-testid="browser-pane-host-rect"
    aria-label="Browser page"
    tabindex="-1"
  >
    {#if attachment?.error}
      <div class="flex h-full items-center justify-center px-4 text-sm text-error">{attachment.error}</div>
    {:else if pendingNote}
      <div
        class="flex h-full flex-col items-center justify-center gap-3 px-4 text-sm {activePage?.error ? 'text-error' : 'text-fg-muted'}"
        data-testid="browser-pane-pending"
      ><span data-testid="browser-pane-pending-note">{pendingNote}</span>{#if crashed && activePage}<Button
            variant="secondary"
            size="sm"
            testId="browser-pane-crash-reload"
            onclick={() => {
              const pageId = pageIdOf(activePage?.id);
              if (pageId) void act(browserAction.onTab('reload', pageId));
            }}
          >Reload</Button>{/if}</div>
    {/if}
  </div>
</div>
