<script module lang="ts">
  import type { Command as PaletteCommand } from '../../stores/commandRegistry.svelte';

  const CLOSED_COMMANDS: PaletteCommand[] = [];
  const CLOSED_RESULTS: PaletteRow[] = [];

  interface PaletteRow {
    command: PaletteCommand;
    shortcut: string | null;
    indices: number[];
  }
</script>

<script lang="ts">
  import { isLocalEnter } from '../../utils/localEnter';
  // Command palette. Routes backdrop + focus-trap + Escape + role=dialog
  // through the Modal primitive (top-aligned, no body padding, no
  // default header) so we don't reimplement any of that here. The
  // custom header snippet renders the search input instead of the
  // default title chrome, and the body is the filtered results list.

  import { tick, untrack } from 'svelte';
  import { closePalette, isPaletteOpen } from '../../stores/palette.svelte';
  import { offeredCommands, type CommandContext } from '../../stores/commandRegistry.svelte';
  import { fuzzyFilter } from '../../utils/fuzzy';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { chordHintForCommand } from '../../stores/keybindings.svelte';
  import { PICKER_TOGGLE_INPUT_EVENT } from '../../stores/eventNames';
  import Modal from '../primitives/Modal.svelte';
  import PaletteResultRow from './PaletteResultRow.svelte';

  let {
    context,
    contextForPane,
  }: {
    context: CommandContext | null;
    contextForPane?: (paneId: string) => CommandContext | null;
  } = $props();

  let inputEl: HTMLInputElement | undefined = $state(undefined);
  let listEl: HTMLDivElement | undefined = $state(undefined);

  let open = $derived(isPaletteOpen());
  // Every opening starts with an empty query on the first row, aimed at
  // the pane focused when it opened. The list root carries
  // `data-autofocus`, so Modal's focus trap focuses it and plain j/k
  // navigates immediately; mod+/ toggles focus to the input for filtering.
  let query = $derived.by(() => (void open, ''));
  let rawActiveIndex = $derived.by(() => (void open, 0));
  const targetPaneId = $derived(open ? untrack(() => context?.paneId ?? null) : null);

  $effect(() => {
    if (!open || typeof window === 'undefined') return;
    const handler = (): void => {
      if (document.activeElement === inputEl) {
        listEl?.focus();
      } else {
        inputEl?.focus();
        inputEl?.select();
      }
    };
    window.addEventListener(PICKER_TOGGLE_INPUT_EVENT, handler);
    return () => window.removeEventListener(PICKER_TOGGLE_INPUT_EVENT, handler);
  });

  let activeContext = $derived(
    open
      ? targetPaneId && contextForPane
        ? contextForPane(targetPaneId)
        : context
      : null,
  );
  let allCommands = $derived(
    activeContext ? offeredCommands(activeContext) : CLOSED_COMMANDS,
  );

  let results: PaletteRow[] = $derived.by(() => {
    if (!open) return CLOSED_RESULTS;
    const candidates = allCommands.map((cmd) => ({ item: cmd, text: cmd.label }));
    const matches = fuzzyFilter(query.trim(), candidates);
    return matches.map((m) => ({
      command: m.item,
      shortcut: chordHintForCommand(m.item.id),
      indices: m.indices,
    }));
  });

  // The highlighted row, kept on the last row while the results are shorter.
  const activeIndex = $derived(Math.min(rawActiveIndex, Math.max(0, results.length - 1)));

  // Typing keeps the highlight where the filtered results moved it, so a
  // query that shrinks the results and then widens them again leaves it on
  // the row it was clamped to.
  function setQuery(next: string): void {
    query = next;
    rawActiveIndex = activeIndex;
  }

  // Shared input + list keydown handler. j/k aliases (no modifier) are
  // wired in handleListKeydown only — they'd otherwise type into the
  // input. mod+/ is owned by the global keybindings (picker.toggleInput).
  function navOrActivate(ev: KeyboardEvent): boolean {
    if (ev.key === 'ArrowDown') {
      ev.preventDefault();
      if (results.length === 0) return true;
      rawActiveIndex = (activeIndex + 1) % results.length;
      scrollActiveIntoView();
      return true;
    }
    if (ev.key === 'ArrowUp') {
      ev.preventDefault();
      if (results.length === 0) return true;
      rawActiveIndex = (activeIndex - 1 + results.length) % results.length;
      scrollActiveIntoView();
      return true;
    }
    if (ev.key === 'Home') {
      ev.preventDefault();
      rawActiveIndex = 0;
      scrollActiveIntoView();
      return true;
    }
    if (ev.key === 'End') {
      ev.preventDefault();
      rawActiveIndex = Math.max(0, results.length - 1);
      scrollActiveIntoView();
      return true;
    }
    if (isLocalEnter(ev)) {
      // Mid-IME-composition Enter confirms the candidate in the filter input;
      // running the highlighted command would act on a half-typed query.
      if (isImeComposingEvent(ev)) return false;
      ev.preventDefault();
      executeActive();
      return true;
    }
    return false;
  }

  function handleInputKeydown(ev: KeyboardEvent): void {
    navOrActivate(ev);
  }

  function handleListKeydown(ev: KeyboardEvent): void {
    if (navOrActivate(ev)) return;
    if (ev.ctrlKey || ev.metaKey || ev.altKey || ev.shiftKey) return;
    if (ev.key === 'j') {
      ev.preventDefault();
      if (results.length === 0) return;
      rawActiveIndex = (activeIndex + 1) % results.length;
      scrollActiveIntoView();
      return;
    }
    if (ev.key === 'k') {
      ev.preventDefault();
      if (results.length === 0) return;
      rawActiveIndex = (activeIndex - 1 + results.length) % results.length;
      scrollActiveIntoView();
    }
  }

  function scrollActiveIntoView(): void {
    tick().then(() => {
      const active = results[activeIndex];
      if (!active || !listEl) return;
      const el = listEl.querySelector<HTMLElement>(`#palette-option-${cssEscape(active.command.id)}`);
      el?.scrollIntoView({ block: 'nearest' });
    });
  }

  function cssEscape(value: string): string {
    if (typeof CSS !== 'undefined' && typeof CSS.escape === 'function') return CSS.escape(value);
    return value.replace(/[^a-zA-Z0-9_-]/g, '\\$&');
  }

  function executeActive(): void {
    const row = results[activeIndex];
    if (!row) return;
    const capturedContext = activeContext;
    if (!capturedContext) {
      closePalette();
      return;
    }
    closePalette();
    // Run after close so the palette stops capturing focus before the
    // command mutates the app (e.g. opening settings).
    queueMicrotask(() => {
      void Promise.resolve(row.command.run(capturedContext)).catch((err) => {
        console.error(`command ${row.command.id} failed:`, err);
      });
    });
  }

  let activeId = $derived(results[activeIndex]?.command.id);
</script>

<Modal
  {open}
  onClose={closePalette}
  ariaLabel="Command palette"
  width="md"
  padding="none"
  align="top"
>
  {#snippet header()}
    <div class="px-4 pt-3.5 pb-2 border-b border-border-subtle">
      <input
        bind:this={inputEl}
        bind:value={() => query, setQuery}
        onkeydown={handleInputKeydown}
        type="text"
        role="combobox"
        aria-expanded="true"
        aria-controls="palette-listbox"
        aria-autocomplete="list"
        aria-activedescendant={activeId ? `palette-option-${activeId}` : undefined}
        placeholder="Type a command…"
        class="w-full bg-transparent text-[0.9375rem] text-fg placeholder:text-fg-hint outline-none"
        data-testid="command-palette-input"
      />
    </div>
  {/snippet}
  {#snippet children()}
    <div
      bind:this={listEl}
      data-autofocus
      role="listbox"
      id="palette-listbox"
      class="max-h-[360px] overflow-y-auto py-1 focus:outline-none"
      aria-label="Commands"
      tabindex={-1}
      onkeydown={handleListKeydown}
    >
      {#each results as row, idx (row.command.id)}
        <PaletteResultRow
          command={row.command}
          shortcut={row.shortcut}
          selected={idx === activeIndex}
          matchIndices={row.indices}
          onMouseEnter={() => (rawActiveIndex = idx)}
          onClick={() => {
            rawActiveIndex = idx;
            executeActive();
          }}
        />
      {/each}
      {#if results.length === 0}
        <div class="px-4 py-6 text-center text-[0.8125rem] text-fg-subtle" data-testid="command-palette-empty">
          No commands match "{query}".
        </div>
      {/if}
    </div>
  {/snippet}
</Modal>
