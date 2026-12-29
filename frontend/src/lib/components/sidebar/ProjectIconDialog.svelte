<script lang="ts">
  import { untrack } from 'svelte';
  import { colors, projectIcon, setProjectIcon, symbols, type ProjectIcon } from '../../stores/projectIcons.svelte';
  import ProjectMark, { iconColors } from '../shared/ProjectIcon.svelte';
  import Modal from '../primitives/Modal.svelte';
  import Button from '../primitives/Button.svelte';
  import { errString } from '../../utils/errors';

  let { projectId, name, label, onClose }: {
    projectId: string;
    /** The project's own name, which its default mark stands for. */
    name: string;
    /** The name as the row shows it. */
    label: string;
    onClose: () => void;
  } = $props();
  const original = untrack(() => projectIcon(projectId));
  let draft = $state.raw<ProjectIcon | null>(original);
  let color = $state<typeof colors[number]>(original?.kind === 'symbol' ? original.color : 'Accent');
  let input: HTMLInputElement;
  let loading = $state(false);
  let error = $state('');
  const tile = 'grid h-9 place-items-center rounded-[var(--radius-field)] hover:bg-surface-2 aria-pressed:bg-accent/15 aria-pressed:ring-1 aria-pressed:ring-accent';

  function save() {
    if (setProjectIcon(projectId, draft)) onClose();
    else error = 'Could not save this icon on this device.';
  }

  async function upload() {
    const file = input.files?.[0];
    if (!file) return;
    input.value = '';
    error = '';
    loading = true;
    try {
      if (file.size > 5 * 1024 * 1024) throw new Error('Choose an image smaller than 5 MB.');
      const bitmap = await createImageBitmap(file);
      try {
        // Keep a 2x thumbnail of the rail's 32px tile, preserving
        // transparency and aspect ratio.
        const canvas = document.createElement('canvas');
        canvas.width = canvas.height = 64;
        const ctx = canvas.getContext('2d');
        if (!ctx) throw new Error('Cannot resize images on this device.');
        const scale = canvas.width / Math.max(bitmap.width, bitmap.height);
        const w = bitmap.width * scale;
        const h = bitmap.height * scale;
        ctx.drawImage(bitmap, (canvas.width - w) / 2, (canvas.height - h) / 2, w, h);
        draft = { kind: 'image', png: canvas.toDataURL('image/png') };
      } finally {
        bitmap.close();
      }
    } catch (err) {
      error = `Could not load image. ${errString(err)}`;
    } finally {
      loading = false;
    }
  }
</script>

<Modal open title="Project Icon" width="sm" {onClose}>
  <div class="flex items-center gap-3 text-sm text-fg">
    <ProjectMark icon={draft} {name} size={32} tile />
    <span class="truncate">{label}</span>
  </div>
  <div class="mt-4 grid grid-cols-8 gap-1">
    {#each symbols as symbol (symbol)}
      {@const choice = { kind: 'symbol', symbol, color } as const}
      <button
        type="button" class={tile} title={symbol} aria-label={symbol} disabled={loading}
        aria-pressed={draft?.kind === 'symbol' && draft.symbol === symbol}
        onclick={() => { error = ''; draft = choice; }}
      >
        <ProjectMark icon={choice} {name} size={18} />
      </button>
    {/each}
    {#each colors as tint (tint)}
      <button
        type="button" class="{tile} {iconColors[tint]}" title={tint} aria-label={tint} disabled={loading}
        aria-pressed={color === tint}
        onclick={() => {
          color = tint;
          if (draft?.kind === 'symbol') draft = { ...draft, color };
        }}
      >
        <span class="size-4 rounded-full bg-current"></span>
      </button>
    {/each}
    <button
      type="button" class="{tile} col-span-3 mt-2 text-xs text-fg" disabled={loading}
      aria-pressed={draft === null}
      onclick={() => { error = ''; draft = null; }}
    >
      <span class="flex items-center gap-2"><ProjectMark icon={null} {name} size={16} />Default</span>
    </button>
    <button
      type="button" class="{tile} col-span-2 mt-2" title="Agent Overflow" aria-label="Agent Overflow" disabled={loading}
      aria-pressed={draft?.kind === 'ao'}
      onclick={() => { error = ''; draft = { kind: 'ao' }; }}
    >
      <ProjectMark icon={{ kind: 'ao' }} {name} size={20} />
    </button>
    <button
      type="button" class="{tile} col-span-3 mt-2 text-xs text-fg" disabled={loading}
      title="PNG, JPEG or WebP" aria-pressed={draft?.kind === 'image'} onclick={() => input.click()}
    >Choose image…</button>
  </div>
  <input class="hidden" bind:this={input} type="file" accept="image/png,image/jpeg,image/webp" onchange={upload} />
  {#if error}<p role="alert" class="mt-2 text-xs text-error">{error}</p>{/if}
  {#snippet footer()}
    <Button variant="secondary" size="sm" onclick={onClose}>Cancel</Button>
    <Button variant="primary" size="sm" disabled={loading || draft === original} onclick={save}>Save</Button>
  {/snippet}
</Modal>
