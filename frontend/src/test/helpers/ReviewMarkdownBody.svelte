<script lang="ts">
  // A review overview section as ReviewOverview draws its description: a
  // ReviewResizableBody over a ChatMarkdown body, restored to `scrollTop`.
  import ReviewResizableBody from '../../lib/components/review/ReviewResizableBody.svelte';
  import ChatMarkdown from '../../lib/components/chat/ChatMarkdown.svelte';
  import { EMPTY_PATH_REFS } from '../../lib/utils/pathLinkify';

  let { source, scrollTop }: { source: string; scrollTop: number } = $props();
</script>

<ReviewResizableBody section="description" fallbackClass="max-h-[min(45vh,26rem)]" {scrollTop}>
  <ChatMarkdown {source} pathRefs={EMPTY_PATH_REFS} embeddedHtml class="review-prose" />
</ReviewResizableBody>
