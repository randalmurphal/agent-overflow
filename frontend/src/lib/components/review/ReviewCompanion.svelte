<script lang="ts">
  import type { PanelContext } from '../../stores/panelContext.svelte';
  import { companionForSource, setReviewFile } from '../../stores/companionPanes.svelte';
  import { companionSubjectKey } from '../../stores/companionSubject';
  import ReviewPane from './ReviewPane.svelte';
  import WorkspaceFile from './WorkspaceFile.svelte';

  let { ctx }: { ctx: PanelContext } = $props();
  const companion = $derived(companionForSource(ctx.paneId, 'review'));
  const file = $derived(companion?.file?.subject === companionSubjectKey(ctx) ? companion?.file : undefined);
</script>

<!-- A diff can finish reloading behind the file. Keep its viewport sized
     so it can preserve the reading line as well as unsent comments. -->
<div class="relative flex min-h-0 flex-1 flex-col">
  {#if !file || file.returnToReview}
    <div class="absolute inset-0" class:invisible={!!file} inert={!!file}>
      <ReviewPane {ctx} />
    </div>
  {/if}
  {#if companion && file && ctx.workspace}
    {#key file}
      <WorkspaceFile {ctx} {file} workspace={ctx.workspace} onReview={() => companion && setReviewFile(companion)}
        onClose={() => file?.returnToReview && companion ? setReviewFile(companion) : ctx.close()} />
    {/key}
  {/if}
</div>
