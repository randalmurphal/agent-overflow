<script module lang="ts">
  // The link form loads on its first use, in its own chunk, through one
  // promise for every ticket.
  let linkFormModule: Promise<typeof import('./TicketLinkForm.svelte')> | null = null;
  function loadLinkForm(): Promise<typeof import('./TicketLinkForm.svelte')> {
    linkFormModule ??= import('./TicketLinkForm.svelte');
    return linkFormModule;
  }
</script>

<script lang="ts">
  // A ticket's linked tickets by relation (docs/specs/issues.md, "Ticket"):
  // each opens in this ticket's place, or with Ctrl or Cmd in a pane of its
  // own. A row's menu (also on a right-click or long press of it) opens it
  // either way, removes the link or copies its key; a
  // removal sends at once, with no question, since Add link puts it back,
  // and the row says so until the ticket's view drops it. Add link opens
  // the link form at the section's header. The tickets under it (a Jira
  // ticket's subtasks, a Linear issue's sub-issues) are a group of the same
  // rows with no Remove, since no link holds them there, and the pages the
  // ticket links to outside the tracker are a group of links.
  import { revealInParent } from '../../utils/scroll/reveal';
  import TicketPin, { type PinControl } from './TicketPin.svelte';
  import Ellipsis from '@lucide/svelte/icons/ellipsis';
  import Link from '@lucide/svelte/icons/link';
  import X from '@lucide/svelte/icons/x';
  import ExternalLink from '@lucide/svelte/icons/external-link';
  import type { LinkedIssueView, LinkView, WebLinkView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import Popover from '../primitives/Popover.svelte';
  import { restorePickerFocus } from '../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import StatusMark from './StatusMark.svelte';
  import { markGroup, type Regroups } from '../../stores/statusMarkGroup';
  import TicketRefMenu from './TicketRefMenu.svelte';
  import TicketWriteNote from './TicketWriteNote.svelte';
  import { opensTicketPane, type TicketSeed } from '../../stores/ticketPanes.svelte';
  import { linkGroups, webLinkRows } from '../../stores/trackerTicketModel';
  import { linkTarget, ticketWrite, unlinkTicket, type TicketWriteContext } from '../../stores/trackerTicketWrites.svelte';
  import { errString } from '../../utils/errors';

  interface Props {
    ctx: TicketWriteContext;
    links: readonly LinkView[];
    /** The tickets under this one, and whether the tracker holds more of
     * them than these. */
    parts?: readonly LinkedIssueView[];
    moreParts?: boolean;
    /** What the tracker calls them: "Subtasks" or "Sub-issues". */
    partsName?: string;
    /** The pages outside the tracker the ticket links to. */
    webLinks?: readonly WebLinkView[];
    /** The statuses the ticket's project regroups, which the linked
     * tickets' marks draw. */
    regroups: Regroups | undefined;
    onOpenIssue: (issue: string, seed: TicketSeed, ownPane: boolean) => void;
    /** The section's pin for the ticket's project; absent where it takes none. */
    pin?: PinControl;
  }

  let { ctx, links, parts = [], moreParts = false, partsName = 'Subtasks', webLinks = [], regroups, onOpenIssue, pin }: Props = $props();

  const groups = $derived(linkGroups(links));
  const pages = $derived(webLinkRows(webLinks));
  let addButton = $state<HTMLElement | undefined>();
  let adding = $state(false);
  function closeForm(reason?: PopoverCloseReason): void {
    adding = false;
    restorePickerFocus(reason, { triggerEl: addButton });
  }

  /** Opens the link form, as the ticket's menu does. */
  export function add(): void {
    if (addButton) revealInParent(addButton);
    adding = true;
  }

  function open(issue: LinkedIssueView, ownPane = false): void {
    onOpenIssue(issue.id, { key: issue.key, title: issue.title, card: null }, ownPane);
  }

  function remove(link: LinkView): void {
    void unlinkTicket(ctx, link);
  }

  // The row the menu was last opened on stays after it closes, so nothing
  // the closing menu still reads finds it gone.
  let menu = $state<{ x: number; y: number; issue: LinkedIssueView; link: LinkView | null } | null>(null);
  let menuOpen = $state(false);
  function openMenu(event: MouseEvent, issue: LinkedIssueView, link: LinkView | null): void {
    event.preventDefault();
    menu = { x: event.clientX, y: event.clientY, issue, link };
    menuOpen = true;
  }
  function openMenuFrom(button: HTMLElement, issue: LinkedIssueView, link: LinkView | null): void {
    const rect = button.getBoundingClientRect();
    menu = { x: rect.left, y: rect.bottom + 4, issue, link };
    menuOpen = true;
  }
</script>

<!-- One ticket this ticket names: a linked one (`link`), or one under it. -->
{#snippet row(issue: LinkedIssueView, link: LinkView | null)}
  {@const removing = link ? (ticketWrite(ctx.key, linkTarget(link.id))?.pending ?? false) : false}
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="group flex min-w-0 items-center gap-0.5" data-testid={link ? 'ticket-link-row' : 'ticket-part-row'} data-link={link?.id} oncontextmenu={(event) => openMenu(event, issue, link)}>
    <button
      type="button"
      class="flex min-w-0 flex-1 items-center gap-1.5 rounded-[var(--radius-control)] px-1 py-0.5 text-left text-sm text-fg hover:bg-surface-1 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:min-h-9 compact:select-none"
      title="Open {issue.key || issue.title}"
      data-testid={link ? 'ticket-link' : 'ticket-part'}
      onclick={(event) => open(issue, opensTicketPane(event))}
    >
      <StatusMark group={markGroup(regroups, issue.status)} />
      <span class="shrink-0 tabular-nums text-fg-muted">{issue.key}</span>
      <span class="min-w-0 truncate">{issue.title}</span>
      {#if removing}<span class="shrink-0 text-xs text-fg-muted" data-testid="ticket-link-removing">Removing…</span>{/if}
    </button>
    {#if link}
      <span class="opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 compact:opacity-100">
        <IconButton label="Remove the link to {issue.key || issue.title}" size="xs" testId="ticket-link-remove" disabled={removing} onClick={() => remove(link)}>
          {#snippet children()}<Icon icon={X} size={12} strokeWidth={2} />{/snippet}
        </IconButton>
      </span>
    {/if}
    <IconButton label="Actions for {issue.key || issue.title}" size="xs" testId={link ? 'ticket-link-menu' : 'ticket-part-menu'} ariaHaspopup="menu" onClick={(event) => openMenuFrom(event.currentTarget as HTMLElement, issue, link)}>
      {#snippet children()}<Icon icon={Ellipsis} size={12} strokeWidth={2} />{/snippet}
    </IconButton>
  </div>
  {#if link}
    <div class="px-1"><TicketWriteNote ticketKey={ctx.key} target={linkTarget(link.id)} fieldName={(id) => id} /></div>
  {/if}
{/snippet}

<section class="flex flex-col gap-1.5" data-testid="ticket-links">
  <div class="group/pin flex items-center gap-1">
    <span class="px-1 text-sm font-medium text-fg">Linked tickets</span>
    {#if pin}<TicketPin {pin} testId="ticket-links-pin" />{/if}
    <span class="flex-1"></span>
    <span bind:this={addButton} class="inline-flex">
      <IconButton label="Add link" size="sm" testId="ticket-link-add" onClick={() => { adding = true; }}>
        {#snippet children()}<Icon icon={Link} size={13} strokeWidth={2} />{/snippet}
      </IconButton>
    </span>
  </div>
  {#if !adding}
    <TicketWriteNote ticketKey={ctx.key} target="new-link" fieldName={(id) => id} />
  {/if}
  {#if parts.length > 0}
    <div class="flex flex-col" data-testid="ticket-parts">
      <span class="px-1 text-xs text-fg-muted" data-testid="ticket-parts-name">{partsName}</span>
      {#each parts as part (part.id)}
        {@render row(part, null)}
      {/each}
      {#if moreParts}
        <span class="px-1 text-xs text-fg-muted" data-testid="ticket-parts-more">The tracker holds more than these {parts.length}. Open the ticket in the tracker for the rest.</span>
      {/if}
    </div>
  {/if}
  {#each groups as group (group.relation)}
    <div class="flex flex-col" data-testid="ticket-link-group">
      <span class="px-1 text-xs text-fg-muted" data-testid="ticket-link-relation">{group.relation}</span>
      {#each group.links as link (link.id)}
        {@render row(link.issue, link)}
      {/each}
    </div>
  {/each}
  {#if pages.length > 0}
    <div class="flex flex-col" data-testid="ticket-web-links">
      <span class="px-1 text-xs text-fg-muted">Web links</span>
      {#each pages as page (page.id)}
        {#if page.href}
          <a
            href={page.href}
            class="flex min-w-0 items-center gap-1.5 rounded-[var(--radius-control)] px-1 py-0.5 text-sm text-fg hover:bg-surface-1 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 compact:min-h-9"
            title={page.href}
            data-testid="ticket-web-link"
          >
            <Icon icon={ExternalLink} size={12} strokeWidth={2} class="shrink-0 text-fg-muted" />
            <span class="min-w-0 truncate">{page.title}</span>
            {#if page.host}<span class="shrink-0 text-xs text-fg-muted">{page.host}</span>{/if}
          </a>
        {:else}
          <span class="flex min-w-0 items-center gap-1.5 px-1 py-0.5 text-sm text-fg-muted compact:min-h-9" title="This address cannot be opened from here." data-testid="ticket-web-link">
            <span class="min-w-0 truncate">{page.title}</span>
          </span>
        {/if}
      {/each}
    </div>
  {/if}
  {#if groups.length === 0 && parts.length === 0 && pages.length === 0}
    <p class="px-1 text-sm text-fg-muted" data-testid="ticket-links-none">No linked tickets.</p>
  {/if}
</section>

<Popover anchor={addButton} open={adding} role="dialog" ariaLabel="Link {ctx.label} to a ticket" onClose={closeForm} panel>
  {#if adding}
    {#await loadLinkForm()}
      <p class="p-3 text-xs text-fg-muted" data-testid="ticket-link-form-loading">Opening the link form…</p>
    {:then mod}
      <mod.default {ctx} onDone={() => closeForm()} />
    {:catch err}
      <p class="p-3 text-xs text-error" role="alert" data-testid="ticket-link-form-load-error">The link form could not load: {errString(err)}. Reload the window to try again.</p>
    {/await}
  {/if}
</Popover>

{#if menuOpen && menu}
  {@const issue = menu.issue}
  {@const link = menu.link}
  {@const removing = link ? (ticketWrite(ctx.key, linkTarget(link.id))?.pending ?? false) : false}
  <TicketRefMenu
    x={menu.x}
    y={menu.y}
    ariaLabel="Actions for {issue.key || issue.title}"
    ticketKey={issue.key}
    testIdPrefix={link ? 'ticket-link-menu' : 'ticket-part-menu'}
    onOpen={(ownPane) => open(issue, ownPane)}
    onDismiss={() => { menuOpen = false; }}
  >
    {#snippet children(run)}
      {#if link}
        <MenuItem label="Remove link" variant="danger" disabled={removing} testId="ticket-link-menu-remove" onSelect={() => run(() => remove(link))} />
      {/if}
    {/snippet}
  </TicketRefMenu>
{/if}
