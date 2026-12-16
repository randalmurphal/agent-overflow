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

<!-- Preserve an open review, including unsent comments, when following a link. -->
{#if !file || file.returnToReview}
  <div class={file ? 'hidden' : 'contents'}>
    <ReviewPane {ctx} />
  </div>
{/if}
{#if companion && file && ctx.workspace}
  {#key file}
    <WorkspaceFile {ctx} {file} workspace={ctx.workspace} onReview={() => companion && setReviewFile(companion)}
      onClose={() => file?.returnToReview && companion ? setReviewFile(companion) : ctx.close()} />
  {/key}
{/if}
