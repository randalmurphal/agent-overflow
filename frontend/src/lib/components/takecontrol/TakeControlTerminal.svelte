<script lang="ts">
  // The take-control terminal surface: a live xterm mirror of a claude-tui
  // session's PTY. Output arrives out-of-band on the `provider:terminal_output`
  // event (the backend installs the fan-out sink on attach); input is gated on
  // the take-control lease so a read-only attach can't inject keystrokes. The
  // xterm construction (renderer, glyph + key handling) is shared with the
  // app terminal via terminalXterm.buildTerminal — only the I/O backend differs.
  //
  // The attach belongs to THIS connection. A second pane elsewhere attaches
  // alongside rather than displacing this one, its take-control request is
  // refused while this one holds the lease, and a socket that dies without
  // unmounting gives the lease back on its own — so the detach below is the
  // tidy path, not the only one.
  import { onMount, onDestroy, untrack } from 'svelte';
  import { createLifetime, type Lifetime } from '../../utils/lifetime';
  import Search from '@lucide/svelte/icons/search';
  import type { Terminal } from '@xterm/xterm';
  import type { FitAddon } from '@xterm/addon-fit';
  import Hand from '@lucide/svelte/icons/hand';
  import Eye from '@lucide/svelte/icons/eye';
  import {
    ProviderTerminalAttach,
    ProviderTerminalDetach,
    ProviderTerminalReplay,
    ProviderTerminalInput,
    ProviderTerminalResize,
    ProviderTerminalSetControl,
  } from '../../stores/bindings';
  import { getResolvedTheme } from '../../stores/themeMode.svelte';
  import { getSettings } from '../../stores/settings.svelte';
  import {
    decodeTerminalOutput,
    encodeTerminalInput,
    normalizeTerminalReplay,
    type TerminalOutputEventPayload,
  } from '../../types/terminal';
  import { getXtermTheme, sameXtermTheme, xtermPaletteIdentity } from '../terminal/terminalTheme';
  import { buildTerminal, type BuiltTerminal } from '../terminal/terminalXterm';
  import {
    createTerminalInputWriter,
    createTerminalResizeWriter,
  } from '../terminal/terminalIoQueue';
  import { terminalFocusRegion } from '../terminal/terminalFocusRegion';
  import { wailsEventOn } from '../../stores/wailsEvents';
  import { backendKeyForOrigin } from '../../transport/backends';
  import { threadMachine } from '../../stores/attachedBackends.svelte';
  import { onBackendStatusChange } from '../../stores/transportStatus.svelte';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import Icon from '../primitives/Icon.svelte';
  import Button from '../primitives/Button.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import PaneFindBar from '../panes/PaneFindBar.svelte';
  import { TERMINAL_FIND_OVERLAY_CLASS, registerTerminalFind, type TerminalFindRegistration } from '../terminal/terminalFind.svelte';
  import { isPaneFindBarFocused, isPaneFindOpen, openPaneFind } from '../../stores/paneFind.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';

  let { paneId, threadId }: { paneId: string; threadId: string } = $props();

  let mountEl: HTMLDivElement | undefined = $state();
  let built: BuiltTerminal | null = null;
  let term: Terminal | null = null;
  let fit: FitAddon | null = null;
  let initialFitDone = false;
  // Owns the mount's ResizeObserver from attach until teardown.
  let resizeLife: Lifetime | null = null;
  let dataDisposable: { dispose(): void } | null = null;
  let cancelOutput: (() => void) | null = null;
  let cancelGap: (() => void) | null = null;
  let cancelStatus: (() => void) | null = null;
  let initialHydrateDone = false;
  let gapResyncRunning = false;
  let gapResyncQueued = false;
  let sawDisconnect = false;
  let reattachNeeded = false;
  // The terminalID returned by the current ProviderTerminalAttach, so chunks
  // from a superseded PTY (with high sequence numbers) cannot land on a
  // replacement PTY after reconnect.
  let activeTerminalId: string | null = null;
  // The mirror's find, registered under this pane once the replay is parsed.
  let find: TerminalFindRegistration | null = null;
  // True once find is registered: the find button needs it.
  let termReady = $state(false);
  let destroyed = false;

  // The human take-control lease. Read-only by default: keystrokes are swallowed
  // until the user acquires control, so AO's programmatic Send and the human
  // never drive the PTY at once.
  let controlHeld = $state(false);
  let controlTransitionPending = $state(false);
  let attaching = $state(true);
  let attachError = $state<string | null>(null);
  let replayError = $state<string | null>(null);

  const inputWriter = createTerminalInputWriter(
    (data) => ProviderTerminalInput(threadId, encodeTerminalInput(data)),
    (err) => console.error('take-control: ProviderTerminalInput failed', err),
  );
  const resizeWriter = createTerminalResizeWriter(
    (rows, cols) => ProviderTerminalResize(threadId, rows, cols),
    (err) => console.error('take-control: ProviderTerminalResize failed', err),
  );

  // Output buffered during the replay round-trip, drained in order afterward.
  // Mirrors TerminalBody's replay/drain hazard: chunks that land mid-hydrate
  // must wait for the replay frame to be written first, then dedupe against the
  // replay watermark so a chunk already in the replay isn't written twice. The
  // sequence is kept with each chunk because the backend ring keeps buffering
  // across attach — events in the attach→replay window appear in BOTH the live
  // stream AND the replay snapshot, so the drain must drop those at/under the
  // watermark (the arrival-time guard can't, since replayThrough is still 0 then).
  const MAX_PENDING_BYTES = 1_000_000;
  let hydrated = false;
  const pendingOutput: Array<{ terminalID: string; sequence: number; bytes: Uint8Array }> = [];
  let pendingOutputBytes = 0;
  let pendingEvictedMaxSeq = 0;
  let replayThrough = 0;

  function pushPendingOutput(terminalID: string, sequence: number, bytes: Uint8Array): void {
    pendingOutput.push({ terminalID, sequence, bytes });
    pendingOutputBytes += bytes.length;
    while (pendingOutputBytes > MAX_PENDING_BYTES && pendingOutput.length > 1) {
      const dropped = pendingOutput.shift()!;
      pendingOutputBytes -= dropped.bytes.length;
      if ((activeTerminalId === null || dropped.terminalID === activeTerminalId) && dropped.sequence > pendingEvictedMaxSeq) {
        pendingEvictedMaxSeq = dropped.sequence;
      }
    }
  }

  function discardPendingOutput(): void {
    pendingOutput.splice(0);
    pendingOutputBytes = 0;
    pendingEvictedMaxSeq = 0;
  }

  function drainPendingForActiveTerminal(): Array<{ terminalID: string; sequence: number; bytes: Uint8Array }> {
    const drained = pendingOutput.splice(0);
    pendingOutputBytes = 0;
    pendingEvictedMaxSeq = 0;
    return drained.filter(
      (chunk) =>
        (activeTerminalId === null || chunk.terminalID === activeTerminalId)
        && chunk.sequence > replayThrough,
    );
  }

  function writeInput(data: string): void {
    // Read-only attach, mid-resync flush/reset, or frozen display after replay
    // failure: drop keystrokes rather than forwarding blind input to a live PTY.
    if (!controlHeld || destroyed || !hydrated || replayError !== null) return;
    inputWriter.write(data);
  }

  function flushXtermWrites(target: Terminal): Promise<void> {
    return new Promise<void>((resolve) => {
      target.write('', resolve);
    });
  }

  function handleOutput(payload: TerminalOutputEventPayload): void {
    if (payload.threadID !== threadId) return;
    // Once hydrated, ignore chunks from superseded PTYs or covered by replay.
    // While hydrating or resyncing, buffer with terminalID so chunks are
    // filtered against the active PTY and fresh replay watermark afterward.
    if (hydrated) {
      if (activeTerminalId !== null && payload.terminalID !== activeTerminalId) return;
      if (payload.sequence <= replayThrough) return;
    }
    // Decode defensively so one malformed chunk can't throw out of the event
    // callback and strand the live stream (the replay path is already guarded).
    let bytes: Uint8Array;
    try {
      bytes = decodeTerminalOutput(payload.data);
    } catch (err) {
      console.error('take-control: decode output chunk failed', err);
      return;
    }
    if (!hydrated) {
      pushPendingOutput(payload.terminalID, payload.sequence, bytes);
      return;
    }
    if (term && !destroyed) term.write(bytes);
  }

  function failReattach(err: unknown): void {
    attachError = errString(err);
    controlHeld = false;
    termReady = false;
    cancelOutput?.();
    cancelOutput = null;
    cancelGap?.();
    cancelGap = null;
    cancelStatus?.();
    cancelStatus = null;
    dataDisposable?.dispose();
    dataDisposable = null;
    find?.release();
    find = null;
    resizeLife?.dispose();
    resizeLife = null;
    built?.dispose();
    built = null;
    term = null;
    fit = null;
  }

  async function resyncOutputAfterGap(): Promise<void> {
    if (destroyed || !term) return;
    if (!initialHydrateDone || gapResyncRunning) {
      gapResyncQueued = true;
      return;
    }
    const MAX_EVICTION_RETRIES = 3;
    let evictionRetries = 0;
    let retryForceReset = false;
    gapResyncRunning = true;
    try {
      do {
        gapResyncQueued = false;
        hydrated = false;
        const needsReattach = reattachNeeded;
        reattachNeeded = false;
        let forceReset = retryForceReset || replayError !== null;
        retryForceReset = false;
        if (needsReattach) {
          try {
            const handle = await ProviderTerminalAttach(threadId);
            if (destroyed || !term) return;
            if (handle.terminalID && handle.terminalID !== activeTerminalId) {
              activeTerminalId = handle.terminalID;
              replayThrough = 0;
              pendingEvictedMaxSeq = 0;
            }
            const cols = handle.summary.cols ?? 0;
            const rows = handle.summary.rows ?? 0;
            if (cols > 0 && rows > 0 && (cols !== term.cols || rows !== term.rows)) {
              try {
                term.resize(cols, rows);
              } catch (err) {
                console.error('take-control: pre-reattach resize failed', err);
              }
            }
            forceReset = true;
          } catch (err) {
            if (!destroyed) failReattach(err);
            return;
          }
        }
        let replay: ReturnType<typeof normalizeTerminalReplay>;
        try {
          replay = normalizeTerminalReplay(await ProviderTerminalReplay(threadId));
        } catch (err) {
          console.error('take-control: ProviderTerminalReplay after gap failed', err);
          if (!destroyed) replayError = errString(err);
          return;
        }
        if (destroyed || !term) return;
        replayError = null;
        const needsReset =
          forceReset
          || replay.throughSequence !== replayThrough
          || pendingEvictedMaxSeq > replay.throughSequence;
        if (needsReset) {
          // Wait for xterm's async parser to finish any writes queued before
          // hydrated became false so reset() runs strictly in stream order.
          await flushXtermWrites(term);
          if (destroyed || !term) return;
          if (pendingEvictedMaxSeq > replay.throughSequence) {
            discardPendingOutput();
            evictionRetries += 1;
            if (evictionRetries > MAX_EVICTION_RETRIES) {
              if (!destroyed) replayError = 'Terminal output overflowed during resync.';
              return;
            }
            retryForceReset = true;
            gapResyncQueued = true;
            continue;
          }
          term.reset();
          if (replay.data) {
            term.write(decodeTerminalOutput(replay.data));
          }
          replayThrough = replay.throughSequence;
          if (forceReset) scheduleFit();
        } else if (pendingEvictedMaxSeq > replayThrough) {
          discardPendingOutput();
          evictionRetries += 1;
          if (evictionRetries > MAX_EVICTION_RETRIES) {
            if (!destroyed) replayError = 'Terminal output overflowed during resync.';
            return;
          }
          retryForceReset = true;
          gapResyncQueued = true;
          continue;
        }
        if (destroyed || !term) return;
        for (const chunk of drainPendingForActiveTerminal()) {
          try {
            term.write(chunk.bytes);
          } catch (err) {
            console.error('take-control: write during gap drain failed', err);
          }
        }
        hydrated = true;
      } while ((gapResyncQueued || reattachNeeded) && !destroyed && term);
    } finally {
      gapResyncRunning = false;
      if (!destroyed && term && replayError === null) hydrated = true;
    }
  }

  async function hydrate(): Promise<void> {
    if (!mountEl || destroyed) return;

    // Subscribe to output BEFORE attaching so no chunk is missed between the
    // backend installing its fan-out sink (on attach) and our handler existing.
    cancelOutput = wailsEventOn(
      'provider:terminal_output',
      handleOutput,
    );
    cancelGap = wailsEventOn('transport:gap', (gap, origin) => {
      if (gap.channel !== 'provider:terminal_output') return;
      if (backendKeyForOrigin(origin.backendId) !== threadMachine(threadId, null)) return;
      void resyncOutputAfterGap();
    });
    // The server releases connection-bound attachments and take-control leases
    // on socket close (app_claudetui_terminal.go releaseProviderTerminalsFor).
    // Clear the local control indicator immediately on disconnect and reattach
    // read-only once the connection returns.
    cancelStatus = onBackendStatusChange((backend, next) => {
      if (destroyed) return;
      if (backend !== threadMachine(threadId, null)) return;
      if (next.status !== 'connected') {
        sawDisconnect = true;
        controlHeld = false;
        return;
      }
      if (!sawDisconnect) return;
      sawDisconnect = false;
      reattachNeeded = true;
      void resyncOutputAfterGap();
    });

    let summary: { cols: number; rows: number } | null = null;
    try {
      const handle = await ProviderTerminalAttach(threadId);
      activeTerminalId = handle.terminalID || null;
      // SessionSummary.cols/rows are optional on the wire; 0 falls through the
      // `> 0` guard below to leave xterm at its default until the first fit().
      summary = { cols: handle.summary.cols ?? 0, rows: handle.summary.rows ?? 0 };
    } catch (err) {
      attaching = false;
      attachError = errString(err);
      cancelOutput?.();
      cancelOutput = null;
      cancelGap?.();
      cancelGap = null;
      cancelStatus?.();
      cancelStatus = null;
      return;
    }
    if (destroyed) return;
    attaching = false;

    // A paste whose clipboard read outlived the xterm's focus never reaches
    // the PTY from the find bar.
    const activeBuilt = buildTerminal(mountEl, {
      onInput: writeInput,
      isDisposed: () => destroyed,
      acceptsPaste: () => !isPaneFindBarFocused(paneId),
    });
    built = activeBuilt;
    term = activeBuilt.term;
    fit = activeBuilt.fit;

    // Size to the width the provider last drew at BEFORE writing the replay, so
    // the frame's cursor/erase escapes land against the right grid (same
    // reasoning as TerminalBody — a same-size reopen never triggers a SIGWINCH
    // to heal a mis-sized frame).
    if (summary && summary.cols > 0 && summary.rows > 0) {
      try {
        term.resize(summary.cols, summary.rows);
      } catch (err) {
        console.error('take-control: pre-replay resize failed', err);
      }
    }

    // Find registers once the last of these writes is parsed (TerminalBody).
    let wrote = false;
    try {
      const replay = normalizeTerminalReplay(await ProviderTerminalReplay(threadId));
      if (destroyed || !term) return;
      if (replay.data) {
        term.write(decodeTerminalOutput(replay.data));
        wrote = true;
      }
      replayThrough = replay.throughSequence;
    } catch (err) {
      console.error('take-control: ProviderTerminalReplay failed', err);
      if (!destroyed) replayError = errString(err);
    }

    if (destroyed || !term) return;

    if (replayError === null) {
      // Drain output buffered during the await, after the replay so dedup by the
      // watermark and terminalID holds. If pending output evicted chunks past the
      // replay watermark, discard the discontinuous tail and run an immediate resync.
      if (pendingEvictedMaxSeq > replayThrough) {
        discardPendingOutput();
        gapResyncQueued = true;
      } else {
        for (const chunk of drainPendingForActiveTerminal()) {
          try {
            term.write(chunk.bytes);
            wrote = true;
          } catch (err) {
            console.error('take-control: write during hydrate drain failed', err);
          }
        }
      }
      hydrated = true;
    }
    initialHydrateDone = true;
    if (replayError === null && (gapResyncQueued || reattachNeeded)) {
      void resyncOutputAfterGap();
    }

    // As in TerminalBody: find registers a frame after the grid is fitted
    // to the parsed buffer, so a restored search keeps its match in view.
    const registerFind = () => {
      if (destroyed) return;
      find = registerTerminalFind(paneId, activeBuilt);
      termReady = true;
    };
    const fitThenRegister = () => {
      requestAnimationFrame(() => {
        fitNow();
        requestAnimationFrame(registerFind);
      });
    };
    if (wrote) term.write('', fitThenRegister);
    else fitThenRegister();
    dataDisposable = term.onData(writeInput);
    attachResizeObserver();
  }

  function attachResizeObserver(): void {
    if (!mountEl || resizeLife) return;
    resizeLife = createLifetime();
    resizeLife.observe(new ResizeObserver(() => scheduleFit()), mountEl);
  }

  let fitPending = false;
  function scheduleFit(): void {
    if (fitPending || destroyed) return;
    fitPending = true;
    requestAnimationFrame(() => {
      fitPending = false;
      fitNow();
    });
  }

  function fitNow(): void {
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
      console.error('take-control: fit failed', err);
    }
  }

  // Follow the app palette live — mode flips AND theme-file edits, since
  // `getXtermTheme` reads the palette identity. Resolved before the `term`
  // guard so the dependency is registered even on a tick with no terminal.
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
      untrack(() => find?.restyle());
    }
  });

  // Follow the app font-size setting (the mod+/- zoom chords) live; same
  // shape as TerminalBody — the mount box doesn't change, so the refit (and
  // its PTY resize) has to be requested here.
  $effect(() => {
    const fontSize = getSettings().fontSize;
    if (!term || term.options.fontSize === fontSize) return;
    term.options.fontSize = fontSize;
    scheduleFit();
  });

  async function toggleControl(): Promise<void> {
    if (controlTransitionPending) return;
    controlTransitionPending = true;
    const next = !controlHeld;
    const releasing = !next;
    try {
      if (releasing) {
        // Close the local gate before waiting: the transport executes unrelated
        // RPCs concurrently, so the lease-release call must not overtake an
        // earlier input write or accept more keystrokes while that write drains.
        controlHeld = false;
        await inputWriter.idle();
        if (destroyed) return;
      }
      await ProviderTerminalSetControl(threadId, next);
      if (destroyed) {
        // Detach normally releases the lease, but an acquire RPC that was
        // already in flight can complete after detach and re-establish it.
        // Issue a compensating release after that response so false is the
        // deterministic final backend state for an unmounted pane.
        if (next) {
          try {
            await ProviderTerminalSetControl(threadId, false);
          } catch (err) {
            console.error('take-control: late lease release failed', err);
          }
        }
        return;
      }
      controlHeld = next;
      if (next) term?.focus();
    } catch (err) {
      if (destroyed) {
        console.error('take-control: control transition failed after destroy', err);
      } else {
        if (releasing && !sawDisconnect) controlHeld = true;
        addErrorToast(`Take control failed: ${errString(err)}`, err);
      }
    } finally {
      controlTransitionPending = false;
    }
  }

  // A close from the bar returns focus to the mirror (the bar's fallback).
  function openFind(): void {
    openPaneFind(paneId);
  }

  // Under compact the open bar sits over the header row.
  const headerCovered = $derived(isCompactLayout() && isPaneFindOpen(paneId));

  onMount(() => {
    void hydrate();
  });

  onDestroy(() => {
    destroyed = true;
    cancelOutput?.();
    cancelOutput = null;
    cancelGap?.();
    cancelGap = null;
    cancelStatus?.();
    cancelStatus = null;
    // Detach releases this connection's take-control lease and drops it from
    // the output fan-out in one call. Another pane attached to the same
    // session keeps both.
    ProviderTerminalDetach(threadId).catch((err) => {
      console.error('take-control: ProviderTerminalDetach failed', err);
    });
    dataDisposable?.dispose();
    dataDisposable = null;
    find?.release();
    find = null;
    inputWriter.dispose();
    resizeWriter.dispose();
    resizeLife?.dispose();
    resizeLife = null;
    built?.dispose();
    built = null;
    term = null;
    fit = null;
  });
</script>

<div class="relative flex h-full min-h-0 flex-col bg-terminal-bg" data-testid={`take-control-terminal-${paneId}`}>
  <!-- Under compact the open find bar covers this row, which takes no taps
       or focus until it closes. -->
  <div
    class="flex items-center gap-2 px-2 py-1 border-b border-border-subtle/70 shrink-0"
    data-thread-id={threadId}
    data-testid="take-control-header"
    inert={headerCovered}
  >
    <Button
      variant={controlHeld ? 'primary' : 'secondary'}
      size="xs"
      pressed={controlHeld}
      ariaLabel={controlHeld ? 'Release control' : 'Take control'}
      title={controlHeld
        ? 'Release control — return the terminal to read-only'
        : 'Take control — drive the live Claude TUI'}
      onclick={() => void toggleControl()}
      disabled={attaching || attachError !== null || controlTransitionPending}
    >
      {#snippet leading()}
        <Icon icon={controlHeld ? Hand : Eye} size={12} strokeWidth={2} />
      {/snippet}
      {#snippet children()}{controlHeld ? 'Control' : 'Read-only'}{/snippet}
    </Button>
    <span class="text-[0.6875rem] text-fg-muted">
      {#if attaching}Attaching…{:else if controlHeld}You are driving the terminal{:else}Live mirror{/if}
    </span>
    {#if termReady}
      <!-- mod+f inside the focused xterm is the TUI's; this is the find entry there. -->
      <div class="ml-auto">
        <IconButton size="sm" label="Find in Terminal" testId="take-control-find" onClick={openFind}>
          {#snippet children()}<Icon icon={Search} size={13} />{/snippet}
        </IconButton>
      </div>
    {/if}
  </div>

  {#if attachError}
    <div class="flex flex-1 min-h-0 items-center justify-center px-4 text-center text-sm text-error">
      Could not attach to the Claude TUI session: {attachError}
    </div>
  {:else}
    {#if replayError}
      <div
        class="flex items-center justify-between gap-2 border-b border-error/40 bg-error/10 px-2.5 py-1 text-xs text-error shrink-0"
        data-testid="take-control-replay-error"
        role="alert"
      >
        <span class="truncate">Could not sync terminal output: {replayError}</span>
        <button
          type="button"
          class="shrink-0 rounded border border-error/50 px-2 py-0.5 text-[0.6875rem] font-medium hover:bg-error/20"
          data-testid="take-control-replay-retry"
          onclick={() => void resyncOutputAfterGap()}
        >
          Retry
        </button>
      </div>
    {/if}
    <!-- Static under compact, so the bar places against the root and covers
         the header row there. -->
    <div class="relative compact:static flex flex-1 min-h-0 min-w-0 flex-col" data-terminal-find-host>
      <div
        bind:this={mountEl}
        class="relative flex flex-1 min-h-0 flex-col bg-terminal-bg"
        data-testid="take-control-mount"
        {@attach terminalFocusRegion(paneId)}
      ></div>
      <!-- The bar floats over the grid (over the header row under compact),
           so opening it changes neither the mirror's rows nor the PTY's
           size. Focus in it is focus in the terminal (terminalFocusRegion). -->
      <div class={TERMINAL_FIND_OVERLAY_CLASS} data-terminal-find-overlay {@attach terminalFocusRegion(paneId)}>
        <PaneFindBar {paneId} title="Claude TUI terminal" floating fallbackFocus={() => term?.textarea ?? null} />
      </div>
    </div>
  {/if}
</div>
