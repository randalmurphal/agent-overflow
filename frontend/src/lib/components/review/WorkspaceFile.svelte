<script lang="ts">
  import X from '@lucide/svelte/icons/x';
  import MessageSquarePlus from '@lucide/svelte/icons/message-square-plus';
  import { ReadWorkspaceText } from '../../stores/bindings';
  import { withBackendTarget } from '../../transport/backends';
  import { getComposerDraftForPane } from '../../stores/composerDraftRegistry.svelte';
  import { revealPane } from '../../stores/panes.svelte';
  import type { PanelContext } from '../../stores/panelContext.svelte';
  import type { FileLocation } from '../../types/fileLocation';
  import type { WorkspaceRef } from '../../types/git';
  import { clamp } from '../../utils/math';
  import { normalizePathSegments } from '../../utils/path';
  import { errString } from '../../utils/errors';
  import EditorLink from '../common/EditorLink.svelte';
  import Icon from '../primitives/Icon.svelte';
  import ChatMarkdown from '../chat/ChatMarkdown.svelte';

  let { ctx, file, workspace, onReview, onClose }: {
    ctx: PanelContext; file: FileLocation; workspace: WorkspaceRef; onReview: () => void; onClose: () => void;
  } = $props();

  const markdown = $derived(/\.(?:md|markdown|mdown)$/i.test(file.path));
  let source = $state(false);
  let line = $state(0);
  let text = $state('');
  let error = $state('');
  let loaded = $state(false);

  const draft = $derived(getComposerDraftForPane(ctx.paneId));
  const root = $derived(workspace.workspacePath || ctx.workspacePath || '');
  const absolute = $derived.by(() => {
    const raw = file.path.startsWith('/') ? file.path : [file.workspacePath || root, file.path].join('/');
    return '/' + normalizePathSegments(raw.split('/')).join('/');
  });
  const directory = $derived(absolute.slice(0, absolute.lastIndexOf('/')));
  const name = $derived(absolute.startsWith(root + '/') ? absolute.slice(root.length + 1) : absolute);
  const rendered = $derived(markdown && !source && text.length <= 128 * 1024);

  // One native selection across the whole file, even when it has thousands
  // of lines. Only the selected line needs a separate element.
  const offsets = $derived.by(() => {
    const starts = [0];
    for (let i = 0; i < text.length - 1; i++) if (text[i] === '\n') starts.push(i + 1);
    return starts;
  });
  const numbers = $derived(offsets.map((_, index) => index + 1).join('\n'));
  const start = $derived(offsets[line - 1] ?? 0);
  const end = $derived(offsets[line] ?? text.length);

  $effect(() => {
    let active = true;
    const requested = file.line;
    const read = withBackendTarget(file.backend, () => ReadWorkspaceText(workspace, absolute));
    read.then(value => {
      if (!active) return;
      text = value.replace(/\r\n/g, '\n');
      line = Math.max(1, Math.min(requested, offsets.length));
      source = requested > 0;
      loaded = true;
    }, err => { if (active) error = errString(err); });
    return () => { active = false; };
  });

  let viewer: HTMLElement;
  function centerLocation(marker: HTMLElement): void {
    if (file.line <= 0) return;
    const view = viewer.getBoundingClientRect();
    const line = marker.getBoundingClientRect();
    const top = line.top - view.top + (line.height - viewer.clientHeight) / 2;
    const start = line.left - view.left;
    const end = line.right - view.left - viewer.clientWidth;
    // Expose the nearest edge within the file, leaving the pane strip alone.
    viewer.scrollTo({
      top: viewer.scrollTop + top,
      left: viewer.scrollLeft + clamp(0, Math.min(start, end), Math.max(start, end)),
      behavior: 'instant',
    });
  }

  function selectLine(event: MouseEvent): void {
    if (!(event.currentTarget instanceof HTMLElement) || !event.detail) return;
    const height = parseFloat(getComputedStyle(event.currentTarget).lineHeight);
    line = Math.min(offsets.length, Math.floor(event.offsetY / height) + 1);
  }

  function comment(): void {
    if (!draft || draft.hydrating || draft.threadId !== ctx.threadId) return;
    const ref = rendered ? name : `${name}:${line}`;
    draft.setContent(`${draft.content}${draft.content ? '\n' : ''}${ref} `);
    revealPane(ctx.paneId);
  }
</script>

<header class="pane-titlebar flex h-10 shrink-0 items-center gap-2 border-b border-border px-3 text-xs">
  <button type="button" class="text-fg-muted hover:text-fg" onclick={onReview}>Review</button>
  <span class="text-fg-subtle">/</span>
  <span title={absolute} class="min-w-0 flex-1 truncate font-mono text-fg">{name}</span>
  {#if loaded}
    {#if markdown && text.length <= 128 * 1024}
      <button type="button" class="text-accent" onclick={() => source = !source}>{rendered ? 'Source' : 'Preview'}</button>
    {/if}
    {#if draft && !draft.hydrating && draft.threadId === ctx.threadId}
      <button type="button" class="p-1 text-fg-muted hover:text-accent" title="Add reference to draft" aria-label="Add reference to draft" onclick={comment}>
        <Icon icon={MessageSquarePlus} size={15} />
      </button>
    {/if}
  {/if}
  <EditorLink backend={file.backend} path={absolute} workspacePath={root} line={rendered ? 0 : line} col={line === file.line ? file.col : 0} asIcon />
  <button type="button" class="p-1 text-fg-muted hover:text-fg" aria-label="Close file" onclick={onClose}><Icon icon={X} size={15}/></button>
</header>
<div bind:this={viewer} class="min-h-0 flex-1 overflow-auto" data-thread-id={ctx.threadId} data-testid="workspace-file">
  {#if error}
    <p role="alert" class="p-4 text-sm text-error">{error}</p>
  {:else if !loaded}
    <p class="p-4 text-sm text-fg-muted">Loading file…</p>
  {:else if !text}
    <p class="p-4 text-sm text-fg-muted">Empty file</p>
  {:else if rendered}
    <ChatMarkdown class="p-4" source={text} threadId={ctx.threadId ?? ''} workspacePath={directory} />
  {:else}
    <div class="flex w-max min-w-full items-start py-3 font-mono text-xs leading-5">
      <button type="button" class="select-none whitespace-pre bg-surface-1 px-3 text-right text-fg-subtle hover:text-accent" aria-label="Choose source line" onclick={selectLine}>{numbers}</button>
      <pre class="min-w-0 flex-1 whitespace-pre pr-4 text-fg">{text.slice(0, start)}<mark {@attach centerLocation} data-line={line} class="bg-accent/20 text-fg">{text.slice(start,end)}</mark>{text.slice(end)}</pre>
    </div>
  {/if}
</div>
