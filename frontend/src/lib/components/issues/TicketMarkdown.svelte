<script lang="ts">
  // The one renderer of a ticket's text, its long text fields and its
  // comments: the tracker's Markdown with the embedded HTML it may hold,
  // its `media:` images and attachments as chips naming the file
  // (`trackerMedia`, utils/trackerMedia.ts), and a ticket's address as its
  // key (utils/trackerTicketLink.ts). On a ticket's screen a press on a
  // link to a ticket of the same tracker opens it there
  // (`ticketTextLink.ts`); the press is taken before the app's opener of
  // web links hears it.
  import ChatMarkdown from '../chat/ChatMarkdown.svelte';
  import { opensTicketPane } from '../../stores/ticketPanes.svelte';
  import { EMPTY_PATH_REFS } from '../../utils/pathLinkify';
  import { ticketTextLink } from './ticketTextLink';

  let { source }: { source: string } = $props();

  const take = ticketTextLink();

  function onPress(event: MouseEvent): void {
    if (!take || event.defaultPrevented || event.button !== 0 || !(event.target instanceof Element)) return;
    const href = event.target.closest<HTMLAnchorElement>('a[href]')?.getAttribute('href');
    if (!href || !take(href, opensTicketPane(event))) return;
    event.preventDefault();
    event.stopPropagation();
  }
</script>

<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
<div class="contents" onclick={onPress}>
  <ChatMarkdown {source} pathRefs={EMPTY_PATH_REFS} embeddedHtml trackerMedia class="review-prose" />
</div>
