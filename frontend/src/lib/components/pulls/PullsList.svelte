<script lang="ts">
  import PullRow from './PullRow.svelte';
  import PullsListBody from './PullsListBody.svelte';
  import { pullsListItems, type PullsListProjectError } from './pullsListItems';
  import type { PullRowView } from '../../stores/pullRowView';
  import type { NamedTicket } from '../../stores/ticketOpen';
  import { pullGroupLabel } from '../../utils/pullsAttention';
  import type { PullsFilter } from '../../stores/pullsPageFilters.svelte';

  // The Merge requests tab's list: each failed project under its own
  // heading, then the Needs you and Waiting on others groups.

  interface Props {
    groups: readonly { group: string; rows: readonly PullRowView[] }[];
    projectErrors: readonly PullsListProjectError[];
    selectedKey: string | null;
    filter: PullsFilter;
    /** The list find's query; non-empty while it narrows the rows. */
    query: string;
    /** The remembered sort, as a key: a change scrolls the list to its top. */
    orderKey: string;
    /** No project on the computer has a forge origin. */
    noProjects: boolean;
    error: string | null;
    loading: boolean;
    retrying: boolean;
    shown: boolean;
    onOpen: (row: PullRowView) => void;
    onMenu: (row: PullRowView, anchor: HTMLElement) => void;
    onTicket?: (row: PullRowView, ticket: NamedTicket) => void;
    onRetry: () => void;
  }

  let { groups, projectErrors, selectedKey, filter, query, orderKey, noProjects, error, loading, retrying, shown, onOpen, onMenu, onTicket, onRetry }: Props = $props();

  const items = $derived(
    pullsListItems(
      projectErrors,
      'pulls-project-group',
      groups.map((group) => ({
        id: group.group,
        heading: { label: pullGroupLabel(group.group), count: group.rows.length, testid: `pulls-group-${group.group}` },
        rows: group.rows,
      })),
    ),
  );
  const rowCount = $derived(groups.reduce((sum, group) => sum + group.rows.length, 0));
  const failedLists = $derived(projectErrors.filter((error) => !error.partial).length);

  let body: PullsListBody<PullRowView> | undefined = $state(undefined);

  export function focusFirstRow(): Promise<boolean> {
    return body?.focusFirstRow() ?? Promise.resolve(false);
  }

  export function scroller(): HTMLElement | null {
    return body?.scroller() ?? null;
  }

  const emptyText = $derived.by(() => {
    if (noProjects) return 'No project on this computer has a GitHub or GitLab origin.';
    if (query.trim()) return `No merge requests match "${query.trim()}".`;
    switch (filter) {
      case 'needs_you':
        return 'Nothing needs you right now.';
      case 'mine':
        return 'No open merge requests of yours.';
      case 'reviewing':
        return 'No open merge requests you are reviewing.';
      default:
        return 'No open merge requests.';
    }
  });
</script>

<PullsListBody bind:this={body} scrollbarLabel="Scroll merge requests" testid="pulls-list" {items} rowEstimatePx={84} {shown} {orderKey} {onRetry} {retrying}>
  {#snippet row(view: PullRowView)}
    <PullRow row={view} selected={selectedKey === view.key} {onOpen} {onMenu} {onTicket} />
  {/snippet}
  {#snippet after()}
    {#if error}
      <p class="px-4 py-6 text-xs text-error" data-testid="pulls-error">{error}</p>
    {:else if loading && rowCount === 0 && failedLists === 0}
      <p class="px-4 py-6 text-xs text-fg-muted" data-testid="pulls-loading">Reading merge requests…</p>
    {:else if rowCount === 0 && failedLists === 0}
      <div class="flex flex-col items-center gap-1 px-6 py-10 text-center" data-testid="pulls-empty">
        <p class="text-sm text-fg-muted">{emptyText}</p>
      </div>
    {/if}
  {/snippet}
</PullsListBody>
