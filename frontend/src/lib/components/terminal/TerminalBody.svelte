<script lang="ts">
  import { onMount, onDestroy, untrack } from 'svelte';
  import { createLifetime, type Lifetime } from '../../utils/lifetime';
  import type { Terminal } from '@xterm/xterm';
  import type { FitAddon } from '@xterm/addon-fit';
  import {
    WriteTerminal,
    ResizeTerminal,
    GetTerminalReplay,
  } from '../../stores/bindings';
  import { getResolvedTheme } from '../../stores/themeMode.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { getSettings } from '../../stores/settings.svelte';
  import { decodeTerminalOutput, encodeTerminalInput, normalizeTerminalReplay } from '../../types/terminal';
  import { getXtermTheme, sameXtermTheme, xtermPaletteIdentity } from './terminalTheme';
  import { registerTerminalFind, type TerminalFindRegistration } from './terminalFind.svelte';
  import {
    registerMountedTerminalBody,
    type ThreadTerminalStateHandle,
  } from '../../stores/terminalStore.svelte';
  import { terminalFocusRegion } from './terminalFocusRegion';
  import { closePaneFind, isPaneFindBarFocused } from '../../stores/paneFind.svelte';
  import { insertIntoFocusedFindInput } from '../panes/PaneFindBar.svelte';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { buildTerminal, type BuiltTerminal } from './terminalXterm';
  import { parkWarmTerminal, takeWarmTerminal } from './terminalWarmPool';
  import { threadMachine } from '../../stores/attachedBackends.svelte';
  import { terminalBackend } from '../../transport/entityIndex';
  import { applyStickyCtrl } from './terminalKeys';
  import TerminalKeyRow from './TerminalKeyRow.svelte';
  import {
    createTerminalInputWriter,
    createTerminalResizeWriter,
  } from './terminalIoQueue';

  interface Props {
    handle: ThreadTerminalStateHandle;
    terminalID: string;
    // The owning pane's id. The focus registry is keyed by pane so two
    // terminal panes gate their `terminalFocus` chords independently.
    paneId: string;
    // This terminal's find key: its find provider registers under it while
    // the xterm lives (stores/paneFind.svelte.ts).
    findKey: string;
  }

  let { handle, terminalID, paneId, findKey }: Props = $props();

  let mountEl: HTMLDivElement | undefined = $state();
  let built: BuiltTerminal | null = null;
  let term: Terminal | null = null;
  let fit: FitAddon | null = null;
  // The widget's clipboard paste and read, for the compact key row. Null
  // until hydrate() has built the term; a press before then does nothing.
  let paste: (() => void) | null = null;
  let readClipboard: (() => Promise<string>) | null = null;
  // Owns the mount's ResizeObserver from attach until teardown.
  let resizeLife: Lifetime | null = null;
  let dataDisposable: { dispose(): void } | null = null;
  // Unregisters this xterm from the store handle (terminal.clear reaches the
  // active tab's xterm through it). Null until hydrate() has built the term.
  let detachXterm: (() => void) | null = null;
  // Direct live output sink registered once hydrated, avoiding reactive `tabs`
  // array cloning on every PTY output chunk.
  let detachOutputSink: (() => void) | null = null;
  // Unregisters this mounted body from backend-scoped `terminal:output` gap recovery.
  let detachResync: (() => void) | null = null;
  let initialHydrateDone = false;
  let gapResyncRunning = false;
  let gapResyncQueued = false;
  let resyncError = $state<string | null>(null);
  // The xterm's registered find. Null until hydrate()'s writes are parsed.
  let find: TerminalFindRegistration | null = null;
  let destroyed = false;
  let initialFitDone = false;
  // A focus() request can arrive before hydrate() has opened the xterm (it
  // awaits a replay round-trip). Latch it here; hydrate()'s tail focuses once
  // the terminal exists.
  let pendingFocus = false;
  // hydrate() awaits the replay round-trip before draining buffered output, so
  // there's a window where `term` exists but the replay hasn't been written.
  // The drain $effect must stay closed across that window: output that lands
  // mid-await has to flow through hydrate()'s post-markReplayed drain (so the
  // replay buffer lands first and replay-covered chunks get deduped), not the
  // effect. Reactive so flipping it re-runs the effect to drain what queued.
  let hydrated = $state(false);

  const inputWriter = createTerminalInputWriter(
    (data) => WriteTerminal(terminalID, encodeTerminalInput(data)),
    (err) => console.error('terminal: WriteTerminal failed', err),
  );
  const resizeWriter = createTerminalResizeWriter(
    (rows, cols) => ResizeTerminal(terminalID, rows, cols),
    (err) => console.error('terminal: ResizeTerminal failed', err),
  );

  // Compact (phone) layout docks a key row under the terminal for the keys a
  // soft keyboard has no way to produce. Nothing below this point runs on
  // desktop, where `compact` is false and the row never mounts.
  const compact = $derived(isCompactLayout());
  // Sticky Ctrl, armed by the key row's Ctrl button and spent by the next input
  // chunk on the path below — whatever its source.
  let ctrlArmed = $state(false);
  // While this terminal's find bar holds keyboard focus, nothing the reader
  // does reaches the PTY: the key row types into the query instead, and a
  // paste whose clipboard read outlived the xterm's focus is dropped.
  // xterm's own replies to the program (cursor and focus reports) still go
  // through writeInput, so the gate is on the reader's entries, not there.
  const findFocused = $derived(isPaneFindBarFocused(findKey));

  // Every keystroke (main stream via term.onData, plus the Shift+Enter newline
  // the widget produces internally, plus every compact key-row press, which
  // enters through term.input so it lands on onData too) routes through here to
  // the app terminal manager. Passed to buildTerminal as `onInput` and wired to
  // term.onData so a single path owns input — and so sticky Ctrl catches soft-
  // keyboard letters, not just key-row ones.
  function writeInput(data: string): void {
    if (ctrlArmed) {
      // Armed is the rare branch; the common path stays one boolean read.
      const spent = applyStickyCtrl(data, true);
      ctrlArmed = spent.armed;
      inputWriter.write(spent.data);
      return;
    }
    inputWriter.write(data);
  }

  // Key-row press. Goes in through term.input (wasUserInput: true) rather than
  // straight to inputWriter, so the row shares the keyboard's path: one PTY
  // writer, one place sticky Ctrl applies, and xterm's own user-input side
  // effects (selection clear, scroll-to-bottom) still happen.
  function pressKeyRow(data: string): void {
    if (findFocused) {
      if (data === '\x1b') closePaneFind(findKey);
      else insertIntoFocusedFindInput(data);
      return;
    }
    term?.input(data, true);
  }

  function toggleStickyCtrl(): void {
    ctrlArmed = !ctrlArmed;
  }

  function pasteKeyRow(): void {
    if (!findFocused) {
      paste?.();
      return;
    }
    readClipboard?.()
      .then((text) => {
        if (!destroyed) insertIntoFocusedFindInput(text);
      })
      .catch((err) => {
        console.error('terminal: clipboard paste into find failed', err);
        addErrorToast(`Paste failed: ${errString(err)}`, err);
      });
  }

  function flushXtermWrites(target: Terminal): Promise<void> {
    return new Promise<void>((resolve) => {
      target.write('', resolve);
    });
  }

  function attachLiveOutputSink(): void {
    detachOutputSink?.();
    detachOutputSink = handle.attachOutputSink(terminalID, (chunk) => {
      if (term && !destroyed) term.write(chunk);
    });
  }

  async function resyncOutputAfterGap(): Promise<void> {
    if (destroyed || !term) return;
    if (!initialHydrateDone || gapResyncRunning) {
      gapResyncQueued = true;
      return;
    }
    const MAX_EVICTION_RETRIES = 3;
    let evictionRetries = 0;
    let forceReset = false;
    gapResyncRunning = true;
    try {
      do {
        gapResyncQueued = false;
        // Detach the live sink and close the drain gate so incoming chunks buffer
        // in tab.pendingOutput with sequence numbers until the fresh replay lands.
        detachOutputSink?.();
        detachOutputSink = null;
        hydrated = false;
        let replay: ReturnType<typeof normalizeTerminalReplay>;
        try {
          replay = normalizeTerminalReplay(await GetTerminalReplay(terminalID) as unknown);
        } catch (err) {
          console.error('terminal: GetTerminalReplay after gap failed', err);
          if (!destroyed) resyncError = errString(err);
          return;
        }
        if (destroyed || !term) return;
        resyncError = null;
        // Skip resetting unaffected shells whose contiguous delivered+buffered
        // stream already reaches the backend's current sequence, preserving
        // scrollback older than the 256 KiB replay ring.
        const needsReset =
          forceReset
          || replay.throughSequence > handle.contiguousBufferedSequence(terminalID)
          || handle.hasPendingEvictionAfter(terminalID, replay.throughSequence);
        forceReset = false;
        if (needsReset) {
          // Flush already-queued xterm writes before synchronous reset() so
          // pre-gap bytes cannot parse after reset and duplicate output.
          await flushXtermWrites(term);
          if (destroyed || !term) return;
          // If pendingOutput evicted bytes past the replay watermark during
          // the RPC or xterm flush, discard the discontinuous tail and fetch
          // a fresh replay rather than writing a silent gap.
          if (handle.hasPendingEvictionAfter(terminalID, replay.throughSequence)) {
            handle.discardPendingOutput(terminalID);
            evictionRetries += 1;
            if (evictionRetries > MAX_EVICTION_RETRIES) {
              if (!destroyed) resyncError = 'Terminal output overflowed during resync.';
              return;
            }
            forceReset = true;
            gapResyncQueued = true;
            continue;
          }
          term.reset();
          if (replay.data) {
            term.write(decodeTerminalOutput(replay.data));
          }
          handle.markGapReplayed(terminalID, replay.throughSequence);
        } else if (handle.hasPendingEvictionAfter(terminalID, replay.throughSequence)) {
          handle.discardPendingOutput(terminalID);
          evictionRetries += 1;
          if (evictionRetries > MAX_EVICTION_RETRIES) {
            if (!destroyed) resyncError = 'Terminal output overflowed during resync.';
            return;
          }
          forceReset = true;
          gapResyncQueued = true;
          continue;
        }
        if (destroyed || !term) return;
        for (const chunk of handle.drainOutput(terminalID)) {
          try {
            term.write(chunk);
          } catch (err) {
            console.error('terminal: write during gap drain failed', err);
          }
        }
        attachLiveOutputSink();
        hydrated = true;
      } while (gapResyncQueued && !destroyed && term);
    } finally {
      gapResyncRunning = false;
      if (!destroyed && term && resyncError === null) {
        if (!detachOutputSink) attachLiveOutputSink();
        hydrated = true;
      }
    }
  }

  async function hydrate() {
    if (!mountEl || destroyed) return;

    detachResync = registerMountedTerminalBody(
      terminalID,
      () => {
        const threadID = handle.tabs.find((t) => t.terminalID === terminalID)?.summary.threadID ?? '';
        return terminalBackend(terminalID) ?? threadMachine(threadID, null);
      },
      resyncOutputAfterGap,
    );

    const callbacks = {
      onInput: writeInput,
      isDisposed: () => destroyed,
      acceptsPaste: () => !isPaneFindBarFocused(findKey),
    };

    const warm = takeWarmTerminal(handle, terminalID);
    let activeBuilt: BuiltTerminal;
    let wrote = false;

    if (warm) {
      warm.rebind(callbacks);
      warm.attachMount(mountEl);
      activeBuilt = warm;
      built = activeBuilt;
      term = activeBuilt.term;
      fit = activeBuilt.fit;
      paste = activeBuilt.paste;
      readClipboard = activeBuilt.readClipboard;
      detachXterm = handle.attachXterm(terminalID, term);

      // Sync theme and fontSize BEFORE restoring WebGL2 so the new glyph atlas
      // builds once with the current theme and fontSize.
      const nextTheme = getXtermTheme(getResolvedTheme());
      if (!sameXtermTheme(term.options.theme, nextTheme)) {
        term.options.theme = nextTheme;
      }
      const nextFontSize = getSettings().fontSize;
      if (term.options.fontSize !== nextFontSize) {
        term.options.fontSize = nextFontSize;
      }

      for (const chunk of handle.drainOutput(terminalID)) {
        try {
          term.write(chunk);
          wrote = true;
        } catch (err) {
          console.error('terminal: write during warm reattach drain failed', err);
        }
      }

      warm.restoreWebgl();
    } else {
      activeBuilt = buildTerminal(mountEl, callbacks);
      built = activeBuilt;
      term = activeBuilt.term;
      fit = activeBuilt.fit;
      paste = activeBuilt.paste;
      readClipboard = activeBuilt.readClipboard;
      detachXterm = handle.attachXterm(terminalID, term);

      // Size the grid to the width the provider last drew at BEFORE writing the
      // replay. A fresh xterm defaults to 80x24; the replay blob is the provider's
      // most recent frame, laid out for the PTY's current (rows, cols). Writing it
      // into an 80-col grid bakes the provider's cursor/erase escapes against the
      // wrong width — the later fit() reflow rewraps cells but can't re-run those
      // already-consumed escapes, so the frame stays mangled until a real resize
      // forces a repaint. That is the close→reopen corruption: a same-size reopen
      // never changes the PTY winsize, so no SIGWINCH ever arrives to heal it. The
      // backend reports its cached size in the summary (== the width the frame was
      // drawn for), so sizing to it here makes the replay land correctly no matter
      // when flex layout settles. fitThenRegister() below then measures the real pane;
      // if it genuinely differs, that resize round-trips a SIGWINCH and the
      // provider repaints at the new width.
      const summary = handle.tabs.find((t) => t.terminalID === terminalID)?.summary;
      if (summary && summary.cols > 0 && summary.rows > 0) {
        try {
          term.resize(summary.cols, summary.rows);
        } catch (err) {
          console.error('terminal: pre-replay resize to backend size failed', err);
        }
      }

      // Load replay buffer before draining pending output so order is correct.
      let replayThrough = 0;
      try {
        const replay = normalizeTerminalReplay(await GetTerminalReplay(terminalID) as unknown);
        if (destroyed || !term) return;
        replayThrough = replay.throughSequence;
        if (replay.data) {
          term.write(decodeTerminalOutput(replay.data));
          wrote = true;
        }
        // Drop every buffered chunk <= throughSequence (including fromSequence)
        // so cold mount never replays an older chunk after newer replay bytes.
        handle.markGapReplayed(terminalID, replay.throughSequence);
      } catch (err) {
        console.error('terminal: GetTerminalReplay failed', err);
      }

      if (destroyed || !term) return;

      // If pendingOutput overflowed past the replay watermark while the initial
      // replay RPC was in flight, discard the discontinuous tail and run an
      // immediate resync instead of writing a silent gap.
      if (handle.hasPendingEvictionAfter(terminalID, replayThrough)) {
        handle.discardPendingOutput(terminalID);
        gapResyncQueued = true;
      } else {
        // Drain output buffered during the await, after markGapReplayed so
        // replay-covered chunks are already dropped. Each write is guarded: a throw
        // escaping here would reject the un-awaited hydrate() silently and leave the
        // gate (`hydrated`, set below) shut forever, stranding all future output.
        for (const chunk of handle.drainOutput(terminalID)) {
          try {
            term.write(chunk);
            wrote = true;
          } catch (err) {
            console.error('terminal: write during hydrate drain failed', err);
          }
        }
      }
    }

    // Route subsequent live output directly to xterm without reactive `tabs` cloning.
    attachLiveOutputSink();

    // Replay applied and we're caught up — open the drain gate for any chunks
    // already queued in tabs before the sink attached.
    initialHydrateDone = true;
    hydrated = true;
    if (gapResyncQueued) {
      void resyncOutputAfterGap();
    }

    // Find registers once the grid is fitted to the parsed buffer, a frame
    // after the fit: a change of rows after the search drops its match, and
    // xterm's viewport, catching up with a resize later, can scroll back a
    // search made right after the fit.
    const registerFind = () => {
      if (!destroyed) find = registerTerminalFind(findKey, activeBuilt);
    };
    const fitThenRegister = () => {
      requestAnimationFrame(() => {
        fitNow();
        if (warm && term && !destroyed) {
          term.refresh(0, Math.max(0, term.rows - 1));
        }
        requestAnimationFrame(registerFind);
      });
    };
    if (wrote) term.write('', fitThenRegister);
    else fitThenRegister();

    dataDisposable = term.onData(writeInput);

    attachResizeObserver();

    if (pendingFocus) {
      pendingFocus = false;
      focus();
    }
  }

  function attachResizeObserver() {
    if (!mountEl || resizeLife) return;
    resizeLife = createLifetime();
    resizeLife.observe(new ResizeObserver(() => scheduleFit()), mountEl);
  }

  let fitPending = false;
  function scheduleFit() {
    if (fitPending || destroyed) return;
    fitPending = true;
    requestAnimationFrame(() => {
      fitPending = false;
      fitNow();
    });
  }

  function fitNow() {
    if (!fit || !term || destroyed) return;
    try {
      if (initialFitDone && typeof fit.proposeDimensions === 'function') {
        const proposed = fit.proposeDimensions();
        if (!proposed || (proposed.cols === term.cols && proposed.rows === term.rows)) {
          return;
        }
      }
      fit.fit();
      initialFitDone = true;
      const { rows, cols } = term;
      resizeWriter.resize(rows, cols);
    } catch (err) {
      console.error('terminal: fit failed', err);
    }
  }

  // React to output chunks accumulated in the store. An $effect fires whenever
  // the tab's pendingOutput array is mutated. Gated on `hydrated` so output that
  // arrives mid-hydrate stays queued for hydrate()'s ordered drain — see the
  // `hydrated` declaration for the ordering/dedup hazard this closes.
  $effect(() => {
    if (!hydrated) return;
    const tab = handle.tabs.find((t) => t.terminalID === terminalID);
    if (!tab || !term || tab.pendingOutput.length === 0) return;
    for (const chunk of handle.drainOutput(terminalID)) {
      term.write(chunk);
    }
  });

  // Follow the app palette. Writing term.options.theme applies live —
  // background, foreground, and ANSI palette swap in place.
  //
  // The theme is resolved BEFORE the `term` guard on purpose: `getXtermTheme`
  // is what reads the palette identity, so a tick that finds no terminal yet
  // must still register the dependency, or the pane that mounts next never
  // re-themes when a theme file changes under an unchanged mode.
  let lastPaletteIdentity = untrack(() => xtermPaletteIdentity(getResolvedTheme()));
  $effect(() => {
    const mode = getResolvedTheme();
    const identity = xtermPaletteIdentity(mode);
    const theme = getXtermTheme(mode);
    const identityChanged = identity !== lastPaletteIdentity;
    lastPaletteIdentity = identity;
    if (!term) return;
    const paletteChanged = !sameXtermTheme(term.options.theme, theme);
    if (paletteChanged) {
      term.options.theme = theme;
    }
    if (paletteChanged || identityChanged) {
      // Match grounds come from the same palette; repaint them with it.
      untrack(() => find?.restyle());
    }
  });

  // Follow the app font-size setting (the mod+/- zoom chords) live. Writing
  // options.fontSize re-measures the cell grid; the mount box hasn't changed,
  // so no ResizeObserver tick follows and the refit has to be requested here
  // (it also round-trips the new rows/cols to the PTY). buildTerminal read the
  // setting for the initial size, so a tick without a term registers only the
  // dependency.
  $effect(() => {
    const fontSize = getSettings().fontSize;
    if (!term || term.options.fontSize === fontSize) return;
    term.options.fontSize = fontSize;
    scheduleFit();
  });

  onMount(() => {
    hydrate();
  });

  onDestroy(() => {
    destroyed = true;
    detachResync?.();
    detachResync = null;
    dataDisposable?.dispose();
    dataDisposable = null;
    // Before the xterm goes: the release clears the provider's paint.
    find?.release();
    find = null;
    detachOutputSink?.();
    detachOutputSink = null;
    detachXterm?.();
    detachXterm = null;
    inputWriter.dispose();
    resizeWriter.dispose();
    resizeLife?.dispose();
    resizeLife = null;
    const activeBuilt = built;
    built = null;
    term = null;
    fit = null;
    paste = null;
    readClipboard = null;
    if (activeBuilt) {
      if (
        (activeBuilt.hasWebgl || activeBuilt.canRestoreWebgl)
        && hydrated
        && !handle.isReleased()
        && handle.hasTab(terminalID)
      ) {
        const threadID = handle.tabs.find((t) => t.terminalID === terminalID)?.summary.threadID ?? '';
        const backend = terminalBackend(terminalID) ?? threadMachine(threadID, null);
        activeBuilt.term.clearSelection();
        // Release WebGL2 BEFORE detaching so WebKit's reshape(0, 0) runs while
        // the canvas is still attached to the document tree.
        activeBuilt.releaseWebgl();
        activeBuilt.detachMount();
        parkWarmTerminal({ terminalID, handle, paneId, backend, built: activeBuilt });
      } else {
        activeBuilt.dispose();
      }
    }
  });

  export function focus() {
    if (destroyed) return;
    if (!term) {
      // hydrate() hasn't opened the terminal yet; its tail focuses on completion.
      pendingFocus = true;
      return;
    }
    // xterm attaches its helper textarea synchronously inside term.open(), and
    // that textarea is immediately focusable — it's hidden via opacity/offscreen
    // position, never display:none, so focus() is not gated on the first render.
    // A single call lands; no deferral or retry needed. (Verified against the
    // installed @xterm/xterm 6.0.0: Terminal.focus -> core.focus ->
    // this.textarea.focus(), guarded only by the textarea existing.)
    term.focus();
  }

  /** The element that holds the terminal's keyboard focus, once built. */
  export function focusTarget(): HTMLElement | null {
    return term?.textarea ?? null;
  }
</script>

<div class="flex-1 min-h-0 flex flex-col bg-terminal-bg" data-testid={`terminal-body-${terminalID}`}>
  {#if resyncError}
    <div
      class="flex items-center justify-between gap-2 border-b border-error/40 bg-error/10 px-2.5 py-1 text-xs text-error shrink-0"
      data-testid="terminal-resync-error"
      role="alert"
    >
      <span class="truncate">Terminal output could not resync after a connection gap: {resyncError}</span>
      <button
        type="button"
        class="shrink-0 rounded border border-error/50 px-2 py-0.5 text-[0.6875rem] font-medium hover:bg-error/20"
        data-testid="terminal-resync-retry"
        onclick={() => void resyncOutputAfterGap()}
      >
        Retry
      </button>
    </div>
  {/if}
  <div bind:this={mountEl} class="relative flex flex-1 min-h-0 flex-col bg-terminal-bg" {@attach terminalFocusRegion(paneId)}></div>
  {#if compact}
    <TerminalKeyRow onKey={pressKeyRow} {ctrlArmed} onToggleCtrl={toggleStickyCtrl} onPaste={pasteKeyRow} {findFocused} />
  {/if}
</div>
