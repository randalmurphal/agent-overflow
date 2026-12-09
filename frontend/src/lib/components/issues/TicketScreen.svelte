<script module lang="ts">
  // Planning poker and the Log time form load on their first use, each in
  // its own chunk, through one promise each for every ticket.
  let pokerModule: Promise<typeof import('./TicketPoker.svelte')> | null = null;
  function loadPoker(): Promise<typeof import('./TicketPoker.svelte')> {
    pokerModule ??= import('./TicketPoker.svelte');
    return pokerModule;
  }
  let worklogModule: Promise<typeof import('./WorklogForm.svelte')> | null = null;
  function loadWorklogForm(): Promise<typeof import('./WorklogForm.svelte')> {
    worklogModule ??= import('./WorklogForm.svelte');
    return worklogModule;
  }
</script>

<script lang="ts">
  // One ticket (docs/specs/issues.md, "Ticket"), loaded on its first open
  // in its own chunk and mounted by `TicketHost.svelte`, in the Issues
  // pane or in a pane of its own. The header holds the type mark (which
  // changes the type), key, parent and title, with Back or Close, over or
  // beside where the Issues pane fits it, Open in the tracker, Refresh and
  // the ticket's menu (also on a right-click or long press of the header).
  // In a pane of its own the header is the pane's: its focus line, the key
  // as its drag handle and the pane's close. A linked ticket or the parent
  // pressed with Ctrl or Cmd opens in a pane of its own, and the menu's
  // "In its own pane" moves the ticket into one. At 720 or wider the content is on the left and
  // the rail of fields on the right; narrower, one row of status,
  // assignee, priority and points sits over the content, Details
  // slides the rail over it and the parent sits beside Details. The content is the description, the other
  // long text fields in one line that names them until opened, the linked
  // tickets by relation, each opening in this ticket's place, the
  // attachments, planning poker on a Jira site that has it (folded until
  // opened), and the activity: comments and history. A Jira ticket's
  // header also holds its estimate, which opens the estimate's editor.
  // Files dropped anywhere on a Jira ticket, or pasted with the focus in
  // it (an editor's too, whose text stays the editor's), are attached.
  //
  // What it draws is the ticket's subscription (`attachment`): until its
  // computer has read the ticket's body, the card it was opened from. A
  // computer not connected, a connection turned off, a ticket the tracker
  // does not return or could not be read, each says so in one sentence
  // where the content would be, and nothing else says it. Every change goes through the write store, which keeps its outcome
  // under the control that made it.
  import ArrowLeft from '@lucide/svelte/icons/arrow-left';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Ellipsis from '@lucide/svelte/icons/ellipsis';
  import ExternalLink from '@lucide/svelte/icons/external-link';
  import PanelRight from '@lucide/svelte/icons/panel-right';
  import RefreshCw from '@lucide/svelte/icons/refresh-cw';
  import X from '@lucide/svelte/icons/x';
  import { setContext, tick, untrack } from 'svelte';
  import { TRACKER_MEDIA_CONTEXT } from '../../stores/trackerMediaContext';
  import Button from '../primitives/Button.svelte';
  import ContextMenu from '../primitives/ContextMenu.svelte';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import MenuDivider from '../primitives/MenuDivider.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import MenuSectionHeader from '../primitives/MenuSectionHeader.svelte';
  import Segmented from '../primitives/Segmented.svelte';
  import ErrorNotice from '../shared/ErrorNotice.svelte';
  import RenderBoundary from '../shared/RenderBoundary.svelte';
  import ToolPaneHeader from '../panes/ToolPaneHeader.svelte';
  import TicketRefMenu from './TicketRefMenu.svelte';
  import PriorityIcon from './PriorityIcon.svelte';
  import StatusMark from './StatusMark.svelte';
  import TicketAttachments from './TicketAttachments.svelte';
  import TicketComments from './TicketComments.svelte';
  import type TicketPoker from './TicketPoker.svelte';
  import TicketField, { type FieldEditor } from './TicketField.svelte';
  import TicketHistory from './TicketHistory.svelte';
  import TicketLinks from './TicketLinks.svelte';
  import TicketText from './TicketText.svelte';
  import TicketWork from './TicketWork.svelte';
  import Popover from '../primitives/Popover.svelte';
  import { restorePickerFocus } from '../panes/paneComposerFocus';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import TicketTitle from './TicketTitle.svelte';
  import TicketWriteNote from './TicketWriteNote.svelte';
  import TicketPin, { type PinControl } from './TicketPin.svelte';
  import { setTicketWriteSurface } from './ticketWriteSurface';
  import TypeIcon from './TypeIcon.svelte';
  import TicketMoveForm from './TicketMoveForm.svelte';
  import TicketPicker, { type PickItem } from './TicketPicker.svelte';
  import { cardEditor, cardFieldName, fieldEditor, labelsEditor, pointsLabel, saveEstimate, ticketTarget, type EditorTarget } from './ticketEditors';
  import { formatEstimate } from '../../utils/estimateFormat';
  import type {
    CardView,
    FieldEditInput,
    FieldValueView,
    FieldView,
    SprintChoiceView,
  } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
  import { createErrorCapture, type CapturedError } from '../../stores/errorReports.svelte';
  import {
    setTicketCommentOrder,
    setTicketSectionOpen,
    ticketCommentOrder,
    ticketSectionOpen,
    type TicketPlacement,
    type TicketPullRequestOpen,
    type TicketSeed,
  } from '../../stores/issuesPane.svelte';
  import { opensTicketPane, ticketPanesOffered } from '../../stores/ticketPanes.svelte';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { getProjectLabelText } from '../../stores/projects.svelte';
  import { acquireTrackerSetup, editTrackerSetup, pokerOn, trackerRegroupsOf, trackerSetupOf } from '../../stores/trackerSetup.svelte';
  import { markGroup } from '../../stores/statusMarkGroup';
  import { projectScopeGrant } from '../../transport/entityScopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import { asSentence, userFacingError } from '../../utils/userFacingError';
  import { errString } from '../../utils/errors';
  import {
    askTrackerPokerSupport,
    dismissTrackerTicketRefreshNotice,
    refreshTrackerTicket,
    trackerPokerSupport,
    type TrackerTicketAttachment,
  } from '../../stores/trackerTicket.svelte';
  import {
    backlogBoard,
    fieldLink,
    fieldShown,
    pastDue,
    isFilled,
    moveItems,
    openSprints,
    plansSprints,
    pokerEstimateChoice,
    pokerResult,
    railFields,
    shownText,
    sprintNames,
    ticketPinsOf,
    ticketRow,
    ticketSections,
    withTicketPin,
    type TicketPins,
  } from '../../stores/trackerTicketModel';
  import { localDay } from '../../stores/trackerTimeModel';
  import {
    attachTicketFiles,
    editTicketFields,
    fieldChoices,
    fieldTarget,
    moveTicket,
    moveTicketToSprint,
    sprintChoices,
    openTicketMove,
    refreshFormReads,
    revealTicketPoker,
    ticketMoveDraft,
    ticketWrite,
    type TicketWriteContext,
  } from '../../stores/trackerTicketWrites.svelte';
  import { copyToClipboard } from '../../utils/clipboard';
  import { ticketLinkOf } from '../../utils/trackerTicketLink';
  import { setTicketTextLink } from './ticketTextLink';
  import { TrackerLookup } from '../../stores/bindings';
  import { withBackendTarget } from '../../transport/backends';
  import { handleExternalURL, safeExternalURL } from '../../stores/externalLinks';
  import { clipboardFiles, hasFilePayload } from '../../utils/filePayload';
  import { relativeTime } from '../../utils/format';
  import { trackerMediaReader, type TrackerAttachmentTicket } from '../../stores/trackerAttachments';

  /** A person's own scroll or press in the content. */
  const TAKES_SCROLL = ['wheel', 'touchstart', 'pointerdown', 'keydown'] as const;

  interface Props {
    attachment: TrackerTicketAttachment;
    seed: TicketSeed;
    /** The board the ticket was opened from: its points are that row's
     * when it has estimates (`ticketRow`); null for none. */
    board: string | null;
    computerName: string;
    /** The ticket's project, which Work's Ask and Start work use
     * (`TicketTrail.project`), and the person's pick of another. */
    project: string | null;
    onProject: (project: string) => void;
    /** The ticket's computer is not connected now. */
    offline: boolean;
    compact: boolean;
    /** The person sees the ticket now (its pane is on screen): what its
     * controls draw counts as shown (`ticketWriteSurface.ts`). */
    shown: boolean;
    /** Tickets Back steps through. */
    trail: number;
    /** Over or beside the board, offered where the pane fits the ticket
     * beside it; omitted elsewhere. */
    placement?: { readonly value: TicketPlacement; readonly set: (placement: TicketPlacement) => void };
    /** The ticket is a pane of its own: its header is the pane's, with the
     * pane's focus line, its key the drag handle and its close the pane's. */
    pane?: { readonly id: string; readonly onDragStart?: (event: DragEvent) => void };
    /** Whether the open this ticket shows asked for the focus, which it
     * then takes (utils/openFocusRequest.svelte.ts). Reactive. */
    focusAsked: boolean;
    onFocusTaken: () => void;
    /** Whether the open this ticket shows asked for its Start work form
     * (`TicketTrail.startWorkAsked`), which Work opens. Reactive. */
    startWorkAsked: boolean;
    /** The ask ended: Work took it, or the person closed the Details it
     * opened. */
    onStartWorkEnded: () => void;
    onBack: () => void;
    onClose: () => void;
    /** Moves the ticket into a pane of its own; omitted where it is one. */
    onOwnPane?: () => void;
    /** Opens another issue of the connection from this ticket: here, or in
     * a pane of its own. */
    onOpenIssue: (issue: string, seed: TicketSeed, ownPane: boolean) => void;
    /** Where the content was scrolled to when the person left this ticket
     * for one it names (`scrollPosition`): Back returns there. */
    scrollAt?: number;
    /** Shows a pull request of the ticket's Work in the ticket's place
     * (`TicketTrail.openPullRequest`). */
    onOpenPullRequest: (pr: TicketPullRequestOpen) => void;
  }

  let { attachment, seed, board, computerName, project, onProject, offline, compact, shown, trail, placement, pane, focusAsked, onFocusTaken, startWorkAsked, onStartWorkEnded, onBack, onClose, onOwnPane, onOpenIssue, onOpenPullRequest, scrollAt = 0 }: Props = $props();

  let contentEl: HTMLElement | undefined = $state();

  /** How far the ticket's content is scrolled. */
  export function scrollPosition(): number {
    return contentEl?.scrollTop ?? 0;
  }

  // Back to a ticket returns to where it was left. Its text lays out
  // over several frames (Markdown, images in place), so the place is
  // sought again as the content grows, until it is reached or the person
  // scrolls or presses.
  $effect(() => {
    const scroller = contentEl;
    const inner = scroller?.firstElementChild;
    const target = scrollAt;
    if (!scroller || !inner || target <= 0) return;
    const seek = (): boolean => {
      scroller.scrollTop = target;
      return scroller.scrollTop >= target - 1;
    };
    if (seek()) return;
    const observer = new ResizeObserver(() => { if (seek()) end(); });
    const end = (): void => {
      observer.disconnect();
      for (const type of TAKES_SCROLL) scroller.removeEventListener(type, end);
    };
    observer.observe(inner);
    for (const type of TAKES_SCROLL) scroller.addEventListener(type, end, { passive: true });
    return end;
  });
  setTicketWriteSurface(() => shown);

  // The ticket a person opened takes the focus, so a key or a paste of
  // files goes to it; an open of the ticket shown asks again.
  let root: HTMLElement | undefined = $state();
  $effect(() => {
    if (!root || !focusAsked) return;
    untrack(onFocusTaken);
    root.focus({ preventScroll: true });
  });
  const ownPaneOffered = $derived(!!onOwnPane && ticketPanesOffered());

  const NARROW_PX = 720;

  const ticketState = $derived(attachment.current);
  const detail = $derived(ticketState?.detail ?? null);
  const card: CardView | null = $derived(detail?.card ?? seed.card);
  // The ticket's tracker, held through a reconnect until an answer says
  // otherwise (stores/trackerTicket.svelte.ts, `trackers`). Jira's own
  // controls (the type, the estimate, poker, attachments, Log time) show
  // on a Jira ticket only, never before its computer first answers.
  const tracker = $derived(attachment.tracker);
  const jira = $derived(tracker?.kind === 'jira');
  // The ticket's key, empty until a pane restored with none reads it:
  // Copy key waits for it. (The commands that write the ticket, Log time
  // among them, show only with its detail, which names its key.)
  const ticketKey = $derived(card?.key || seed.key);
  const ctx: TicketWriteContext = $derived({ key: attachment.key, ref: attachment.ref, label: ticketKey || 'this ticket' });
  const section = (id: string) => ({ backend: attachment.ref.backend, connection: attachment.ref.connection, section: id });

  // The targets of the narrow row's fields, whose notes the row shows.
  const CARD_TARGETS = ['status', fieldTarget('assignee'), fieldTarget('priority'), 'points'] as const;

  // Undefined until the screen measured itself: until then it lays out
  // wide whatever its width, without Work, whose mount reads the ticket's
  // pull requests and which a narrow screen would unmount at once.
  let width = $state<number | undefined>();
  const measured = $derived(width !== undefined);
  const narrow = $derived(measured && width! > 0 && width! < NARROW_PX);
  // The Details rail over a narrow ticket, opened by the person; a change
  // of layout closes it.
  let railOpened = $derived.by(() => (void narrow, false));
  // A Start work asked for goes to the Work of the layout the screen
  // settles on, so not before it measured itself: the rail's, or over a
  // narrow ticket the Details rail's, which opens for it (the narrow
  // content holds no Work) and stays open once Work takes the ask
  // (`startWorkTaken`). Closing those Details ends the ask
  // (`closeDetails`).
  const railOpen = $derived(narrow && (railOpened || startWorkAsked));
  const workAsked = $derived(startWorkAsked && measured);
  function startWorkTaken(): void {
    if (narrow) railOpened = true;
    onStartWorkEnded();
  }
  function closeDetails(): void {
    railOpened = false;
    if (startWorkAsked) onStartWorkEnded();
  }

  // The parent's own menu, on a right-click or long press of its chip:
  // what it opens is the parent, never this ticket.
  // What it names outlives the menu's close, which runs before its row acts.
  let parentMenu = $state<{ x: number; y: number; parent: NonNullable<CardView['parent']> } | null>(null);
  let parentMenuOpen = $state(false);
  function parentSeed(parent: NonNullable<CardView['parent']>): TicketSeed {
    return { key: parent.key ?? '', title: parent.title ?? '', card: null };
  }
  function openParentMenu(event: MouseEvent, parent: NonNullable<CardView['parent']>): void {
    event.preventDefault();
    event.stopPropagation();
    parentMenu = { x: event.clientX, y: event.clientY, parent };
    parentMenuOpen = true;
  }
  const keyText = $derived(ticketKey || 'Ticket');

  /** One step back inside the ticket: the Details rail over a narrow
   * ticket closes. False when there is none, and the pane steps on. */
  export function stepBack(): boolean {
    if (!railOpen) return false;
    closeDetails();
    return true;
  }

  /** Whether `stepBack` has a step to take; reactive. */
  export function hasStepBack(): boolean {
    return railOpen;
  }

  // The names fields go by, for a refusal naming them.
  function fieldName(id: string): string {
    return detail?.fields.find((f) => f.id === id)?.name ?? cardFieldName(id);
  }

  function editField(field: string, edit: FieldEditInput): void {
    void editTicketFields(ctx, fieldTarget(field), [edit]);
  }

  // The status: the moves the view holds, no tracker call. A move whose
  // screen takes fields opens their form first (`openTicketMove`).
  const moveForm = $derived(ticketMoveDraft(ctx.key));
  const statusEditor: FieldEditor | null = $derived(detail ? {
    kind: 'pick',
    checked: new Set<string>(),
    load: async () => ({ items: moveItems(detail.moves, detail.card.status.id, (status) => markGroup(regroups, status)), more: false }),
    onPick: (item: PickItem | null) => {
      const move = item && detail.moves.find((m) => m.id === item.id);
      if (!move) return;
      if (!move.fields?.length) {
        void moveTicket(ctx, move.id);
        return;
      }
      openTicketMove(ctx.key, move);
    },
  } : null);

  // The sprint (Linear's cycle): the open sprints of the boards the
  // ticket is on, read from its computer when the list opens, so a sprint
  // made or started since is offered. A pick moves it there; Backlog takes
  // it out of the open sprint it is in.
  let sprintsOffered: readonly SprintChoiceView[] = [];
  const sprintEditor: FieldEditor | null = $derived(detail && plansSprints(detail.rows) ? {
    kind: 'pick',
    checked: openSprints(detail.sprints),
    clearLabel: 'Backlog',
    load: async (text: string) => {
      sprintsOffered = await sprintChoices(ctx);
      const find = text.trim().toLowerCase();
      return {
        items: sprintsOffered
          .filter((sp) => sp.name.toLowerCase().includes(find))
          .map((sp) => ({ id: sp.id, name: sp.name, description: sp.state === 'active' ? 'Active' : 'Planned' })),
        more: false,
      };
    },
    onPick: (item: PickItem | null) => {
      if (item) {
        const to = sprintsOffered.find((sp) => sp.id === item.id);
        if (to && !openSprints(detail.sprints).has(to.id)) void moveTicketToSprint(ctx, to.board, to.id);
        return;
      }
      const board = backlogBoard(detail.sprints, sprintsOffered);
      if (board) void moveTicketToSprint(ctx, board, null);
    },
  } : null);

  // A field the ticket holds: its edit is saved at once.
  function targetOf(field: string, value: FieldValueView): EditorTarget {
    return ticketTarget(value, (text) => fieldChoices(ctx, field, text), (edit) => editField(field, edit));
  }

  // The card's four fields, edited as a Board card edits them.
  const assigneeEditor: FieldEditor | null = $derived(detail ? cardEditor(ctx, detail.card, 'assignee', null, jira) : null);
  const priorityEditor: FieldEditor | null = $derived(detail ? cardEditor(ctx, detail.card, 'priority', null, jira) : null);
  const typeEditor: FieldEditor | null = $derived(detail ? cardEditor(ctx, detail.card, 'type', null, jira) : null);
  // Linear's labels are its own list to pick from. Jira's are typed
  // values, several to a field, which no editor in place takes.
  const labelEditor: FieldEditor | null = $derived(detail && tracker?.kind === 'linear' ? labelsEditor(ctx, detail.card) : null);
  const labelsText = $derived((card?.labels ?? []).map((l) => l.name || l.id).join(', '));
  // The header's type mark opens the same picker as the rail's Type row.
  let typeMarkButton: HTMLButtonElement | undefined = $state();
  let typeMarkPicking = $state(false);

  // Points are the row of the board the ticket was opened from when that
  // board has estimates, else of the first board that has them, as an
  // agent reads them (`ticketRow`).
  const row = $derived(ticketRow(detail?.rows, board));
  // The row the ticket's estimate is set on: points, or hours typed for a
  // board that estimates in time (the tracker takes seconds).
  const estimateRow = $derived(row && row.unit !== 'none' ? row : null);
  const pointsName = $derived(pointsLabel(row?.unit ?? ''));
  const pointsEditor: FieldEditor | null = $derived(detail && estimateRow ? cardEditor(ctx, detail.card, 'points', estimateRow, jira) : null);
  const pointsText = $derived(row ? formatEstimate(row.estimate, row.unit) ?? '' : '');
  // The narrow ticket's one row shows values with no names, so points
  // say their unit there as a column's header does.
  const pointsInRow = $derived(pointsText && row?.unit === 'points' ? `${pointsText} pts` : pointsText);
  const pointsPending = $derived(ticketWrite(ctx.key, 'points')?.pending ?? false);

  // Open in the tracker and Copy link take a web page's address only.
  const trackerURL = $derived(safeExternalURL(detail?.url));
  const mediaTicket: TrackerAttachmentTicket = $derived({ key: attachment.key, ref: attachment.ref, url: trackerURL ?? '' });
  // The files the ticket's text names show as its attachments.
  setContext(TRACKER_MEDIA_CONTEXT, trackerMediaReader(() => (detail ? { ticket: mediaTicket, attachments: detail.attachments ?? [] } : null)));

  // A link in the ticket's text to another ticket of its tracker (an
  // address that differs from this ticket's only from the key on) opens
  // that ticket here, found by its key.
  setTicketTextLink((href, ownPane) => {
    const named = ticketLinkOf(href);
    const own = trackerURL ? ticketLinkOf(trackerURL) : null;
    if (!named || !own || named.base !== own.base) return false;
    if (named.key !== own.key) void openByKey(named.key, ownPane);
    return true;
  });

  async function openByKey(key: string, ownPane: boolean): Promise<void> {
    try {
      const view = await withBackendTarget(attachment.ref.backend, () => TrackerLookup(attachment.ref.connection, [key]));
      const found = view.found?.find((m) => m.key === key)?.card;
      if (found) onOpenIssue(found.id, { key: found.key, title: found.title, card: null }, ownPane);
      else addToast('error', `${key} cannot open: its tracker has no ticket with that key.`);
    } catch (err) {
      addErrorToast(`${key} cannot open: ${userFacingError(err)}`, err);
    }
  }

  // A tracker that stores files takes them: a pick, a drop or a paste.
  const canAttach = $derived(jira && !!detail);
  const attachmentsOpen = $derived(ticketSectionOpen(section('attachments'), true));
  let attachmentsSection: TicketAttachments | undefined = $state();
  function attach(files: readonly File[]): void {
    if (files.length === 0) return;
    void reveal('attachments');
    setTicketSectionOpen(section('attachments'), true);
    attachTicketFiles(ctx, files);
  }
  let dropping = $state(false);
  function onDragOver(event: DragEvent): void {
    if (!canAttach || !hasFilePayload(event)) return;
    event.preventDefault();
    if (event.dataTransfer) event.dataTransfer.dropEffect = 'copy';
    dropping = true;
  }
  function onDragLeave(event: DragEvent): void {
    if (event.relatedTarget instanceof Node && (event.currentTarget as HTMLElement).contains(event.relatedTarget)) return;
    dropping = false;
  }
  function onDrop(event: DragEvent): void {
    dropping = false;
    if (!canAttach || !hasFilePayload(event)) return;
    event.preventDefault();
    attach(Array.from(event.dataTransfer?.files ?? []));
  }
  // A paste's files are attached; its text stays the editor's.
  function onPaste(event: ClipboardEvent): void {
    if (!canAttach) return;
    const files = clipboardFiles(event);
    if (files.length === 0) return;
    if (!event.clipboardData?.types.includes('text/plain')) event.preventDefault();
    attach(files);
  }

  // The setup of the ticket's project, held below (the project's pins).
  const setupState = $derived(project ? trackerSetupOf(project) : null);
  // Planning poker is on unless the project turned it off (Settings >
  // Issues > Points and credit). Until the setup is read, and while it
  // cannot be, nothing is asked, so a project that turned it off asks
  // nothing.
  const pokerAllowed = $derived(!project || (setupState?.view != null && pokerOn(setupState.view.setup)));

  // Planning poker, on a Jira site that has it, unless the ticket's
  // project turned it off (`pokerAllowed`): the store's poker support
  // rules decide when it is asked. The ticket asks when it shows its body;
  // a reconnect drops the body and the store's answer, so the body's return
  // asks again. Off, the section and the menu's entries are not there, so
  // the votes are not followed and the ticket store drops those it held.
  const hasDetail = $derived(!!detail);
  const pokerSupport = $derived(!jira ? null : trackerPokerSupport(attachment.ref.backend, attachment.ref.connection));
  function askPokerSupport(): void {
    askTrackerPokerSupport(attachment.ref.backend, attachment.ref.connection);
  }
  $effect(() => {
    if (!jira || !hasDetail || !pokerAllowed) return;
    untrack(askPokerSupport);
  });
  const pokerOffered = $derived(hasDetail && pokerAllowed && pokerSupport !== null && typeof pokerSupport === 'object' && 'available' in pokerSupport && pokerSupport.available);
  const pokerSupportFailure = $derived(hasDetail && pokerAllowed && pokerSupport !== null && typeof pokerSupport === 'object' && 'failed' in pokerSupport ? pokerSupport.failed : null);
  const pokerOpen = $derived(ticketSectionOpen(section('poker'), false));
  const pokerPending = $derived(ticketWrite(ctx.key, 'poker')?.pending ?? false);
  // A revealed round's values, which the menu offers as the estimate as
  // the section does; known only while the section follows the votes.
  const pokerView = $derived(ticketState?.poker?.view ?? null);
  const pokerEstimates = $derived(pokerView?.loaded && pokerView.revealed ? pokerResult(pokerView.votes ?? []) : []);
  let pokerBody: TicketPoker | undefined = $state();
  async function openPoker(then: (body: TicketPoker) => void): Promise<void> {
    setTicketSectionOpen(section('poker'), true);
    try {
      await loadPoker();
    } catch {
      // The section says the code could not load.
      return;
    }
    await tick();
    if (pokerBody) then(pokerBody);
  }
  function revealVotes(): void {
    setTicketSectionOpen(section('poker'), true);
    void revealTicketPoker(ctx);
  }

  // Log time: the Time screen's form, filled with this ticket and today,
  // as the person's account on the connection. While a re-subscribe has
  // not confirmed that account, the form stays with what was typed and
  // sends nothing; an answer with no account closes it for good.
  function closeLogTime(reason?: PopoverCloseReason): void {
    logging = false;
    restorePickerFocus(reason, { triggerEl: menuButton?.querySelector('button') ?? undefined });
  }
  const account = $derived(tracker?.account ?? null);
  const timeCtx = $derived(account ? { backend: attachment.ref.backend, connection: attachment.ref.connection, author: account, computer: computerName } : null);
  const timeWaiting = $derived(tracker && !tracker.confirmed ? `Waiting for ${computerName} to confirm your account.` : undefined);
  const loggable = $derived(timeCtx !== null);
  let logging = $derived.by(() => (void loggable, false));
  const logTicket = $derived({ issue: attachment.ref.issue, key: ticketKey, title: card?.title || seed.title });

  // A field of the ticket's own, changed in place.
  const editorOf = (f: FieldView): FieldEditor | null => fieldEditor(f, targetOf(f.id, f.value));

  // The project's pins (docs/specs/issues.md, "Ticket"): the setup of the
  // ticket's project, held while the ticket shows (stores/trackerSetup),
  // orders the rail's fields and the sections, on every ticket of the
  // project at once. A ticket with no project, a setup not read and pins
  // a newer build saved show the ticket's default and offer no pin.
  $effect(() => {
    const p = project;
    if (!p) return;
    return untrack(() => acquireTrackerSetup(p));
  });
  const pinsNewer = $derived(setupState?.view?.newer?.includes('ticket_pins') ?? false);
  const NO_PINS: TicketPins = { fields: null, sections: null };
  const pins = $derived(tracker && !pinsNewer ? ticketPinsOf(setupState?.view?.setup, tracker.kind, tracker.site) : NO_PINS);
  const projectName = $derived(project ? getProjectLabelText(project) || 'this project' : '');
  // The statuses' marks draw the project's status groups; a ticket with
  // no project draws the tracker's.
  const regroups = $derived(project && tracker ? trackerRegroupsOf(project, tracker.kind, tracker.site) : undefined);
  // A due date that has passed is said on a ticket that is not done.
  const done = $derived(card ? markGroup(regroups, card.status) === 'done' : false);
  const pinsUnreadable = $derived(setupState && setupState.view === null && setupState.error !== null ? userFacingError(setupState.error) : null);
  // Why a pin takes no press now: undefined when it does, null when no pin
  // is offered.
  const operateGrant = $derived(projectScopeGrant('tracker:operate', project));
  const pinBlocked = $derived.by((): string | undefined | null => {
    if (!project || !tracker || !setupState?.view || pinsNewer) return null;
    if (operateGrant === 'refused') return `This device may not change the pins of ${projectName}.`;
    if (operateGrant !== 'granted') return grantBlockedTitle(operateGrant);
    if (setupState.saving) return `Saving the pins of ${projectName}…`;
    if (!setupState.current) return `Reading the pins of ${projectName}…`;
    return undefined;
  });

  /** The pin of a field or a section, by ID and name; none on a Linear
   * ticket's fields, whose list is fixed. */
  function pinOf(kind: 'fields' | 'sections', id: string, name: string, pinned: boolean): PinControl | undefined {
    if (pinBlocked === null || (kind === 'fields' && !jira)) return undefined;
    return { pinned, label: `${pinned ? 'Unpin' : 'Pin'} ${name} for ${projectName}`, blocked: pinBlocked, toggle: () => void togglePin(kind, id, name, !pinned) };
  }

  // A pin is the project's: every open ticket of it shows the setup as
  // stored after the save, refused or not, and a refusal or failure is
  // said in a toast, since the control may be gone when it answers.
  async function togglePin(kind: 'fields' | 'sections', id: string, name: string, pin: boolean): Promise<void> {
    const p = project;
    const t = tracker;
    if (!p || !t) return;
    const what = `${name} for ${getProjectLabelText(p) || 'this project'}`;
    try {
      const outcome = await editTrackerSetup(p, (setup) => withTicketPin(setup, t.kind, t.site, kind, id, pin, hasAttachments));
      if (outcome.kind === 'refused') addToast('error', `${what} was not ${pin ? 'pinned' : 'unpinned'}. ${asSentence(outcome.sentence)}`);
    } catch (err) {
      addErrorToast(`Could not ${pin ? 'pin' : 'unpin'} ${what}: ${userFacingError(err)}`, err);
    }
  }

  const hasAttachments = $derived(jira || (detail?.attachments?.length ?? 0) > 0);
  const layout = $derived(detail ? ticketSections(detail.fields, pins.sections, hasAttachments) : null);
  function sectionName(id: string): string {
    if (id === 'description') return 'Description';
    if (id === 'links') return 'Linked tickets';
    if (id === 'attachments') return 'Attachments';
    return detail?.fields.find((f) => f.id === id)?.name ?? id;
  }
  const foldedNames = $derived(layout ? layout.folded.map(sectionName).join(', ') : '');
  const moreOpen = $derived(ticketSectionOpen(section('more-sections'), false));
  /** Opens the line of unpinned sections when section `id` is in it, so
   * a menu row or a drop reaches the section. */
  async function reveal(id: string): Promise<void> {
    if (moreOpen || !layout?.folded.includes(id)) return;
    setTicketSectionOpen(section('more-sections'), true);
    await tick();
  }
  const fieldsOpen = $derived(ticketSectionOpen(section('more-fields'), false));
  let fieldFind = $state('');
  // A list this long is searched; a shorter one is read at a glance.
  const FIND_FIELDS_FROM = 8;
  // The field the points row shows is not a row of its own.
  const pointsFieldId = $derived(row && row.unit !== 'none' ? row.field ?? '' : '');
  const railAll = $derived(detail ? railFields(detail.fields, jira ? pins.fields : null, '', pointsFieldId) : null);
  const otherCount = $derived(railAll?.more.length ?? 0);
  const finds = $derived(otherCount >= FIND_FIELDS_FROM);
  const rail = $derived(detail ? railFields(detail.fields, jira ? pins.fields : null, finds ? fieldFind : '', pointsFieldId) : null);
  const filledCount = $derived(railAll?.more.filter((f) => isFilled(f.value)).length ?? 0);
  const missingFields = $derived(pinBlocked === null ? [] : railAll?.missing ?? []);
  const missingSections = $derived(pinBlocked === null ? [] : layout?.missing ?? []);

  function saveText(field: string) {
    return (markdown: string, from: string) => editTicketFields(ctx, fieldTarget(field), [{ field, markdown: { markdown, from } }]);
  }

  let activity = $state<'comments' | 'history'>('comments');
  const order = $derived(ticketCommentOrder());

  // Controls the menu reaches.
  let statusField: TicketField | undefined = $state();
  let assigneeField: TicketField | undefined = $state();
  let priorityField: TicketField | undefined = $state();
  let pointsField: TicketField | undefined = $state();
  let statusRow: TicketField | undefined = $state();
  let assigneeRow: TicketField | undefined = $state();
  let priorityRow: TicketField | undefined = $state();
  let pointsRow: TicketField | undefined = $state();
  let typeField: TicketField | undefined = $state();
  let descriptionText: TicketText | undefined = $state();
  let titleText: TicketTitle | undefined = $state();
  let comments: TicketComments | undefined = $state();
  let linksSection: TicketLinks | undefined = $state();

  async function change(which: 'status' | 'assignee' | 'priority' | 'points' | 'type'): Promise<void> {
    if (narrow && which !== 'type') {
      ({ status: statusRow, assignee: assigneeRow, priority: priorityRow, points: pointsRow })[which]?.edit();
      return;
    }
    if (narrow) {
      railOpened = true;
      await tick();
    }
    ({ status: statusField, assignee: assigneeField, priority: priorityField, points: pointsField, type: typeField })[which]?.edit();
  }

  async function addComment(): Promise<void> {
    activity = 'comments';
    await tick();
    comments?.focusBox();
  }

  // The app's one opener of a web link: this browser for a page served
  // to another machine, the computer's browser otherwise.
  async function openInTracker(): Promise<void> {
    if (!trackerURL || !(await handleExternalURL(trackerURL))) addToast('error', `Could not open ${ctx.label} in the tracker: it has no web address.`);
  }

  async function copy(text: string, what: string): Promise<void> {
    if (!(await copyToClipboard(text))) addToast('error', `Could not copy the ${what}.`);
  }

  function refresh(): void {
    void refreshTrackerTicket(attachment.key);
    refreshFormReads(attachment.ref.backend, attachment.ref.connection);
  }

  let menu = $state<{ x: number; y: number } | null>(null);
  let menuButton: HTMLElement | undefined = $state();
  function openMenu(event: MouseEvent): void {
    event.preventDefault();
    menu = { x: event.clientX, y: event.clientY };
  }
  function openMenuFromButton(): void {
    const rect = menuButton?.getBoundingClientRect();
    menu = rect ? { x: rect.left, y: rect.bottom + 4 } : { x: 0, y: 0 };
  }
  function run(action: () => void | Promise<void>): void {
    menu = null;
    void action();
  }

  // Captured once per failure, so Details and copy describe the one shown.
  const refreshNotice = $derived(ticketState?.refreshNotice ?? null);
  const refreshError = $derived(refreshNotice?.kind === 'failed' ? refreshNotice.error : null);
  const captureRefreshFailure = createErrorCapture({ context: 'Could not refresh the ticket' });
  // Captured when the failure arrives, so the backend log is read then even while it is hidden.
  $effect(() => {
    if (refreshError) captureRefreshFailure(refreshError);
  });
  const refreshFailure: CapturedError | null = $derived(refreshError ? untrack(() => captureRefreshFailure(refreshError)) : null);
  // Dismissing hides it until the next failure.
  const readError = $derived(ticketState?.readError ?? null);
  const captureReadFailure = createErrorCapture({ context: "Could not read the ticket from this computer's copy" });
  $effect(() => {
    if (readError) captureReadFailure(readError);
  });
  let readFailure: CapturedError | null = $derived(readError ? untrack(() => captureReadFailure(readError)) : null);

  const notFound = $derived(ticketState?.failure?.kind === 'not_found');

  function lastRead(at: number): string {
    return at > 0 ? `Last read ${relativeTime(at, 'locale', attachment.ref.backend)}.` : 'Not read yet.';
  }

  // Under compact the pane's header holds Back, and it closes the ticket.
  const backShown = $derived(!compact && trail > 0);
</script>

{#snippet cardFields(rail: boolean)}
  <TicketField bind:this={() => (rail ? statusField : statusRow), (v) => { if (rail) statusField = v; else statusRow = v; }} label="Status" field="status" value={card?.status.name ?? ''} editor={statusEditor} ticketKey={ctx.key} target="status" {fieldName} inline={!rail}>
    {#snippet mark()}<StatusMark group={card ? markGroup(regroups, card.status) : undefined} />{/snippet}
  </TicketField>
  <TicketField bind:this={() => (rail ? assigneeField : assigneeRow), (v) => { if (rail) assigneeField = v; else assigneeRow = v; }} label="Assignee" field="assignee" value={card?.assignee ? card.assignee.name || 'Unknown user' : ''} editor={assigneeEditor} ticketKey={ctx.key} target={fieldTarget('assignee')} {fieldName} inline={!rail} />
  <TicketField bind:this={() => (rail ? priorityField : priorityRow), (v) => { if (rail) priorityField = v; else priorityRow = v; }} label="Priority" field="priority" value={card?.priority?.name ?? ''} editor={priorityEditor} ticketKey={ctx.key} target={fieldTarget('priority')} {fieldName} inline={!rail}>
    {#snippet mark()}<PriorityIcon priority={card?.priority} testId="ticket-priority-mark" />{/snippet}
  </TicketField>
  {#if row && row.unit !== 'none'}
    <TicketField bind:this={() => (rail ? pointsField : pointsRow), (v) => { if (rail) pointsField = v; else pointsRow = v; }} label={pointsName} field="points" value={rail ? pointsText : pointsInRow} editor={pointsEditor} ticketKey={ctx.key} target="points" {fieldName} inline={!rail} />
  {/if}
{/snippet}

{#snippet ticketSection(id: string, pinned: boolean)}
  {#if detail}
    {@const pin = pinOf('sections', id, sectionName(id), pinned)}
    {#if id === 'description'}
      <TicketText
        bind:this={descriptionText}
        field="description"
        title="Description"
        markdown={shownText(detail, 'description')}
        editable={true}
        open={null}
        onSave={saveText('description')}
        ticketKey={ctx.key}
        target={fieldTarget('description')}
        {fieldName}
        {pin}
      />
    {:else if id === 'links'}
      <TicketLinks
        bind:this={linksSection}
        {ctx}
        links={detail.links ?? []}
        parts={detail.children ?? []}
        moreParts={detail.more_children ?? false}
        partsName={tracker?.kind === 'linear' ? 'Sub-issues' : 'Subtasks'}
        webLinks={detail.web_links ?? []}
        {regroups}
        {onOpenIssue}
        {pin}
      />
    {:else if id === 'attachments'}
      <TicketAttachments
        bind:this={attachmentsSection}
        {ctx}
        ticket={mediaTicket}
        attachments={detail.attachments ?? []}
        {canAttach}
        open={attachmentsOpen}
        onFold={(open) => setTicketSectionOpen(section('attachments'), open)}
        {pin}
      />
    {:else}
      {@const f = detail.fields.find((o) => o.id === id)}
      {#if f}
        {@const sid = section(f.id)}
        <TicketText
          field={f.id}
          title={f.name}
          markdown={shownText(detail, f.id)}
          editable={f.editable ?? false}
          open={ticketSectionOpen(sid, true)}
          onFold={(open) => setTicketSectionOpen(sid, open)}
          onSave={saveText(f.id)}
          ticketKey={ctx.key}
          target={fieldTarget(f.id)}
          {fieldName}
          {pin}
        />
      {/if}
    {/if}
  {/if}
{/snippet}

{#snippet pinMissing(kind: 'fields' | 'sections', id: string)}
  {@const pin = pinOf(kind, id, id, true)}
  {#if pin}
    <div class="group/pin flex min-w-0 items-center gap-2 py-1 text-sm" data-testid="ticket-pin-missing" data-kind={kind} data-id={id}>
      <span class="min-w-0 truncate text-xs text-fg-muted">{id}</span>
      <span class="flex-1 text-xs text-fg-muted">Pinned for {projectName}, not on this ticket</span>
      <TicketPin {pin} testId="ticket-pin-missing-unpin" />
    </div>
  {/if}
{/snippet}

{#snippet otherField(f: FieldView, pinned: boolean)}
  <TicketField
    label={f.name}
    field={f.id}
    value={fieldShown(f.value)}
    href={fieldLink(f.value)}
    warning={!done && pastDue(f.id, f.value, new Date()) ? 'Past due' : ''}
    editor={editorOf(f)}
    ticketKey={ctx.key}
    target={fieldTarget(f.id)}
    {fieldName}
    pin={pinOf('fields', f.id, f.name, pinned)}
  />
{/snippet}

{#snippet railBody()}
  {#if pinsUnreadable}
    <p class="mb-1 text-xs text-error" role="alert" data-testid="ticket-pins-error">The pins of {projectName} cannot be read: {pinsUnreadable}</p>
  {:else if pinsNewer}
    <p class="mb-1 text-xs text-warning" data-testid="ticket-pins-newer">A newer version of Agent Overflow saved the pins of {projectName}, so this ticket shows its default order. Update the app on this computer to change them here.</p>
  {/if}
  <div class="flex flex-col gap-0.5" data-testid="ticket-fields">
    {#if jira}
      <TicketField bind:this={typeField} label="Type" field="type" value={card?.type?.name ?? ''} editor={typeEditor} ticketKey={ctx.key} target={fieldTarget('type')} {fieldName}>
        {#snippet mark()}<TypeIcon type={card?.type} testId="ticket-type-mark-rail" />{/snippet}
      </TicketField>
    {/if}
    {@render cardFields(true)}
    {#if detail?.sprints.length || sprintEditor}
      <TicketField label={tracker?.kind === 'linear' ? 'Cycle' : 'Sprint'} field="sprint" value={sprintNames(detail?.sprints ?? [])} emptyText="Backlog" editor={sprintEditor} ticketKey={ctx.key} target="sprint" {fieldName} />
    {/if}
    {#if card?.parent}
      <TicketField label="Parent" field="parent" value={card.parent.key ? `${card.parent.key} ${card.parent.title ?? ''}` : card.parent.title ?? ''} editor={null} ticketKey={ctx.key} target="parent" {fieldName} />
    {/if}
    {#if card?.labels?.length || labelEditor}
      <TicketField label="Labels" field="labels" value={labelsText} editor={labelEditor} ticketKey={ctx.key} target={fieldTarget('labels')} {fieldName} />
    {/if}
    {#each rail?.pinned ?? [] as f (f.id)}
      {@render otherField(f, true)}
    {/each}
    {#if detail && (otherCount > 0 || missingFields.length > 0)}
      <button
        type="button"
        class="mt-2 inline-flex items-center gap-1 self-start rounded-[var(--radius-control)] px-1 text-xs text-fg-muted hover:bg-surface-1 hover:text-fg compact:min-h-9 compact:select-none"
        aria-expanded={fieldsOpen}
        data-testid="ticket-more-fields"
        onclick={() => setTicketSectionOpen(section('more-fields'), !fieldsOpen)}
      >
        <Icon icon={fieldsOpen ? ChevronDown : ChevronRight} size={12} strokeWidth={2} />
        {#if otherCount > 0}{otherCount} more {otherCount === 1 ? 'field' : 'fields'}, {filledCount} filled{:else}{missingFields.length} pinned, not on this ticket{/if}
      </button>
      {#if fieldsOpen}
        {#if finds}
          <input
            class="my-1 rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-2 py-1 text-sm text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
            placeholder="Find a field"
            aria-label="Find a field"
            data-testid="ticket-field-find"
            bind:value={fieldFind}
          />
        {/if}
        {#each rail?.more ?? [] as f (f.id)}
          {@render otherField(f, false)}
        {:else}
          <p class="text-xs text-fg-muted">No field matches.</p>
        {/each}
        {#each missingFields as id (id)}
          {@render pinMissing('fields', id)}
        {/each}
      {/if}
    {/if}
  </div>
  {#if measured}
    <TicketWork {attachment} {project} {onProject} me={account} startWorkAsked={workAsked} onStartWorkTaken={startWorkTaken} {onOpenPullRequest} />
  {/if}
{/snippet}

{#snippet content()}
  {#if moveForm?.bases && detail}
    <TicketMoveForm {ctx} form={moveForm} bases={moveForm.bases} fields={detail.fields} {fieldName} onOpenTracker={() => { void openInTracker(); }} />
  {/if}
  {#if narrow}
    <div class="flex flex-col gap-0.5 border-b border-border-subtle pb-2" data-testid="ticket-narrow-row">
      <div class="flex min-w-0 items-center gap-1">
        {@render cardFields(false)}
      </div>
      {#each CARD_TARGETS as target (target)}
        <TicketWriteNote ticketKey={ctx.key} {target} {fieldName} />
      {/each}
    </div>
  {/if}
  {#if detail}
    {#each layout?.shown ?? [] as id (id)}
      {@render ticketSection(id, true)}
    {/each}
    {#if layout && (layout.folded.length > 0 || missingSections.length > 0)}
      <div class="flex flex-col gap-3">
        <button
          type="button"
          class="inline-flex min-w-0 max-w-full items-center gap-1 self-start rounded-[var(--radius-control)] px-1 text-sm text-fg-muted hover:bg-surface-1 hover:text-fg compact:min-h-9 compact:select-none"
          aria-expanded={moreOpen}
          data-testid="ticket-more-sections"
          onclick={() => setTicketSectionOpen(section('more-sections'), !moreOpen)}
        >
          <Icon icon={moreOpen ? ChevronDown : ChevronRight} size={13} strokeWidth={2} />
          {#if layout.folded.length > 0}
            <span class="truncate">{layout.folded.length} more {layout.folded.length === 1 ? 'section' : 'sections'}: {foldedNames}</span>
          {:else}
            <span class="truncate">{missingSections.length} pinned, not on this ticket</span>
          {/if}
        </button>
        {#if moreOpen}
          {#each layout.folded as id (id)}
            {@render ticketSection(id, false)}
          {/each}
          {#each missingSections as id (id)}
            {@render pinMissing('sections', id)}
          {/each}
        {/if}
      </div>
    {/if}
    {#if pokerOffered}
      <section class="flex flex-col gap-1.5" data-testid="ticket-poker-section">
        <button
          type="button"
          class="inline-flex min-w-0 items-center gap-1 self-start rounded-[var(--radius-control)] px-1 text-sm font-medium text-fg hover:bg-surface-1 compact:min-h-9 compact:select-none"
          aria-expanded={pokerOpen}
          data-testid="ticket-poker-fold"
          onclick={() => setTicketSectionOpen(section('poker'), !pokerOpen)}
        >
          <Icon icon={pokerOpen ? ChevronDown : ChevronRight} size={13} strokeWidth={2} />
          Planning poker
        </button>
        {#if pokerOpen}
          {#await loadPoker()}
            <p class="px-1 text-xs text-fg-muted" data-testid="ticket-poker-loading">Opening planning poker…</p>
          {:then mod}
            <mod.default
              bind:this={pokerBody}
              {attachment}
              {ctx}
              poker={ticketState?.poker ?? null}
              onSetEstimate={estimateRow ? (value) => { if (estimateRow) saveEstimate(ctx, estimateRow, value); } : null}
              hours={estimateRow?.unit === 'time'}
            />
          {:catch err}
            <p class="px-1 text-xs text-error" role="alert" data-testid="ticket-poker-load-error">Planning poker could not load: {errString(err)}. Reload the window to try again.</p>
          {/await}
        {/if}
      </section>
    {:else if pokerSupportFailure !== null}
      <!-- Poker is an extra of the ticket: a site that could not be asked
           about it says so in one muted line, not as the ticket's error. -->
      <section class="flex flex-wrap items-center gap-x-2 gap-y-1 px-1 text-xs text-fg-muted" data-testid="ticket-poker-section">
        <p class="min-w-0 wrap-anywhere" role="status" data-testid="ticket-poker-support-error">Could not find out whether this site has planning poker: {pokerSupportFailure}</p>
        <Button size="sm" variant="ghost" testId="ticket-poker-support-retry" onclick={askPokerSupport}>Retry</Button>
      </section>
    {/if}
    <section class="flex flex-col gap-2" data-testid="ticket-activity">
      <div class="flex items-center gap-2">
        <span class="text-sm font-medium text-fg">Activity</span>
        <Segmented
          ariaLabel="Activity"
          size="sm"
          value={activity}
          onChange={(next) => { activity = next; }}
          options={[{ value: 'comments', label: 'Comments' }, { value: 'history', label: 'History' }]}
        />
      </div>
      {#if activity === 'comments'}
        <TicketComments bind:this={comments} {ctx} {detail} earlier={ticketState!.earlier} {order} onOrder={setTicketCommentOrder} {fieldName} me={account} />
      {:else}
        <TicketHistory {detail} backend={attachment.ref.backend} />
      {/if}
    </section>
  {/if}
{/snippet}

<!-- svelte-ignore a11y_no_static_element_interactions -->
<div
  class="relative flex h-full min-h-0 min-w-0 flex-col bg-surface-0 focus:outline-none"
  bind:this={root}
  tabindex="-1"
  bind:clientWidth={width}
  data-testid="ticket-screen"
  data-issue={attachment.ref.issue}
  data-narrow={narrow ? '' : undefined}
  ondragover={onDragOver}
  ondragleave={onDragLeave}
  ondrop={onDrop}
  onpaste={onPaste}
>
  {#if dropping}
    <div class="pointer-events-none absolute inset-0 z-[3] flex items-center justify-center border-2 border-dashed border-accent bg-surface-0/80 text-sm text-fg" data-testid="ticket-drop">
      Drop the files to attach them to {ctx.label}
    </div>
  {/if}
  {#snippet typeMark()}
      {#if jira}
        <button
          bind:this={typeMarkButton}
          type="button"
          class="inline-flex shrink-0 items-center rounded-[var(--radius-control)] p-0.5 hover:bg-surface-1 focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:opacity-60 compact:min-h-9 compact:min-w-9 compact:justify-center"
          aria-label="Type: {card?.type?.name || 'None'}"
          aria-haspopup="menu"
          disabled={!typeEditor || (ticketWrite(ctx.key, fieldTarget('type'))?.pending ?? false)}
          data-testid="ticket-type-mark"
          onclick={() => { typeMarkPicking = true; }}
        >
          <TypeIcon type={card?.type} testId="ticket-type-mark-icon" />
        </button>
        {#if typeEditor?.kind === 'pick'}
          <TicketPicker
            anchor={typeMarkButton}
            open={typeMarkPicking}
            label="Type"
            load={typeEditor.load}
            checked={typeEditor.checked}
            multi={false}
            onPick={typeEditor.onPick}
            onClose={() => { typeMarkPicking = false; }}
          />
        {/if}
      {/if}
  {/snippet}
  {#snippet parentChip()}
      {#if card?.parent}
        {@const parent = card.parent}
        <button
          type="button"
          class="min-w-0 truncate rounded-sm bg-accent/10 px-1.5 text-[0.6875rem] text-accent hover:bg-accent/20 compact:min-h-9 compact:select-none"
          title="Open {parent.key || 'the parent'}"
          data-testid="ticket-parent"
          onclick={(event) => onOpenIssue(parent.id, parentSeed(parent), opensTicketPane(event))}
          oncontextmenu={(event) => openParentMenu(event, parent)}
        >{parent.key ? `${parent.key} ${parent.title ?? ''}` : parent.title}</button>
      {/if}
  {/snippet}
  {#snippet headerControls()}
      {#if !narrow}{@render parentChip()}{/if}
      <span class="flex-1"></span>
      {#if placement}
        <Segmented
          ariaLabel="Show the ticket"
          size="sm"
          value={placement.value}
          onChange={placement.set}
          options={[{ value: 'over', label: 'Over' }, { value: 'beside', label: 'Beside' }]}
        />
      {/if}
      {#if jira && estimateRow}
        <button
          type="button"
          class="inline-flex shrink-0 items-center gap-1 rounded-[var(--radius-control)] border border-border-subtle px-1.5 text-xs text-fg-muted hover:bg-surface-1 hover:text-fg disabled:opacity-60 compact:min-h-9 compact:select-none"
          aria-label="Estimate: {pointsText || 'none'}"
          title="Change the estimate"
          disabled={pointsPending}
          data-testid="ticket-estimate"
          onclick={() => { void change('points'); }}
        >Estimate <span class="tabular-nums text-fg">{pointsText || '–'}</span></button>
      {/if}
      {#if trackerURL}
        <IconButton label="Open in the tracker" size="sm" testId="ticket-open-tracker" onClick={() => { void openInTracker(); }}>
          {#snippet children()}<Icon icon={ExternalLink} size={13} strokeWidth={2} />{/snippet}
        </IconButton>
      {/if}
      <IconButton label="Refresh the ticket" size="sm" testId="ticket-refresh" disabled={!ticketState || ticketState.ended} onClick={refresh}>
        {#snippet children()}<Icon icon={RefreshCw} size={13} strokeWidth={1.75} class={ticketState?.refreshing ? 'animate-spin' : ''} />{/snippet}
      </IconButton>
      <span bind:this={menuButton} class="inline-flex">
        <IconButton label="Ticket actions" size="sm" testId="ticket-menu-button" ariaHaspopup="menu" onClick={openMenuFromButton}>
          {#snippet children()}<Icon icon={Ellipsis} size={14} strokeWidth={2} />{/snippet}
        </IconButton>
      </span>
  {/snippet}
  {#if pane}
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div oncontextmenu={openMenu}>
      <ToolPaneHeader
        paneId={pane.id}
        title={keyText}
        titleTestId="ticket-key"
        onPaneDragStart={pane.onDragStart}
        onBack={backShown ? onBack : undefined}
        backTestId="ticket-back"
      >
        <div class="flex min-w-0 flex-1 items-center gap-1.5">
          {@render typeMark()}
          {@render headerControls()}
        </div>
      </ToolPaneHeader>
    </div>
  {/if}
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <header class="relative flex flex-col gap-1 border-b border-border-subtle px-3 py-2" oncontextmenu={openMenu} data-testid="ticket-header">
    {#if !pane}
      <div class="flex min-w-0 items-center gap-1.5">
      {#if backShown}
        <IconButton label="Back" size="sm" testId="ticket-back" onClick={onBack}>
          {#snippet children()}<Icon icon={ArrowLeft} size={14} strokeWidth={2} />{/snippet}
        </IconButton>
      {/if}
        {@render typeMark()}
        <span class="shrink-0 text-sm tabular-nums text-fg-muted" data-testid="ticket-key">{keyText}</span>
        {@render headerControls()}
        {#if !compact}
          <IconButton label="Close the ticket" size="sm" testId="ticket-close" onClick={onClose}>
            {#snippet children()}<Icon icon={X} size={14} strokeWidth={2} />{/snippet}
          </IconButton>
        {/if}
      </div>
    {/if}
    <TicketTitle
      bind:this={titleText}
      title={card?.title || seed.title}
      editable={!!detail}
      onSave={(title) => editTicketFields(ctx, fieldTarget('title'), [{ field: 'title', typed: [title] }])}
      ticketKey={ctx.key}
      target={fieldTarget('title')}
      {fieldName}
    />
    {#if narrow && (detail || card?.parent)}
      <div class="flex min-w-0 items-center gap-2">
        {#if detail}
          <button type="button" class="inline-flex shrink-0 items-center gap-1 rounded-[var(--radius-control)] px-1.5 text-xs text-fg-muted hover:bg-surface-1 hover:text-fg compact:min-h-9 compact:select-none" aria-expanded={railOpen} data-testid="ticket-details" onclick={() => { if (railOpen) closeDetails(); else railOpened = true; }}>
            <Icon icon={PanelRight} size={12} strokeWidth={2} />Details
          </button>
        {/if}
        {@render parentChip()}
      </div>
    {/if}
  </header>

  {#if detail && ticketState?.ended}
    <p class="border-b border-border-subtle bg-surface-1 px-3 py-1.5 text-xs text-fg-muted" data-testid="ticket-ended">This ticket is no longer followed: its connection was turned off or removed. What shows is as it was last read.</p>
  {:else if detail && ticketState?.failure}
    <p class="border-b border-warning/30 bg-warning/10 px-3 py-1.5 text-xs text-warning" role="status" data-testid="ticket-failure">{ticketState.failure.message} {lastRead(ticketState.readAt)}</p>
  {/if}
  {#if attachment.error}
    <p class="border-b border-error/30 bg-error/10 px-3 py-1.5 text-xs text-error" role="alert" data-testid="ticket-subscribe-error">Could not open this ticket: {attachment.error}</p>
  {/if}
  {#if ticketState?.refreshNotice && ticketState.refreshNotice.kind !== 'failed'}
    <div class="flex items-center gap-2 border-b border-border-subtle bg-surface-1 px-3 py-1.5 text-xs text-fg-muted" role="status" data-testid="ticket-refresh-notice">
      <span class="min-w-0 flex-1">{ticketState.refreshNotice.message}</span>
      {#if ticketState.refreshNotice.kind === 'not_run'}
        <button type="button" class="shrink-0 text-accent hover:underline" onclick={refresh}>Refresh again</button>
      {/if}
      <IconButton label="Dismiss" size="xs" variant="tint" onClick={() => dismissTrackerTicketRefreshNotice(attachment.key)}>
        {#snippet children()}<Icon icon={X} size={12} strokeWidth={2.25} />{/snippet}
      </IconButton>
    </div>
  {/if}
  {#if refreshFailure}
    <ErrorNotice message="Could not refresh the ticket: {refreshFailure.report.reason}" captured={refreshFailure} onDismiss={() => dismissTrackerTicketRefreshNotice(attachment.key)} testId="ticket-refresh-error" />
  {/if}
  {#if readFailure}
    <ErrorNotice message="Could not read the ticket from this computer's copy: {readFailure.report.reason}" captured={readFailure} onDismiss={detail ? () => { readFailure = null; } : undefined} testId="ticket-read-error" />
  {/if}

  <div class="relative flex min-h-0 flex-1">
    <div bind:this={contentEl} class="pane-scroll-surface min-h-0 min-w-0 flex-1 overflow-y-auto focus:outline-none" tabindex="-1" data-pane-scroller data-testid="ticket-content">
      <RenderBoundary label="The ticket" testId="ticket-render-error">
        <div class="flex flex-col gap-4 px-3 py-3">
          {#if !detail && notFound}
            <p class="text-sm text-fg-muted" data-testid="ticket-not-found">{ticketState?.failure?.message}</p>
          {:else if !detail && ticketState?.ended}
            <p class="text-sm text-fg-muted" data-testid="ticket-ended-empty">This ticket cannot be shown: its connection was turned off or removed on {computerName}.</p>
          {:else if !detail && offline}
            <p class="text-sm text-fg-muted" role="status" data-testid="ticket-offline">{computerName} is not connected. The ticket shows when it connects.</p>
          {:else if !detail && ticketState?.failure}
            <p class="text-sm text-fg-muted" role="status" data-testid="ticket-failure-empty">{ticketState.failure.message} {lastRead(ticketState.readAt)}</p>
          {:else if !detail && !readFailure && !attachment.error}
            <p class="text-sm text-fg-muted" data-testid="ticket-opening">{ticketState ? 'Reading the ticket from the tracker…' : 'Opening the ticket…'}</p>
          {/if}
          {@render content()}
        </div>
      </RenderBoundary>
    </div>
    {#if !narrow}
      <aside class="w-72 shrink-0 overflow-y-auto border-l border-border-subtle px-3 py-3" data-testid="ticket-rail">
        {@render railBody()}
      </aside>
    {:else if railOpen}
      <aside class="absolute inset-y-0 right-0 z-[2] w-[min(20rem,90%)] overflow-y-auto border-l border-border-subtle bg-surface-0 px-3 py-3 shadow-menu" data-testid="ticket-rail">
        <div class="mb-1 flex items-center">
          <span class="text-sm font-medium text-fg">Details</span>
          <span class="flex-1"></span>
          <IconButton label="Close the details" size="sm" testId="ticket-details-close" onClick={closeDetails}>
            {#snippet children()}<Icon icon={X} size={14} strokeWidth={2} />{/snippet}
          </IconButton>
        </div>
        {@render railBody()}
      </aside>
    {/if}
  </div>
</div>

{#if parentMenuOpen && parentMenu}
  {@const parent = parentMenu.parent}
  <TicketRefMenu
    x={parentMenu.x}
    y={parentMenu.y}
    ariaLabel="Actions for {parent.key || parent.title || 'the parent'}"
    ticketKey={parent.key ?? ''}
    testIdPrefix="ticket-parent-menu"
    onOpen={(ownPane) => onOpenIssue(parent.id, parentSeed(parent), ownPane)}
    onDismiss={() => { parentMenuOpen = false; }}
  />
{/if}

{#if menu}
  <ContextMenu x={menu.x} y={menu.y} ariaLabel="Ticket actions" onDismiss={() => { menu = null; }}>
    {#if detail}
      <MenuSectionHeader label="Change" />
      <MenuItem label="Title…" disabled={ticketWrite(ctx.key, fieldTarget('title'))?.pending ?? false} testId="ticket-menu-title" onSelect={() => run(() => titleText?.edit())} />
      <MenuItem label="Status…" disabled={ticketWrite(ctx.key, 'status')?.pending ?? false} testId="ticket-menu-status" onSelect={() => run(() => change('status'))} />
      <MenuItem label="Assignee…" testId="ticket-menu-assignee" onSelect={() => run(() => change('assignee'))} />
      <MenuItem label="Priority…" testId="ticket-menu-priority" onSelect={() => run(() => change('priority'))} />
      {#if row && row.unit !== 'none'}
        <MenuItem label="{pointsName}…" testId="ticket-menu-points" onSelect={() => run(() => change('points'))} />
      {/if}
      {#if jira}
        <MenuItem label="Type…" testId="ticket-menu-type" onSelect={() => run(() => change('type'))} />
      {/if}
      <MenuItem label="Description…" testId="ticket-menu-description" onSelect={() => run(async () => { await reveal('description'); descriptionText?.edit(); })} />
      <MenuDivider />
      <MenuSectionHeader label="Add" />
      <MenuItem label="Comment" testId="ticket-menu-comment" onSelect={() => run(addComment)} />
      {#if canAttach}
        <MenuItem label="Attachment…" testId="ticket-menu-attach" onSelect={() => run(async () => { await reveal('attachments'); attachmentsSection?.pick(); })} />
      {/if}
      <MenuItem label="Link…" testId="ticket-menu-link" onSelect={() => run(async () => { await reveal('links'); linksSection?.add(); })} />
      {#if jira}
        <MenuItem
          label="Log time…"
          description={timeCtx ? undefined : 'The app does not know your account on this connection'}
          disabled={!timeCtx}
          testId="ticket-menu-log-time"
          onSelect={() => run(() => { logging = true; })}
        />
      {/if}
      <MenuDivider />
      {#if pokerOffered}
        <MenuSectionHeader label="Planning poker" />
        <MenuItem label="Vote…" disabled={pokerPending} testId="ticket-menu-poker-vote" onSelect={() => run(() => openPoker((body) => body.focusVote()))} />
        <MenuItem label="Reveal votes" disabled={pokerPending} testId="ticket-menu-poker-reveal" onSelect={() => run(revealVotes)} />
        <MenuItem label="Clear votes…" disabled={pokerPending} testId="ticket-menu-poker-clear" onSelect={() => run(() => openPoker((body) => body.askClear()))} />
        {#if estimateRow}
          {@const on = estimateRow}
          {#each pokerEstimates as r (r.value)}
            {@const choice = pokerEstimateChoice(r, on.unit === 'time')}
            <MenuItem label="{choice.action} {choice.votes}" disabled={pointsPending} testId="ticket-menu-poker-estimate" onSelect={() => run(() => saveEstimate(ctx, on, r.value))} />
          {/each}
        {/if}
        <MenuDivider />
      {/if}
    {/if}
    {#if trackerURL || placement || ownPaneOffered}
      <MenuSectionHeader label="Open" />
      {#if trackerURL}
        <MenuItem label="In the tracker" testId="ticket-menu-open-tracker" onSelect={() => run(openInTracker)} />
      {/if}
      {#if ownPaneOffered && onOwnPane}
        {@const move = onOwnPane}
        <MenuItem label="In its own pane" testId="ticket-menu-own-pane" onSelect={() => run(move)} />
      {/if}
      {#if placement}
        {@const at = placement}
        <MenuItem label="Over the board" checked={at.value === 'over'} onSelect={() => run(() => at.set('over'))} />
        <MenuItem label="Beside the board" checked={at.value === 'beside'} onSelect={() => run(() => at.set('beside'))} />
      {/if}
      <MenuDivider />
    {/if}
    <MenuItem label="Refresh" testId="ticket-menu-refresh" disabled={!ticketState || ticketState.ended} onSelect={() => run(refresh)} />
    <MenuDivider />
    <MenuSectionHeader label="Copy" />
    <MenuItem
      label="Key"
      description={ticketKey ? undefined : 'The key shows once the ticket is read'}
      disabled={!ticketKey}
      testId="ticket-menu-copy-key"
      onSelect={() => run(() => copy(ticketKey, 'key'))}
    />
    {#if trackerURL}
      {@const url = trackerURL}
      <MenuItem label="Link" testId="ticket-menu-copy-link" onSelect={() => run(() => copy(url, 'link'))} />
    {/if}
    <MenuDivider />
    {#if trail > 0}
      <MenuItem label="Back" testId="ticket-menu-back" onSelect={() => run(onBack)} />
    {/if}
    <MenuItem label="Close" testId="ticket-menu-close" onSelect={() => run(onClose)} />
  </ContextMenu>
{/if}

{#if logging && timeCtx}
  <Popover anchor={menuButton} open={true} role="dialog" ariaLabel="Log time" onClose={closeLogTime} panel>
    {#await loadWorklogForm()}
      <p class="p-3 text-xs text-fg-muted" data-testid="ticket-log-time-loading">Opening Log time…</p>
    {:then mod}
      <mod.default
        ctx={timeCtx}
        ticket={logTicket}
        day={localDay(new Date())}
        waiting={timeWaiting}
        onDone={() => closeLogTime()}
      />
    {:catch err}
      <p class="p-3 text-xs text-error" role="alert" data-testid="ticket-log-time-load-error">Log time could not load: {errString(err)}. Reload the window to try again.</p>
    {/await}
  </Popover>
{/if}
