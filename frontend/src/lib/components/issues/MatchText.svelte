<script lang="ts">
  // A card's text with the words a search found in it marked
  // (`matchParts`); plain text when no search is on.
  import { matchParts } from '../../stores/trackerBoardModel';

  interface Props {
    text: string;
    /** The search's words (`CardFilter.words`). */
    words: readonly string[];
  }

  let { text, words }: Props = $props();
</script>

{#if words.length === 0}{text}{:else}{#each matchParts(text, words) as part, i (i)}{#if part.hit}<mark class="rounded-[2px] bg-accent/25 text-inherit" data-testid="issues-match">{part.text}</mark>{:else}{part.text}{/if}{/each}{/if}
