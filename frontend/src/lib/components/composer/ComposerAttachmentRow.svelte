<script lang="ts">
  import File from '@lucide/svelte/icons/file';
  import X from '@lucide/svelte/icons/x';
  import { untrack } from 'svelte';
  import Icon from '../primitives/Icon.svelte';
  import type { Attachment } from '../../types/attachment';
  import { formatAttachmentSize } from '../../types/attachment';
  import {
    createAttachmentPreviews,
    type AttachmentPreviewCache,
  } from '../../stores/attachmentPreview.svelte';
  import { openImageLightbox } from '../../stores/imageLightbox.svelte';
  import { attachmentImageMenuTag } from '../../utils/imageMenuTags';
  import { shellOutcomeLabel } from '../../utils/shellInvocation';

  interface Props {
    attachments: Attachment[];
    readOnly?: boolean;
    onRemove: (id: string) => void;
    dragActive?: boolean;
    /**
     * Blob-URL owner. Absent, this row owns them and revokes on destroy —
     * right for the composer, which only unmounts with its pane. A row
     * inside the virtualized timeline passes the pane's cache so a
     * windowing remount re-uses the decoded thumbnails instead of
     * revoking and re-fetching every image.
     */
    cache?: AttachmentPreviewCache;
  }

  let { readOnly = false, attachments, onRemove, dragActive = false, cache }: Props = $props();
  // `#N` numbers IMAGES, matching the `[Image #N]` marker in the textarea —
  // a file carries no badge and no number, so the array index would label the
  // second image `#3` as soon as a file sat before it. Projected once rather
  // than counted per row so the template stays total.
  const entries = $derived.by(() => {
    let imageNumber = 0;
    return attachments.map((attachment) => ({
      attachment,
      imageNumber: attachment.kind === 'file' ? 0 : ++imageNumber,
    }));
  });
  // Captured once, deliberately: the factory holds the cache for the
  // component's lifetime, and a host's cache identity is fixed per mounted
  // row (it is keyed by pane + item, both stable while this row exists).
  const attachmentPreviews = createAttachmentPreviews(
    () => attachments,
    { cache: untrack(() => cache) },
  );

  function expandAttachment(id: string): void {
    const expanded = attachmentPreviews.loadExpandedPreview(id);
    if (expanded) openImageLightbox(expanded);
  }
</script>

{#if attachments.length > 0 || dragActive}
  <div
    class="flex flex-wrap gap-2 border-b border-border px-4 py-2"
    class:bg-accent={dragActive}
    data-testid="composer-attachment-row"
  >
    {#each entries as { attachment, imageNumber } (attachment.id)}
      {#if attachment.kind === 'file' && attachment.shell}
        <!-- A command's output, back in the composer because its message was
             taken back. It names the command; sending the draft sends it again. -->
        <div
          class="group relative flex h-16 max-w-[280px] items-center gap-2 rounded-lg border border-border bg-surface-1 px-2.5 shadow-sheet"
          data-testid="attachment-shell-chip"
          title={`Output of: ${attachment.shell.command}`}
        >
          <span class="shrink-0 select-none font-mono text-sm text-accent" aria-hidden="true">$</span>
          <div class="min-w-0 flex-1 leading-tight">
            <div class="truncate font-mono text-xs text-text-primary">{attachment.shell.command}</div>
            <div class="text-[0.625rem] {attachment.shell.exitCode !== 0 || attachment.shell.timedOut ? 'text-error' : 'text-text-secondary'}">
              {shellOutcomeLabel(attachment.shell)} · {formatAttachmentSize(attachment.size)} of output
            </div>
          </div>
          <button
            type="button"
            aria-label="Remove command output"
            class="shrink-0 rounded-full p-0.5 compact:p-2 text-text-secondary transition hover:bg-surface-2 hover:text-text-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
            disabled={readOnly}
            onclick={() => onRemove(attachment.id)}
          >
            <Icon icon={X} size={12} strokeWidth={2.5} />
          </button>
        </div>
      {:else if attachment.kind === 'file'}
        <div
          class="group relative flex h-16 max-w-[240px] items-center gap-2 rounded-lg border border-border bg-surface-1 px-2.5 shadow-sheet"
          data-testid="attachment-file-chip"
          title={`${attachment.filename} (${formatAttachmentSize(attachment.size)})`}
        >
          <Icon icon={File} size={18} class="shrink-0 text-text-secondary" />
          <div class="min-w-0 flex-1 leading-tight">
            <div class="truncate text-xs text-text-primary">{attachment.filename}</div>
            <div class="text-[0.625rem] text-text-secondary">{formatAttachmentSize(attachment.size)}</div>
          </div>
          <button
            type="button"
            aria-label={`Remove ${attachment.filename}`}
            class="shrink-0 rounded-full p-0.5 compact:p-2 text-text-secondary transition hover:bg-surface-2 hover:text-text-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
            disabled={readOnly}
            onclick={() => onRemove(attachment.id)}
          >
            <Icon icon={X} size={12} strokeWidth={2.5} />
          </button>
        </div>
      {:else}
        {@const preview = attachmentPreviews.previewFor(attachment.id)}
        <div
          class="group relative h-16 w-16 overflow-hidden rounded-lg border border-border bg-surface-1 shadow-sheet"
          data-testid="attachment-thumb"
          title={`${attachment.filename} (${formatAttachmentSize(attachment.size)})`}
          {...attachmentImageMenuTag(attachment)}
        >
          <button
            type="button"
            aria-label={`Preview ${attachment.filename}`}
            class="flex h-full w-full items-center justify-center text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent/60"
            onclick={() => expandAttachment(attachment.id)}
          >
            {#if preview}
              <img
                src={preview.url}
                alt={attachment.filename}
                class="h-full w-full object-cover"
              />
            {:else}
              <span class="line-clamp-3 px-1.5 text-center text-[0.625rem] leading-tight text-text-secondary">
                {attachment.filename}
              </span>
            {/if}
          </button>
          <button
            type="button"
            aria-label={`Remove ${attachment.filename}`}
            class="absolute right-1 top-1 rounded-full bg-scrim/65 p-0.5 compact:p-2 text-scrim-fg opacity-90 transition hover:bg-scrim/80 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-scrim-fg/70"
            disabled={readOnly}
            onclick={() => onRemove(attachment.id)}
          >
            <Icon icon={X} size={12} strokeWidth={2.5} class="opacity-100" />
          </button>
          <span
            class="absolute bottom-1 left-1 rounded bg-scrim/70 px-1 py-0.5 text-[0.625rem] font-medium leading-none text-scrim-fg"
            aria-label={`Image ${imageNumber}`}
          >
            #{imageNumber}
          </span>
        </div>
      {/if}
    {/each}
    {#if dragActive && attachments.length === 0}
      <span class="self-center text-xs text-text-secondary">Drop files to attach</span>
    {/if}
  </div>
{/if}
