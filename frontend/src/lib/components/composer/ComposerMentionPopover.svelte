<script lang="ts">
  import type { BackendKey } from '../../transport/backendKey';
  // Mention-search popover anchored to the textarea. Uses the Popover
  // primitive (which portals to document.body) so it escapes the
  // composer card's `overflow-hidden` clip and any other containing-
  // block ancestor — see Popover.svelte for the CSS-spec explanation.

  import type { WorkspaceFile } from '../../types/workspaceFile';
  import { createActiveOptionReveal } from './popoverOptionReveal';
  import Popover from '../primitives/Popover.svelte';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import EditorLink from '../common/EditorLink.svelte';

  interface Props {
    backend: BackendKey;
    anchor?: HTMLElement | undefined;
    open: boolean;
    query: string;
    results: WorkspaceFile[];
    activeIndex: number;
    loading?: boolean;
    /** Why the last search failed; shown in place of the result list. */
    error?: string;
    /** Absolute base for resolving the workspace-relative file.path when
     *  the user hits the editor-link affordance. */
    workspacePath?: string;
    onSelect: (file: WorkspaceFile) => void;
    onHover?: (index: number) => void;
    onClose?: (reason?: PopoverCloseReason) => void;
  }

  let { backend,
    anchor,
    open,
    query,
    results,
    activeIndex,
    loading = false,
    error = '',
    workspacePath = '',
    onSelect,
    onHover,
    onClose = () => {},
  }: Props = $props();

  // Set while the list is mounted (it mounts with `open`). The effect below
  // runs after the Popover's attachments have portaled and positioned it.
  let listEl: HTMLElement | undefined;
  function holdList(node: HTMLElement): () => void {
    listEl = node;
    return () => {
      if (listEl === node) listEl = undefined;
    };
  }
  const reveal = createActiveOptionReveal();
  $effect(() => {
    // `results` is a dependency on purpose: a new result set can leave the
    // index unchanged while a different row becomes the active one.
    void results;
    reveal.sync(activeIndex, open ? listEl : undefined);
  });
</script>

<Popover {anchor} {open} {onClose} placement="top-start" role="listbox" ariaLabel="Workspace File Mentions">
  {#snippet children()}
    <div
      {@attach holdList}
      class="w-[22rem] max-h-72 overflow-y-auto rounded-[var(--radius-control)] border border-border-subtle bg-surface-1 shadow-menu"
      data-testid="mention-popover"
    >
      <div class="border-b border-border-subtle px-3 py-1.5 text-[0.6875rem] text-fg-subtle">
        {#if loading}
          Searching…
        {:else if error}
          Workspace search failed
        {:else if query}
          Files matching "{query}" · {results.length} result{results.length === 1 ? '' : 's'}
        {:else}
          Start typing to filter workspace files
        {/if}
      </div>

      {#if error && !loading}
        <div class="px-3 py-3 text-[0.75rem] text-error" data-testid="mention-error">{error}</div>
      {:else if results.length === 0 && !loading}
        <div class="px-3 py-3 text-[0.75rem] text-fg-subtle">No matches. Escape to close.</div>
      {:else}
        <ul class="py-1">
          {#each results as file, index (file.path)}
            {@const active = index === activeIndex}
            <li class="group/mention relative flex items-stretch">
              <button
                type="button"
                role="option"
                aria-selected={active}
                class="flex w-full items-center justify-between gap-3 px-3 py-1.5 pr-9 text-left text-[0.8125rem] focus-visible:outline-none transition-colors"
                class:bg-accent={active}
                class:text-surface-0={active}
                data-testid="mention-option"
                onclick={() => onSelect(file)}
                onmousemove={() => {
                  reveal.hovered(index);
                  onHover?.(index);
                }}
              >
                <span class="truncate" title={file.path}>{file.path}</span>
                <span class="text-[0.625rem] text-fg-hint shrink-0">
                  {file.kind === 'directory' ? 'dir' : 'file'}
                </span>
              </button>
              <!--
                Secondary affordance: hover-revealed icon that opens the
                file in the user's editor without inserting it into the
                composer. The primary action (insert into composer)
                stays the row click.
              -->
              <div class="absolute right-2 top-1/2 -translate-y-1/2 opacity-0 group-hover/mention:opacity-100 transition-opacity">
                <EditorLink {backend} path={file.path} {workspacePath} asIcon stopPropagation />
              </div>
            </li>
          {/each}
        </ul>
      {/if}
    </div>
  {/snippet}
</Popover>
