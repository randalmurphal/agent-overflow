<script lang="ts">
  // Reusable copy-to-clipboard button. Wraps IconButton with a Copy↔Check
  // icon swap and an internal 2s reset timer. The `text` prop accepts a
  // string or a sync/async getter so that callers with lazy-loaded content
  // (e.g. proposed plans) can defer the fetch until click.
  //
  // Failure feedback: callers wire it via `onError`. The primitive itself
  // stays leaf-pure — no `stores/` import — so the entire primitives layer
  // can be extracted as a standalone package without modifications.
  // Success feedback is the icon swap only — no toast — to keep the UI
  // quiet on the common path.
  //
  // `write` is the same leaf-purity story: a markdown surface wants the
  // clipboard to carry a `text/html` flavor too, but the markdown
  // serializer pulls in the whole marked pipeline. Injecting the writer
  // keeps that dependency at the call site (`copyMarkdownToClipboard`)
  // instead of in the primitives layer, and keeps the flavor policy in
  // one module rather than one branch per button.
  import { onDestroy } from 'svelte';
  import { createLifetime } from '../../utils/lifetime';
  import Copy from '@lucide/svelte/icons/copy';
  import Check from '@lucide/svelte/icons/check';
  import Icon from './Icon.svelte';
  import IconButton from './IconButton.svelte';
  import { copyToClipboard, reportCopyFailure } from '../../utils/clipboard';

  interface Props {
    text: string | (() => string | Promise<string>);
    /** Clipboard writer. Defaults to a plain-text write. */
    write?: (value: string, event?: MouseEvent) => Promise<boolean>;
    label?: string;
    copiedLabel?: string;
    size?: 'xs' | 'sm' | 'md';
    iconSize?: number;
    variant?: 'ghost' | 'subtle' | 'tint';
    onError?: () => void;
    disabled?: boolean;
  }

  let {
    text,
    write = copyToClipboard,
    label = 'Copy',
    copiedLabel = 'Copied',
    size = 'sm',
    iconSize = 13,
    variant = 'ghost',
    onError,
    disabled = false,
  }: Props = $props();

  let copied = $state(false);
  const life = createLifetime();
  onDestroy(life.dispose);
  let resetCopied: (() => void) | null = null;

  async function handleCopy(event: MouseEvent): Promise<void> {
    try {
      const value = typeof text === 'function' ? await text() : text;
      if (!value) return;
      const ok = await write(value, event);
      if (!ok) {
        onError?.();
        return;
      }
    } catch (error) {
      reportCopyFailure('Copy button failed:', error);
      onError?.();
      return;
    }
    copied = true;
    resetCopied?.();
    resetCopied = life.timeout(() => {
      copied = false;
    }, 2000);
  }
</script>

<IconButton
  label={copied ? copiedLabel : label}
  {size}
  {variant}
  {disabled}
  onClick={(event) => void handleCopy(event)}
>
  {#snippet children()}
    <Icon icon={copied ? Check : Copy} size={iconSize} />
  {/snippet}
</IconButton>
