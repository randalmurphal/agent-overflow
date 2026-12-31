<script lang="ts">
  import { installDeviceNameSync } from './lib/stores/deviceNames';
  import { installComputerRouteUpdates } from './lib/stores/computerRouteUpdates';
  import { installOwnDeviceSync } from './lib/stores/ownDevices.svelte';
  import { anyBackendStarting, onBackendStatusChange } from './lib/stores/transportStatus.svelte';
  import { isPassiveConnectionFailure } from './lib/transport/passiveReadFailure';
  import { remoteAccessAvailable } from './lib/transport/buildVariant';
  import { onMount, onDestroy } from 'svelte';
  import { documentHidden } from './lib/utils/pageVisibility';
  import { isImeComposingEvent } from './lib/utils/imeComposition';
  import { isSurfaceDismissalEvent } from './lib/utils/surfaceDismissal';
  import {
    getFocusedPaneOrNull,
    getPane,
    openThreadFromNavigation,
    paneCommandTarget,
    resetPaneRegistry,
  } from './lib/stores/panes.svelte';
  import type { ThreadPane } from './lib/stores/thread.svelte';
  import { setupEventListeners } from './lib/stores/events';
  import { requestGitDialog } from './lib/stores/uiChannels';
  import { getThreadById } from './lib/stores/threads.svelte';
  import { loadSidebarCatalogs } from './lib/stores/sidebarCatalogs';
  import { refreshAgentWakes } from './lib/stores/threadWakes.svelte';
  import { markNotificationHydrated } from './lib/stores/eventsNotification';
  import {
    installPaneLayoutPersistence,
    loadPersistedPaneLayout,
  } from './lib/stores/paneLayoutPersistence';
  import { flushPaneLayoutPersistence, paneLayoutMutationRevision, setPaneLayoutItems } from './lib/stores/paneLayout.svelte';
  import { flushAppStorage, hydrateAppStorage } from './lib/stores/appStorage';
  import { loadClientPreferences } from './lib/stores/frontendPreferences.svelte';
  import { loadSettings, getSettings } from './lib/stores/settings.svelte';
  import { selectedBackend } from './lib/stores/selectedBackend.svelte';
  import { HOME_BACKEND } from './lib/transport/backendKey';
  import { backendReachable } from './lib/stores/attachedBackends.svelte';
  import { syncSidebarFromAppStorage, syncSidebarFromSettings } from './lib/stores/sidebar.svelte';
  import { startSidebarEntryContinuity, syncSidebarEntryDisclosureFromAppStorage } from './lib/stores/sidebarEntryContinuity.svelte';
  import { syncWorkflowsOverlayFromAppStorage } from './lib/stores/workflowsOverlay.svelte';
  import { syncToolPanesFromAppStorage } from './lib/stores/toolPanes.svelte';
  import { syncPullsFiltersFromAppStorage } from './lib/stores/pullsPageFilters.svelte';
  import {
    closeSettingsOverlay,
    getSettingsSection,
    isSettingsOpen,
    openSettingsOverlay,
  } from './lib/stores/settingsOverlay.svelte';
  import { hydrateWorkflowAttention } from './lib/stores/workflowRuns.svelte';
  import { syncSidebarLayoutFromAppStorage } from './lib/stores/sidebarLayout.svelte';
  import { installLayoutMode, isCompactLayout } from './lib/stores/layoutMode.svelte';
  import { installPatchTextLayout } from './lib/utils/patchMemory.svelte';
  import {
    installScreenPresence,
    refreshScreenPresence,
  } from './lib/stores/screenPresence';
  import { installActivityRecorder, noteActivityFocus } from './lib/stores/activityRecorder';
  import { installDictationSourcesRefresh } from './lib/stores/dictation.svelte';
  import { installReadAloudSourceRefresh } from './lib/stores/readAloudSource.svelte';
  import { installLongPressContextMenu } from './lib/utils/longPressContextMenu';
  import { installCompactHistoryBack } from './lib/stores/compactHistoryBack.svelte';
  import { setStepBackTerminalToggle } from './lib/stores/stepBack';
  import { syncUsagePeriodFromSettings } from './lib/stores/usagePeriod.svelte';
  import { preloadProviderModelsForSettings } from './lib/stores/providerModels.svelte';
  import { applyThemeClass } from './lib/utils/theme';
  import { getResolvedTheme } from './lib/stores/themeMode.svelte';
  import {
    getAppearanceCodeTheme,
    getAppearanceFilesStamp,
    getAppearanceThemes,
    getAppearanceUiTheme,
    installAppearanceEvents,
    isAppearanceLoaded,
    loadAppearance,
    syncWindowBackground,
  } from './lib/stores/appearance.svelte';
  import {
    applyTheme,
    getAppliedTheme,
    readWindowGroundHex,
    stampBootTheme,
  } from './lib/theme/themeApply.svelte';
  import { applyTextDim } from './lib/theme/textDim';
  import { applyFonts } from './lib/utils/fonts';
  import { createLifetime } from './lib/utils/lifetime';
  import { startAmbientTicker } from './lib/utils/ambientTicker';
  import { installWorkingSpriteReadiness } from './lib/stores/workingSprites.svelte';
  import { installMcpEventListeners } from './lib/stores/mcpServers.svelte';
  import { installGitStatusEventListener } from './lib/stores/gitStatusStore.svelte';
  import { installMacWindowChrome } from './lib/native/macWindowChrome.svelte';
  import { installMacWindowDrag } from './lib/native/macWindowDrag';
  import { installShellChords } from './lib/native/shellChords.svelte';
  import { startIdleMemoryTrim } from './lib/stores/idleMemoryTrim';
  import { snapAllTimelinesToReceived } from './lib/stores/eventsItemStream';
  import { syncAppForeground } from './lib/stores/appForeground';
  import { trimColdCaches } from './lib/stores/idleCacheTrim';
  import { applyFontScale, installZoomKeybindings, installZoomWheel } from './lib/stores/zoom';
  import Sidebar from './lib/components/sidebar/Sidebar.svelte';
  import GroupJumpOverlay from './lib/components/sidebar/GroupJumpOverlay.svelte';
  import PaneHost from './lib/components/panes/PaneHost.svelte';
  import StartupScreen from './lib/components/shared/StartupScreen.svelte';
  import { redirectTypingToFocusedComposer } from './lib/components/panes/typeToFocusComposer';
  import LazyOverlay from './lib/components/primitives/LazyOverlay.svelte';
  import Toast from './lib/components/shared/Toast.svelte';
  import RenderBoundary from './lib/components/shared/RenderBoundary.svelte';
  import TransportStatusBanner from './lib/components/shared/TransportStatusBanner.svelte';
  import CommandPalette from './lib/components/palette/CommandPalette.svelte';
  import MessageSearch from './lib/components/palette/MessageSearch.svelte';
  import UnifiedThreadPicker from './lib/components/palette/UnifiedThreadPicker.svelte';
  import ThreadActionConfirmationHost from './lib/components/palette/ThreadActionConfirmationHost.svelte';
  import NewAssistantDialog from './lib/components/sidebar/NewAssistantDialog.svelte';
  import AssistantProjectsDialog from './lib/components/sidebar/AssistantProjectsDialog.svelte';
  import PreviousThreadsDialog from './lib/components/sidebar/PreviousThreadsDialog.svelte';
  import ConversationTransferHost from './lib/components/transfers/ConversationTransferHost.svelte';
  import { initConversationTransfers } from './lib/stores/conversationTransfers.svelte';
  import UnsentMessageConfirmationHost from './lib/components/composer/UnsentMessageConfirmationHost.svelte';
import BackgroundKillConfirmationHost from './lib/components/composer/BackgroundKillConfirmationHost.svelte';
  import { getPaletteTargetPaneId, isPaletteOpen } from './lib/stores/palette.svelte';
  import { closeCheatSheet, isCheatSheetOpen } from './lib/stores/cheatSheet.svelte';
  import { closeMessageSearch, getMessageSearchTargetPaneId, isMessageSearchOpen } from './lib/stores/messageSearch.svelte';
  import { closeThreadPicker, getThreadPickerTargetPaneId, isThreadPickerOpen } from './lib/stores/threadPicker.svelte';
  import { closeAccountSwitcher, isAccountSwitcherOpen } from './lib/stores/accountSwitcher.svelte';
  import { isSessionImportOpen } from './lib/stores/sessionImport.svelte';
  import { isAnyComposerPickerOpen } from './lib/stores/composerPickerRegistry.svelte';
  import {
    dispatchKey,
    eventMatchesKeybindingCommand,
    hasChordMatchForCommands,
    loadKeybindings,
  } from './lib/stores/keybindings.svelte';
  import { clearCommandRegistry, listCommands, type CommandContext } from './lib/stores/commandRegistry.svelte';
  import { registerBuiltinCommands, makeCommandContext, overlayBesidePalette } from './lib/stores/builtinCommands.svelte';
  import { carryCaretIntoPane, isEditingFocusedIn } from './lib/components/panes/paneComposerFocus';
  import { navigateToAdjacentPane } from './lib/components/panes/paneNavigation';
  import { runTerminalToggle } from './lib/components/terminal/terminalToggle';
  import { installUiRenderTraceApi } from './lib/utils/uiRenderTrace';
  import { uiTraceFile } from './lib/stores/uiTraceFile';
  import { installLoafTrace } from './lib/utils/loafTrace';
  import { installHarnessBridge } from './lib/stores/harnessBridge';
  import { warmHighlightTables } from './lib/stores/syntaxSpans';
  import { dispatchTextEditing } from './lib/utils/textEditingKeymap';
  import { installExternalLinkDelegate } from './lib/stores/externalLinks';
  import {
    readSidebarGroupJumpSnapshot,
    sidebarAttentionQueue,
    sidebarJumpThreadIds,
  } from './lib/components/sidebar/sidebarListing';
  import {
    enterGroupThreadsJump,
    findJumpGroup,
    getJumpMode,
    setGroupJumpSnapshotReader,
    syncGroupJumpHints,
  } from './lib/stores/keyboardModifiers.svelte';
  import { setAppShellWidth } from './lib/stores/layoutMetrics.svelte';
  import DiagramInteractionHost from './lib/components/chat/DiagramInteractionHost.svelte';
  import ImageMenuHost from './lib/components/chat/ImageMenuHost.svelte';
  import { errString as imageError } from './lib/utils/errors';
  import { editorHostChoice } from './lib/stores/editorHost.svelte';
  import { closeImageLightbox, imageLightbox } from './lib/stores/imageLightbox.svelte';
  import FootnotePopoverHost from './lib/components/chat/FootnotePopoverHost.svelte';
  import ExternalLinkContextHost from './lib/components/shared/ExternalLinkContextHost.svelte';
  import ThreadTicketFinderHost from './lib/components/shared/ThreadTicketFinderHost.svelte';
  import {
    openDraftThreadForProject,
    resolveDraftTargetProject,
  } from './lib/stores/threadCreation.svelte';
  import { addErrorToast, addToast } from './lib/stores/toast.svelte';
  import { userFacingError } from './lib/utils/userFacingError';
  import { initUpdates } from './lib/stores/updates.svelte';
  import { watchReadAloudVoices } from './lib/stores/readAloud.svelte';
  import { initServiceUpdates } from './lib/stores/serviceUpdate.svelte';
  import ProviderUpdateNotesHost from './lib/components/settings/ProviderUpdateNotesHost.svelte';
  import { initDevServers } from './lib/stores/devServers.svelte';

  let searchFocuser = $state<(() => void) | null>(null);
  let appReady = $state(false);
  let paneLayoutRestored = $state(false);

  let sidebarPane = $derived(getFocusedPaneOrNull());
  let jumpTargetPane = $derived.by(() => {
    const targetId = paneCommandTarget();
    if (!targetId) return null;
    return getPane(targetId) ?? (isCompactLayout() ? null : sidebarPane);
  });
  // Commands that fire even when focus sits inside an INPUT / TEXTAREA /
  // contentEditable. Each command self-declares the flag at registration
  // (see commandRegistry's `editableReachable`); the set is derived from
  // the live registry so adding a new editable-reachable command requires
  // only the per-command flag, not a parallel list here. The
  // textarea-word-op fallback (Option/Alt+Arrow / Ctrl+Arrow) deliberately
  // yields to these chords when a keybinding matches — see handleGlobalKeydown
  // below. The shipped pane-nav defaults avoid Option/Alt+Arrow on macOS, but
  // user rebinds still pass through this same configurable path.
  let EDITABLE_REACHABLE_COMMANDS = $derived(
    new Set(listCommands().filter((c) => c.editableReachable).map((c) => c.id)),
  );

  // `forPalette`: the palette's own list, whose command runs after it closes.
  function makeAppCommandContext(targetPane = getFocusedPaneOrNull(), forPalette = false) {
    const pickerOpen =
      isPaletteOpen() ||
      isCheatSheetOpen() ||
      isMessageSearchOpen() ||
      isThreadPickerOpen() ||
      isAccountSwitcherOpen() ||
      isAnyComposerPickerOpen();
    return makeCommandContext(targetPane, {
      ...(forPalette ? { overlayOpen: overlayBesidePalette() } : {}),
      paletteOpen: isPaletteOpen(),
      cheatSheetOpen: isCheatSheetOpen(),
      messageSearchOpen: isMessageSearchOpen(),
      threadPickerOpen: isThreadPickerOpen(),
      anyPickerOpen: pickerOpen,
      anyModalOpen:
        isSettingsOpen() ||
        isCheatSheetOpen() ||
        isMessageSearchOpen() ||
        isThreadPickerOpen() ||
        isAccountSwitcherOpen(),
    });
  }

  function makeCommandContextForPaneId(paneId: string): CommandContext | null {
    const targetPane = getPane(paneId);
    return targetPane ? makeAppCommandContext(targetPane, true) : null;
  }

  // Resolve the pane an overlay/command targets: the overlay's pinned pane when
  // it's open, otherwise the focused pane. Each overlay pins its own target so
  // command enablement tracks the pane the user invoked from, not wherever focus
  // later drifted (frontend/AGENTS.md: "resolve against an explicit target pane").
  function resolveContextPane(targetPaneId: string | null) {
    return getPane(targetPaneId ?? '') ?? getFocusedPaneOrNull();
  }

  // Shared by the reactive `paletteContext` $derived and the fresh per-keypress
  // build in handleGlobalKeydown so both resolve a command's target pane the
  // same way (resolveContextPane above documents the palette-target-else-focused
  // rule).
  function currentContextPane() {
    return resolveContextPane(getPaletteTargetPaneId());
  }

  // The palette's context walks the active pane and command flags. Keep that
  // dependency graph dormant while the overlay is closed. Streaming item
  // updates replace pane state many times a second, but a hidden palette has
  // nothing to filter or render from those replacements.
  let paletteContext = $derived(
    isPaletteOpen() ? makeAppCommandContext(currentContextPane(), true) : null,
  );
  let messageSearchPane = $derived(
    isMessageSearchOpen() ? resolveContextPane(getMessageSearchTargetPaneId()) : null,
  );
  let threadPickerPane = $derived(
    isThreadPickerOpen() ? resolveContextPane(getThreadPickerTargetPaneId()) : null,
  );
  let lightbox = $derived(imageLightbox());

  function handleGlobalKeydown(ev: KeyboardEvent): void {
    if (ev.defaultPrevented || isImeComposingEvent(ev)) return;
    // Let free-text inputs keep their typing behaviour. The palette overlay
    // mounts its own input handler that bypasses this branch naturally.
    const target = ev.target as HTMLElement | null;
    const tag = target?.tagName;
    const editable =
      tag === 'INPUT' ||
      tag === 'TEXTAREA' ||
      tag === 'SELECT' ||
      target?.isContentEditable === true;

    // Build the context FRESH for dispatch rather than reading the memoized
    // `paletteContext` $derived. The terminal-focus signal is a plain counter,
    // not $state (terminalStore.svelte.ts), so focusing an xterm while its pane
    // is already focused changes nothing the $derived tracks — it would stay
    // stale-false. A stale `terminalFocus` lets `terminalFocus`-gated chords
    // misfire from inside the terminal: most visibly `pane.close` (mod+w), which
    // is `editableReachable` and guarded only by `when: '!terminalFocus'`, would
    // close the pane instead of passing ctrl-w through as the shell's werase.
    if (isSurfaceDismissalEvent(ev)) {
      const ctx = makeAppCommandContext(currentContextPane());
      if (dispatchKey(ev, ctx)) ev.preventDefault();
      return;
    }

    // Editable target: a keybinding in EDITABLE_REACHABLE_COMMANDS wins
    // ahead of the word-op fallback. Pre-filter by chord before building
    // the full command context so ordinary typing keystrokes pay zero
    // context allocation or DOM traversal.
    if (editable) {
      if (hasChordMatchForCommands(ev, EDITABLE_REACHABLE_COMMANDS)) {
        const ctx = makeAppCommandContext(currentContextPane());
        if (eventMatchesKeybindingCommand(ev, ctx, EDITABLE_REACHABLE_COMMANDS)) {
          if (dispatchKey(ev, ctx)) ev.preventDefault();
          return;
        }
      }
      if (dispatchTextEditing(ev)) {
        ev.preventDefault();
      }
      return;
    }

    const ctx = makeAppCommandContext(currentContextPane());
    // Non-editable target: word-op fallback is a no-op (its own
    // editableTarget gate returns null), so go straight to dispatch.
    const handled = dispatchKey(ev, ctx);
    if (handled) {
      ev.preventDefault();
      return;
    }
    // Unclaimed bare printable key: type-to-focus the focused chat pane's
    // composer. Strictly last so every keybinding — current and future
    // user-configured bare-key chords — wins ahead of it; the helper itself
    // fail-closes on overlays, prompts, traps, and claimed focus.
    redirectTypingToFocusedComposer(ev, ctx.flags);
  }

  function requestThreadJump(index: number): void {
    let mode = getJumpMode();
    if (mode.kind !== 'pins') {
      const snapshot = readSidebarGroupJumpSnapshot(jumpTargetPane);
      // Reconcile against fresh store state first so a group deleted or
      // emptied mid-hold (including with a collapsed sidebar) falls back
      // cleanly to top-level pin jumps instead of dead digits.
      syncGroupJumpHints(snapshot);
      mode = getJumpMode();
      if (mode.kind === 'groups') {
        const group = snapshot.visibleGroups[index - 1];
        const topThread = group?.threads[0];
        if (!group || !topThread) return;
        void openThreadFromNavigation(topThread);
        // Immediately flip pills to that group's threads so holding Mod and
        // tapping another digit lands straight on a specific member.
        enterGroupThreadsJump(group.id, snapshot);
        return;
      }
      if (mode.kind === 'group-threads') {
        const group = findJumpGroup(snapshot, mode.groupId);
        const target = group?.threads[index - 1];
        if (target) void openThreadFromNavigation(target);
        return;
      }
    }

    const ids = sidebarJumpThreadIds(sidebarPane);
    const targetId = ids[index - 1];
    if (!targetId) return;
    const thread = getThreadById(targetId);
    if (thread) void openThreadFromNavigation(thread);
  }

  function requestNextAttention(pane: ThreadPane | null): void {
    const queue = sidebarAttentionQueue();
    if (queue.length === 0) {
      addToast('info', 'Nothing else needs you');
      return;
    }
    const focusedId = pane?.threadId ?? null;
    const currentIdx = focusedId ? queue.findIndex((thread) => thread.id === focusedId) : -1;
    if (currentIdx !== -1 && queue.length === 1) {
      addToast('info', 'Nothing else needs you');
      return;
    }
    const target = currentIdx === -1 ? queue[0] : queue[(currentIdx + 1) % queue.length];
    void openThreadFromNavigation(target, pane);
  }

  function requestNewThread(openInNewPane: boolean): void {
    const targetPane = getFocusedPaneOrNull();
    const resolved = resolveDraftTargetProject(targetPane);
    if (!resolved) {
      addToast('warning', 'Add a project before creating a new thread.');
      return;
    }
    void openDraftThreadForProject({
      projectId: resolved.projectId,
      targetPane,
      openInNewPane,
    }).catch((err) => {
      console.error('Failed to create draft thread:', err);
      addErrorToast(userFacingError(err), err);
    });
  }

  async function loadSettingsAndWarmModelCatalogs(): Promise<void> {
    await loadClientPreferences();
    syncSidebarFromSettings();
    syncUsagePeriodFromSettings();
    const backend = selectedBackend();
    // Its independent connection hydrates settings when it becomes ready.
    // An offline launch computer does not make this frontend's boot fail.
    if (backend !== HOME_BACKEND && !backendReachable(backend)) return;
    const loaded = await loadSettings(backend);
    if (!loaded) return;
    syncSidebarFromSettings();
    syncUsagePeriodFromSettings();
    void preloadProviderModelsForSettings(getSettings(backend), backend);
  }

  // ── The theme is applied in TWO pre-effects and read back in one plain
  // effect, and the split is ordering rather than style. ────────────────────
  //
  // One resolver: `getResolvedTheme()` reads the appearance selection's mode
  // and, for 'system', the single shared prefers-color-scheme subscription.
  // Both are `$state`, so these re-run on a selection flip AND on an OS flip,
  // and the html class lands from the same source the xterm/mermaid consumers
  // read.
  //
  // `$effect.pre` rather than `$effect`: a pre-effect is a RENDER effect, and
  // Svelte flushes every render effect in the tree before any user effect.
  // That is what guarantees the document is fully re-themed before a consumer
  // resolves a palette off the cascade — the mermaid bridge resolves inside
  // `markdown/render/elements/Mermaid.svelte`'s `{@attach}`, and the xterm bridge inside
  // TerminalBody's effect, both of which Svelte builds as user effects.
  //
  // BOTH halves are pre-effects, and the second one is why: the resolved CSS
  // is NOT mode-agnostic. It carries a `:root` block and an `html.light`
  // block, so a theme defining both variants does produce byte-identical text
  // across a mode flip — but a UI theme with only ONE variant is emitted only
  // in the mode it speaks (themeResolve.ts's emission model: the tokens
  // app.css declares as mode-invariant have no light-mode declaration to
  // out-cascade a stale `:root` block, so a dark-only theme left standing in
  // light mode half-applies). Splitting the class stamp into the render pass
  // and the style rewrite into the user pass would therefore leave the whole
  // render pass in a state where the class says one mode and this element
  // still holds the other's resolution.
  $effect.pre(() => {
    applyThemeClass(getResolvedTheme());
  });

  // The `settled` argument is the first-paint guard, not a nicety: this runs
  // at mount with `themes: []`, so a selected USER theme resolves to the
  // built-in fallback until `loadAppearance()` answers. Applying that would
  // overwrite the boot script's cached CSS and clear its inline ground —
  // recreating the flash the stamp exists to prevent, for exactly the users
  // who wrote a theme file. `isAppearanceLoaded()` is a `$state` read, so this
  // re-runs the moment the first answer lands (success, refusal or failure).
  $effect.pre(() => {
    applyTheme(
      {
        mode: getResolvedTheme(),
        appearance: { uiTheme: getAppearanceUiTheme(), codeTheme: getAppearanceCodeTheme() },
        themes: getAppearanceThemes(),
        filesStamp: getAppearanceFilesStamp(),
      },
      isAppearanceLoaded(),
    );
  });

  // Everything that READS the applied cascade back runs here, in the user
  // pass, because it cannot run before the rewrite above has landed: the
  // ground probe forces a style recalc, and `syncWindowBackground` writes
  // store state (which a render effect should not do). The write cannot loop
  // — it only moves `windowBackground`, which re-runs the pre-effect above to
  // an IDENTICAL applied theme, and `applyTheme` does not reassign its state
  // for one.
  $effect(() => {
    // Gated on the same answer as the applier above, and for the same reason
    // in reverse: re-stamping from a pre-load resolution would replace the
    // cached first-paint CSS with the fallback's, so the flash would simply
    // move to the NEXT launch.
    if (!isAppearanceLoaded()) return;
    const applied = getAppliedTheme();
    const ground = readWindowGroundHex();
    stampBootTheme(applied.mode, ground, applied.cssText);
    if (ground) void syncWindowBackground(ground);
  });

  // Measure the active palette, including the boot palette before settings load.
  $effect(() => {
    getAppliedTheme();
    getResolvedTheme();
    applyTextDim();
  });

  $effect(() => {
    const s = getSettings();
    applyFonts(s.sansFont, s.monoFont);
  });

  $effect(() => {
    applyFontScale(getSettings().fontSize);
  });

  function observeAppShellWidth(el: HTMLDivElement): () => void {
    const life = createLifetime();
    life.observe(new ResizeObserver((entries) => {
      const entry = entries[0];
      if (entry) setAppShellWidth(entry.contentRect.width);
    }), el);
    setAppShellWidth(el.getBoundingClientRect().width);
    return life.dispose;
  }

  // Restate this screen's presence whenever the panes or the compact screen
  // change. The composer reads that state on every run, so the effect keeps
  // its dependencies, and the transport dedups — an unchanged screen writes
  // nothing. The document's own focus and visibility edges are the module's
  // (installScreenPresence below), not this effect's.
  //
  // The frame is read for ONE decision on the backend: whether an OS
  // notification is RAISED. It changes nothing about what this client is sent
  // or renders. The read mark asks the module (isFocusedPaneAttended), never
  // the frame.
  $effect(() => {
    refreshScreenPresence();
  });

  // A thread the screen moved to after input is reported at once, so the
  // press that opened it counts on it (stores/activityRecorder.ts).
  $effect(() => {
    noteActivityFocus();
  });

  // A sidebar row keeps its fold and list limit through its key moving,
  // whether or not the sidebar is mounted to see it move
  // (stores/sidebarEntryContinuity.svelte.ts).
  const stopSidebarEntryContinuity = startSidebarEntryContinuity();

  $effect(installMacWindowDrag);

  onMount(() => {
    let disposed = false;
    // Owns the window and document listeners and the layout-restore wait.
    const life = createLifetime();
    const cleanupEvents = setupEventListeners();
    // Theme first, and not awaited: the pre-effects above already painted the
    // built-in palette, so this only ever UPGRADES what is on screen — and it
    // has to be in flight before the panes mount so a themed terminal or
    // diagram resolves once rather than twice. The watcher subscription is
    // the agent-edit loop (write themes/*.json, see the app repaint).
    void loadAppearance();
    const cleanupAppearance = installAppearanceEvents();
    const cleanupLayoutMode = installLayoutMode();
    life.add(installMacWindowChrome());
    installPatchTextLayout(isCompactLayout);
    // Launch and hourly update checks + updater:* event bridge. No-op on builds
    // without an updater; never downloads or installs without an explicit click.
    const cleanupUpdates = initUpdates();
    // Which voices this device can read replies aloud in; replies offer
    // read-aloud only once one is known.
    const cleanupReadAloud = watchReadAloudVoices();
    // A build without remote access reaches no other computer, so the
    // machinery that serves only other computers is not started:
    // paired-computer updates, conversation transfers, preview ports,
    // personal-device introductions and paired route refresh.
    const remote = remoteAccessAvailable();
    const noop = () => {};
    // The computers this client can update over the wire: their status on
    // every hello, and their flow frames. Silent where no backend can be
    // updated that way.
    const cleanupServiceUpdates = remote ? initServiceUpdates() : noop;
    const cleanupConversationTransfers = remote ? initConversationTransfers() : noop;
    // Which ports each attached machine will share a preview of, and the
    // two actions the external-link delegate calls. Silent on a machine
    // this session holds no `preview:open` for.
    const cleanupDevServers = remote ? initDevServers() : noop;
    // appStorage hydration gates the view-state consumers: pane layout
    // restore reads the per-client bucket, and the sidebar syncs adopt
    // the durable copies over the pre-hydration cache. A failed
    // hydration (offline backend) leaves the same-session cache in
    // charge, which is the correct degraded behavior.
    const restoreRevision = paneLayoutMutationRevision();
    const appStorageReady = hydrateAppStorage();
    // Highlight schema-version + class-name tables, warmed in parallel
    // with the layout restore and awaited (bounded) before PaneHost
    // mounts, so the first history rows' persisted-span ingest seeds
    // synchronously (stores/persistedSpans.ts) instead of deferring past
    // their children's cache reads and RPCing anyway. Never rejects;
    // the race deadline keeps a hung backend from holding boot hostage
    // (past it, the first rows fall back to the RPC path).
    const highlightTablesWarm = warmHighlightTables();
    let restoringLayout = false;
    let retryLayout = false;
    let layoutSettled = false;
    // Set when the catalog read failed only because a computer is still
    // starting. The startup screen, which shows that computer's phase,
    // stays up until it connects or stops starting, rather than releasing
    // an empty pane strip that the saved layout would replace moments later.
    let heldForStartingBackend = false;
    async function restoreStartupLayout(): Promise<void> {
      if (disposed || layoutSettled) return;
      if (restoringLayout) { retryLayout = true; return; }
      restoringLayout = true;
      heldForStartingBackend = false;
      try {
        // The projects, the threads under them and the groups that gather
        // those threads, read as one round. A failed project or group load
        // is not a failed boot: the catalog state shows and retries it.
        const threads = await loadSidebarCatalogs();
        if (disposed) return;
        void refreshAgentWakes();
        await appStorageReady;
        if (disposed) return;
        syncSidebarLayoutFromAppStorage();
        syncSidebarFromAppStorage();
        syncSidebarEntryDisclosureFromAppStorage();
        // The workflows stack/filter/sweep cursor and the last-used tool are
        // durable per client (UI-SPEC §2.1), so they adopt the hydrated copy
        // the same way the sidebar's view state does.
        syncWorkflowsOverlayFromAppStorage();
        syncToolPanesFromAppStorage();
        syncPullsFiltersFromAppStorage();
        await loadPersistedPaneLayout(threads, restoreRevision);
        if (disposed) return;
        installPaneLayoutPersistence(restoreRevision);
        await Promise.race([
          highlightTablesWarm,
          new Promise((resolve) => life.timeout(() => resolve(undefined), 1500)),
        ]);
        layoutSettled = true;
      } catch (err) {
        if (disposed) return;
        if (isPassiveConnectionFailure(err)) {
          heldForStartingBackend = anyBackendStarting();
          return;
        }
        layoutSettled = true;
        console.error('Failed to restore pane layout:', err);
        if (paneLayoutMutationRevision() === restoreRevision) {
          setPaneLayoutItems([]);
          resetPaneRegistry(null);
        }
        addErrorToast(userFacingError(err, 'Failed to restore pane layout.'), err);
      } finally {
        // A `return` inside finally would override the try and catch
        // paths' outcomes; the tail only runs while the app is live.
        if (!disposed) {
          // Release the startup screen even when offline. Saved-pane restore
          // can retry on connection; notification resolution independently
          // fetches its thread and must not wait forever on this initial read.
          // A starting computer is not offline: hold for it (above).
          if (!heldForStartingBackend) {
            paneLayoutRestored = true;
            appReady = true;
            void markNotificationHydrated();
          }
          restoringLayout = false;
          const retry = retryLayout;
          retryLayout = false;
          if (retry && !layoutSettled) void restoreStartupLayout();
        }
      }
    }
    // A cold offline catalog is unknown, not proof that saved panes vanished.
    // Retry restore when a computer returns; the original mutation revision
    // prevents delayed startup from replacing panes the user has since opened.
    const cancelLayoutRetry = onBackendStatusChange((_, status) => {
      // A held startup also re-runs when its computer stops starting
      // without connecting, which releases the screen as offline.
      if (status.status === 'connected' || (heldForStartingBackend && !anyBackendStarting())) {
        void restoreStartupLayout();
      }
    });
    void restoreStartupLayout();
    // Footer attention badge (§6/§7): authoritative on app open, so a missed
    // or dismissed OS notification never loses a parked run. Summaries only.
    void hydrateWorkflowAttention();
    void loadSettingsAndWarmModelCatalogs();
    installUiRenderTraceApi(uiTraceFile);
    const cleanupLoafTrace = installLoafTrace();
    // Harness ui-query bridge. In an ordinary boot this reads one
    // bootstrap boolean and registers a callback nothing ever fires; the
    // bridge chunk is dynamically imported and stays out of the startup
    // graph. See lib/stores/harnessBridge.ts.
    const cleanupHarnessBridge = installHarnessBridge();
    const cleanupExternalLinks = installExternalLinkDelegate();
    // The phone's right-click: a held touch under the compact layout raises
    // `contextmenu` at the pressed element, so every menu opens on the phone.
    const cleanupLongPress = installLongPressContextMenu({ isActive: isCompactLayout });
    // The phone browser's Back: a history sentinel under compact that runs
    // the shell's back ladder. No-op in the native shell and off compact.
    setStepBackTerminalToggle(runTerminalToggle);
    const cleanupCompactHistoryBack = installCompactHistoryBack();
    const cleanupZoomKeys = installZoomKeybindings();
    const cleanupZoomWheel = installZoomWheel();
    const cleanupScreenPresence = installScreenPresence();
    const cleanupActivityRecorder = installActivityRecorder();
    const cleanupDictationSources = installDictationSourcesRefresh();
    const cleanupReadAloudSources = installReadAloudSourceRefresh();
    const cleanupWorkingSprites = installWorkingSpriteReadiness();
    const cleanupMcpEvents = installMcpEventListeners();
    const cleanupGitStatusEvents = installGitStatusEventListener();
    const cleanupDeviceNames = installDeviceNameSync();
    const cleanupOwnDevices = remote ? installOwnDeviceSync() : noop;
    const cleanupComputerRoutes = remote ? installComputerRouteUpdates() : noop;

    // Register the built-in commands. The hooks close over stable references
    // so commands see the live pane state each time they run.
    const releaseGroupJumpReader = setGroupJumpSnapshotReader(
      () => readSidebarGroupJumpSnapshot(jumpTargetPane),
    );
    clearCommandRegistry();
    registerBuiltinCommands({
      openThreadForm: () => requestNewThread(false),
      openThreadFormInNewPane: () => requestNewThread(true),
      // The git dialogs live inside GitActionsControl, deep in the chat tree.
      openGitDialog: requestGitDialog,
      focusThreadSearch: () => searchFocuser?.(),
      requestThreadJump,
      requestNextAttention,
      isEditingFocusedIn,
      carryCaretIntoPane,
      navigateToAdjacentPane,
      toggleTerminal: runTerminalToggle,
    });

    void loadKeybindings();
    const cleanupShellChords = installShellChords(() => makeAppCommandContext(currentContextPane()));
    const flushPaneLayout = () => {
      // Writes the pending debounced resize. Every other layout change
      // is saved synchronously when it happens.
      if (paneLayoutRestored) void flushPaneLayoutPersistence();
      void flushAppStorage();
    };
    const handleVisibilityChange = () => {
      // Hiding stops requestAnimationFrame and with it every reveal, so
      // reveal what each timeline received and settle the rows that
      // completes; their smoothers release their text. Returning to
      // visibility is coordinated by stores/timelineCatchup.ts so queued
      // and wire-buffered backlog drains and snaps before scroll landing.
      if (documentHidden()) {
        flushPaneLayout();
        snapAllTimelinesToReceived();
        trimColdCaches('hidden');
      }
      syncAppForeground();
    };
    life.listen(window, 'keydown', handleGlobalKeydown);
    life.listen(window, 'pagehide', flushPaneLayout);
    life.listen(window, 'beforeunload', flushPaneLayout);
    life.listen(document, 'visibilitychange', handleVisibilityChange);

    // Shared wall-clock driver for all ambient indicator visuals
    // (pulse dots, working-LED chase, status glows, stepped spinners).
    const stopAmbientTicker = startAmbientTicker();

    // On input quiet, release cold frontend caches, and on the desktop's
    // own window ask the backend for a memory-reducing GC between turns
    // (app_webview_trim.go).
    const stopIdleMemoryTrim = startIdleMemoryTrim();

    return () => {
      disposed = true;
      cancelLayoutRetry();
      stopIdleMemoryTrim();
      stopAmbientTicker();
      flushPaneLayout();
      cleanupEvents();
      cleanupAppearance();
      cleanupLayoutMode();
      cleanupUpdates();
      cleanupServiceUpdates();
      cleanupConversationTransfers();
      cleanupDevServers();
      cleanupExternalLinks();
      cleanupLongPress();
      cleanupCompactHistoryBack();
      cleanupZoomKeys();
      cleanupZoomWheel();
      cleanupScreenPresence();
      cleanupActivityRecorder();
      cleanupDictationSources();
      cleanupReadAloud();
      cleanupReadAloudSources();
      cleanupWorkingSprites();
      cleanupMcpEvents();
      cleanupGitStatusEvents();
      cleanupDeviceNames();
      cleanupShellChords();
      cleanupOwnDevices();
      cleanupComputerRoutes();
      cleanupLoafTrace();
      cleanupHarnessBridge();
      releaseGroupJumpReader();
      life.dispose();
    };
  });

  onDestroy(() => {
    clearCommandRegistry();
    stopSidebarEntryContinuity();
  });
</script>

<main class="app-shell relative h-dvh w-screen overflow-hidden text-text-primary flex flex-col">
  <TransportStatusBanner />
  <div {@attach observeAppShellWidth} class="relative flex flex-1 min-h-0 w-full">
    <Sidebar
      pane={sidebarPane}
      onOpenSettings={() => openSettingsOverlay('theme')}
      registerFocusSearch={(focus) => (searchFocuser = focus)}
    />
    {#if appReady}
      <PaneHost />
    {:else}
      <StartupScreen />
    {/if}
  </div>
  <!--
    Settings (UI-SPEC §2.1) is a SIBLING of PaneHost, layered over it —
    never a pane kind, never a surface that replaces the strip. The pane
    tree stays mounted underneath, so opening and closing rebuild nothing.
    It loads lazily so its chunk stays out of the eager startup graph.
    Workflows is a tool pane inside the strip (toolPanes.svelte.ts).
  -->
  <LazyOverlay
    load={() => import('./lib/components/settings/SettingsOverlay.svelte')}
    active={isSettingsOpen()}
    props={{
      open: isSettingsOpen(),
      initialSection: getSettingsSection(),
      onClose: closeSettingsOverlay,
    }}
  />
</main>
<CommandPalette context={paletteContext} contextForPane={makeCommandContextForPaneId} />
<ThreadActionConfirmationHost />
<NewAssistantDialog />
<AssistantProjectsDialog />
<PreviousThreadsDialog />
<ConversationTransferHost />

<UnsentMessageConfirmationHost />
<BackgroundKillConfirmationHost />
<ProviderUpdateNotesHost />
<LazyOverlay
  load={() => import('./lib/components/palette/KeybindingsCheatSheet.svelte')}
  active={isCheatSheetOpen()}
  props={{ open: isCheatSheetOpen(), onClose: closeCheatSheet }}
/>
<MessageSearch open={isMessageSearchOpen()} pane={messageSearchPane} onClose={closeMessageSearch} />
<UnifiedThreadPicker open={isThreadPickerOpen()} pane={threadPickerPane} onClose={closeThreadPicker} />
<!--
  Account switcher loads lazily: it is a rarely-mounted picker that pulls in the
  provider-account store and the quota bars, none of which belong in the eager
  startup graph.
-->
<LazyOverlay
  load={() => import('./lib/components/accounts/AccountSwitcher.svelte')}
  active={isAccountSwitcherOpen()}
  props={{ open: isAccountSwitcherOpen(), onClose: closeAccountSwitcher }}
/>
<!--
  Session import: a whole feature chunk (catalogue list, virtualized rows,
  filters) that most sessions never open, so it loads on first use. It takes
  no props — `open` and the close guard both live in the store, so there is
  no second copy of that state for a call site to disagree with.

  Mounted here rather than next to its sidebar trigger: Sidebar renders
  ProjectsSection only while expanded, so a mod+b collapse would unmount a
  run in progress.
-->
<LazyOverlay
  load={() => import('./lib/components/import/SessionImportModal.svelte')}
  active={isSessionImportOpen()}
  props={{}}
/>
<Toast />
<RenderBoundary label="Group jump overlay" testId="group-jump-overlay-error">
  <GroupJumpOverlay pane={jumpTargetPane} />
</RenderBoundary>
<!-- Delegated contextmenu hosts, most specific first: document listeners run
     in mount order and each host yields on an event already claimed, so a
     press opens exactly one menu. -->
<DiagramInteractionHost />
<ImageMenuHost />
<FootnotePopoverHost />
<ExternalLinkContextHost />
<!-- The ticket finder a thread's Link ticket… or Change ticket… opens. -->
<ThreadTicketFinderHost />
<LazyOverlay
  load={() => import('./lib/components/common/EditorHostDialog.svelte')}
  active={editorHostChoice() !== null}
  props={{}}
/>
<!-- The one image lightbox; any image opens it through stores/imageLightbox. -->
{#if lightbox}
  {#await import('./lib/components/chat/ExpandedImageDialog.svelte') then { default: ExpandedImageDialog }}
    <ExpandedImageDialog preview={lightbox} onClose={closeImageLightbox} />
  {:catch err}
    <button class="fixed inset-0 z-50 bg-surface-1 text-error" onclick={closeImageLightbox}>Could not show image. {imageError(err)}</button>
  {/await}
{/if}
