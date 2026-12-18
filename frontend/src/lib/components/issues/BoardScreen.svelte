<script lang="ts">
  // The Board screen: the board's columns side by side, the row scrolling
  // sideways when the pane is narrower than the columns. Under compact the
  // page never scrolls sideways: a strip of the columns, each with its count
  // and estimate sum, picks the one column shown (kept per board while the
  // app runs; until one is picked, the first in-progress column that holds
  // a card: `opening`). Only mine
  // and Search filter the held cards; while either is on, each column not
  // held whole is read whole from this computer's copy.
  //
  // Changing a card (docs/specs/issues.md, "Board"). A card's marks open
  // its field editors (BoardCard); its menu is BoardCardMenu. A mouse or
  // pen carries a card (listCarry.ts): to another column it moves the
  // ticket by the move that reaches that column, read when the card first
  // leaves its own; within its own column it ranks it between the cards
  // shown either side of the drop. A dropped card waits where it was
  // dropped while its write is out (`stores/trackerBoardCarry.svelte.ts`),
  // and the headers count it there. While carried, the column under it
  // says whether it can take it and the two headers show what they would
  // count; nothing else renders per pointer move.
  import { tick, untrack } from 'svelte';
  import BoardCardMenu from './BoardCardMenu.svelte';
  import BoardColumn from './BoardColumn.svelte';
  import ColumnLimit from './ColumnLimit.svelte';
  import StatusMark from './StatusMark.svelte';
  import ContextMenu from '../primitives/ContextMenu.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import { columnCount } from './boardFormat';
  import { setTicketWriteSurface } from './ticketWriteSurface';
  import type { Carry, CarryColumn, CarryHost, CarrySpot } from './listCarry';
  import { createListPress, type ListPress } from './listPress';
  import type { CardEditField } from './ticketEditors';
  import { getMinuteNow } from '../../stores/minuteClock.svelte';
  import { compactColumn, setCompactColumn, type CardField } from '../../stores/issuesPane.svelte';
  import { loadMoreOfSection, setTrackerBoardFiltered, type TrackerBoardRef } from '../../stores/trackerBoard.svelte';
  import { cardBusy, cardWriteContext, dropOwner, moveCard, moveCardToSprint, rankCard, waitingCards, type CardDrop, type DropOwner } from '../../stores/trackerBoardCarry.svelte';
  import { ticketMoves, type TicketWriteContext } from '../../stores/trackerTicketWrites.svelte';
  import type { TrackerTicketRef } from '../../stores/trackerTicket.svelte';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import type { MoveView, RowView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
  import {
    cardMatches,
    cardURL,
    columnList,
    columnsReached,
    columnWith,
    filtering,
    rowOf,
    screenColumns,
    sectionKey,
    shownColumn,
    withWaiting,
    type CardFilter,
    type HeldBoard,
    type ScreenColumn,
    type ShownColumn,
  } from '../../stores/trackerBoardModel';
  import { copyToClipboard } from '../../utils/clipboard';
  import { errString } from '../../utils/errors';
  import { handleExternalURL } from '../../stores/externalLinks';

  interface Props {
    boardKey: string;
    boardRef: TrackerBoardRef;
    held: HeldBoard;
    /** The board's first read has not finished (`TrackerBoardState.firstRead`). */
    firstRead: boolean;
    /** The section being read (`TrackerBoardState.paging`). */
    paging: ReadonlySet<string>;
    /** The sections whose page read failed (`TrackerBoardState.sectionErrors`). */
    sectionErrors: ReadonlyMap<string, unknown>;
    filter: CardFilter;
    hidden: ReadonlySet<CardField>;
    compact: boolean;
    /** False while the person does not see the board. */
    shown: boolean;
    /** The issue whose ticket is open, null for none. */
    openIssue: string | null;
    /** The tracker has issue types (not Linear). */
    typed: boolean;
    /** Opens a card's ticket: over or beside the board, or in its own
     * pane. */
    onOpenCard: (row: RowView, ownPane: boolean) => void;
    /** A move whose screen takes fields: the ticket opens with its form. */
    onMoveWithFields: (row: RowView, move: MoveView) => void;
    /** The project a card's Ask and Start work use
     * (`TicketTrail.projectFor`); reactive. */
    ticketProject: (ref: TrackerTicketRef) => string | null;
    /** A card's Start work: its ticket opens with its Start work form. */
    onStartWork: (row: RowView) => void;
  }

  let { boardKey, boardRef, held, firstRead, paging, sectionErrors, filter, hidden, compact, shown, openIssue, typed, onOpenCard, onMoveWithFields, ticketProject, onStartWork }: Props = $props();
  setTicketWriteSurface(() => shown);

  // The last columns, so a rebuild keeps the rows arrays nothing changed.
  let previous: ScreenColumn[] = [];
  const columns = $derived.by(() => {
    const next = screenColumns(held, previous);
    previous = next;
    return next;
  });
  const filtered = $derived(filtering(filter));
  const visible = $derived(columns.map((col) => shownColumn(held, col, filter)));
  const now = $derived(getMinuteNow());
  // A card's estimate is in the board's unit; the columns' totals are in
  // the unit the project counts the board in.
  const unit = $derived(held.shape.unit);
  const countIn = $derived(held.shape.counts);

  // The cards waiting where they were dropped, drawn there.
  const waiting = $derived(waitingCards(boardKey));
  const lists = $derived(columns.map((_, i) => columnList(i)));
  const drawn = $derived(withWaiting(lists, columns, visible, waiting, filter));

  // A carry under way: the card, the column it came from, the column under
  // it and the drop slot in its own column, and what the moves read said.
  type MovesRead = { readonly state: 'reading' } | { readonly state: 'read'; readonly reached: Map<number, MoveView[]> } | { readonly state: 'failed'; readonly error: unknown };
  interface Carrying {
    /** Which carry: a copy still gliding home ends its own carry only. */
    readonly id: number;
    readonly row: RowView;
    readonly ctx: TicketWriteContext;
    readonly from: number;
    readonly over: number | null;
    readonly slot: number | null;
    readonly moves: MovesRead | null;
  }
  let carrying = $state.raw<Carrying | null>(null);
  let carries = 0;
  const carriedIssue = $derived(carrying?.row.card.id ?? null);

  /** Whether a carried card over `column`, another than its own, may be
   * dropped there: unknown (null) until the moves are read. */
  function reaches(c: Carrying, column: number): boolean | null {
    if (!c.moves || c.moves.state === 'reading') return null;
    return c.moves.state === 'read' && c.moves.reached.has(column);
  }

  // The cards counted in a column other than the one holding them: each
  // waiting card, and a carried card over a column that may take it, with
  // the statuses it may have there (its move's, else any of the column's).
  const moved = $derived.by(() => {
    const out: { row: RowView; from: number; to: number; statuses: readonly string[] }[] = [];
    for (const w of waiting) {
      const at = rowOf(columns, w.issue);
      const to = lists.indexOf(w.list);
      if (at && to >= 0 && at.column !== to) out.push({ row: at.row, from: at.column, to, statuses: w.status ? [w.status] : statusesOf(to) });
    }
    const c = carrying;
    if (c && c.over !== null && c.over !== c.from && reaches(c, c.over) !== false) {
      const into = c.moves?.state === 'read' ? c.moves.reached.get(c.over) : undefined;
      out.push({ row: c.row, from: c.from, to: c.over, statuses: into ? into.map((m) => m.to.id) : statusesOf(c.over) });
    }
    return out;
  });
  function statusesOf(column: number): string[] {
    return held.shape.columns[column]?.statuses.map((st) => st.id) ?? [];
  }
  const heads = $derived(columns.map((col, i) => {
    let head: { col: ScreenColumn; shown: ShownColumn } = { col, shown: drawn[i] };
    for (const m of moved) {
      const inShown = !filtered || cardMatches(m.row.card, filter);
      if (m.from === i) head = columnWith(held, head.col, head.shown, m.row, -1, [m.row.card.status.id], inShown);
      if (m.to === i) head = columnWith(held, head.col, head.shown, m.row, 1, m.statuses, inShown);
    }
    return head;
  }));
  // One header count per column, for the strip and the column's header.
  const counts = $derived(heads.map((h) => columnCount(h.col, h.shown, filtered, countIn)));

  /** What column `i` says while the carried card is over it. */
  function dropNote(i: number): string | null {
    const c = carrying;
    if (!c || c.over !== i || i === c.from) return null;
    const key = c.row.card.key;
    if (!c.moves || c.moves.state === 'reading') return `Checking whether ${key} can move here…`;
    if (c.moves.state === 'failed') return `Could not read where ${key} can move: ${errString(c.moves.error)}`;
    return c.moves.reached.has(i) ? null : `No move of ${key} reaches ${columns[i].name}`;
  }
  const noSprint = $derived(held.shape.plansSprints && !held.shape.sprints.some((sp) => sp.state === 'active'));

  // A filter reads the rest of every column while it is on.
  $effect(() => {
    const on = filtered;
    untrack(() => setTrackerBoardFiltered(boardKey, on));
  });

  // A filter that leaves every column in view empty brings the first
  // column with a match into view, so one match past the edge does not
  // read as none. A phone shows each column's count on its tab.
  function revealFirstMatch(el: HTMLElement): void {
    const n = heads.map((h) => h.shown.counted);
    if (!filtered || compact) return;
    untrack(() => {
      const cols = [...el.children] as HTMLElement[];
      const inView = (c: HTMLElement) => c.offsetLeft + c.offsetWidth > el.scrollLeft + el.offsetLeft && c.offsetLeft < el.scrollLeft + el.offsetLeft + el.clientWidth;
      if (cols.some((c, i) => n[i] > 0 && inView(c))) return;
      const first = cols[n.findIndex((count) => count > 0)];
      if (first) el.scrollLeft = first.offsetLeft - el.offsetLeft - 12;
    });
  }

  function moreOf(col: ScreenColumn): () => void {
    return () => {
      if (col.moreFrom !== null) loadMoreOfSection(boardKey, held.sections[col.moreFrom].section);
    };
  }

  // The sections a column still reads from: its own on a kanban board,
  // every active sprint's on a sprint board.
  function readingFrom(col: ScreenColumn): string[] {
    if (col.moreFrom === null) return [];
    if (held.shape.plansSprints) return held.screen.map(sectionKey);
    return [sectionKey(held.sections[col.moreFrom].section)];
  }

  function pagingOf(col: ScreenColumn): boolean {
    return readingFrom(col).some((k) => paging.has(k));
  }

  function failedOf(col: ScreenColumn): boolean {
    return readingFrom(col).some((k) => sectionErrors.has(k));
  }

  // The card whose field editor is open, and the field.
  let editing = $state.raw<{ readonly issue: string; readonly field: CardEditField } | null>(null);
  function onEditCard(row: RowView, field: CardEditField | null): void {
    editing = field ? { issue: row.card.id, field } : null;
  }

  // The card menu, at the pointer; under compact the status mark opens it
  // at Move to….
  let menu = $state.raw<{ x: number; y: number; row: RowView; from: number; atMove: boolean } | null>(null);
  function columnShowing(issue: string): number {
    return drawn.findIndex((col) => col.rows.some((r) => r.card.id === issue));
  }
  function onCardMenu(row: RowView, event: MouseEvent): void {
    menu = { x: event.clientX, y: event.clientY, row, from: columnShowing(row.card.id), atMove: false };
  }
  function onMoveCard(row: RowView, anchor: HTMLElement): void {
    const r = anchor.getBoundingClientRect();
    menu = { x: r.left, y: r.bottom + 4, row, from: columnShowing(row.card.id), atMove: true };
  }

  async function copy(text: string, what: string): Promise<void> {
    if (!(await copyToClipboard(text))) addToast('error', `Could not copy the ${what}.`);
  }

  /** Moves the card by `move` into `column`: with its form when the move
   * takes fields, else at once, the card waiting there; as the drop
   * `drop` when one decided it. */
  function moveTo(row: RowView, column: number, move: MoveView, drop?: CardDrop): void {
    if (move.fields?.length) {
      onMoveWithFields(row, move);
      return;
    }
    if (drop) void drop.move(column, move);
    else void moveCard(boardKey, cardWriteContext(boardRef, row), column, move);
  }

  // Several moves reach the column a card was dropped on: which. The drop
  // holds the card until a move is chosen or the choice is dismissed.
  // One shows at a time: another drop's choice takes its place and ends
  // its drop.
  type DropChoice = { x: number; y: number; row: RowView; column: number; moves: readonly MoveView[]; drop: CardDrop };
  let dropChoice = $state.raw<DropChoice | null>(null);
  function endChoice(): void {
    dropChoice?.drop.end();
    dropChoice = null;
  }
  function askChoice(choice: DropChoice): void {
    endChoice();
    dropChoice = choice;
  }

  // The drops accepted on the board shown, which end when the screen goes
  // or shows another board (`dropOwner`, whose rules they keep). Read only
  // by a drop, never by the template.
  let drops: DropOwner | null = null;
  $effect(() => {
    const owner = dropOwner(boardKey);
    drops = owner;
    return () => {
      untrack(endChoice);
      owner.close();
    };
  });

  let columnsEl: HTMLElement | undefined = $state();
  const columnRefs = $state<({ carryColumn(): CarryColumn } | undefined)[]>([]);

  // A press on a card (listPress.ts), until it picks the card up or ends
  // as the click that opens the ticket.
  const press = createListPress<{ readonly row: RowView; readonly from: number }>({
    off: () => compact,
    pressed(target) {
      const el = target.closest<HTMLElement>('[data-testid="issues-card"]');
      const issue = el?.dataset.issue;
      if (!el || !issue) return null;
      const from = columnShowing(issue);
      const row = from >= 0 ? drawn[from].rows.find((r) => r.card.id === issue) : undefined;
      if (!row || cardBusy(boardKey, cardWriteContext(boardRef, row))) return null;
      return { el, item: { row, from } };
    },
    pickUp,
    loadFailed: 'Could not carry the card: the board\'s carry did not load. Reload the window to try again.',
  });
  $effect(() => () => press.destroy());

  function pickUp(mod: typeof import('./listCarry'), p: ListPress<{ readonly row: RowView; readonly from: number }>): Carry | null {
    const scroller = columnsEl;
    if (!scroller) return null;
    // A refresh can remove a column. Only the current columns take part.
    const geometry: CarryColumn[] = [];
    for (const index of columns.keys()) {
      const ref = columnRefs[index];
      if (!ref) return null;
      geometry.push(ref.carryColumn());
    }
    const { row, from: fromColumn } = p.item;
    editing = null;
    menu = null;
    movesRead = null;
    const ctx = cardWriteContext(boardRef, row);
    const id = ++carries;
    carrying = { id, row, ctx, from: fromColumn, over: fromColumn, slot: null, moves: null };
    const from = columnList(fromColumn);
    const columnOf = (spot: CarrySpot | null) => (spot ? lists.indexOf(spot.list) : -1);
    const host: CarryHost = {
      layout: mod.columnsLayout(scroller, geometry, from),
      from,
      over(spot) {
        const c = carrying;
        if (c?.id !== id) return;
        const column = columnOf(spot);
        const over = column < 0 ? null : column;
        const slot = over === c.from ? (spot?.slot ?? null) : null;
        if (over === c.over && slot === c.slot) return;
        carrying = { ...c, over, slot };
        if (over !== null && over !== c.from) readMoves();
      },
      drop: (spot, at) => {
        const column = columnOf(spot);
        return drop(row, fromColumn, column < 0 ? null : column, spot?.slot ?? null, at);
      },
      end() {
        if (carrying?.id === id) carrying = null;
      },
    };
    return mod.startCarry(p.el, p.sx, p.sy, p.x, p.y, { grab: p.level, flat: false }, host);
  }

  // The moves of the carried ticket, read once per carry when the card
  // first leaves its own column.
  let movesRead: Promise<MoveView[]> | null = null;
  function readMoves(): Promise<MoveView[]> {
    const c = carrying!;
    if (movesRead) return movesRead;
    const read = ticketMoves(c.ctx);
    movesRead = read;
    carrying = { ...c, moves: { state: 'reading' } };
    read.then(
      (moves) => {
        if (movesRead === read && carrying) carrying = { ...carrying, moves: { state: 'read', reached: columnsReached(held.shape.columns, moves) } };
      },
      (error: unknown) => {
        if (movesRead === read && carrying) carrying = { ...carrying, moves: { state: 'failed', error } };
      },
    );
    return read;
  }

  /** Where the card shows now, for the carried copy to glide to; null
   * when it is not mounted. */
  async function shownAt(issue: string): Promise<DOMRect | null> {
    await tick();
    const el = columnsEl?.querySelector<HTMLElement>(`[data-testid="issues-card"][data-issue="${CSS.escape(issue)}"]`);
    return el?.getBoundingClientRect() ?? null;
  }

  async function drop(row: RowView, from: number, column: number | null, slot: number | null, at: { x: number; y: number }): Promise<DOMRect | null> {
    const ctx = cardWriteContext(boardRef, row);
    if (column === null) return shownAt(row.card.id);
    if (column === from) {
      if (slot === null) return shownAt(row.card.id);
      // The card shown after the slot, the carried one left out; the rank
      // names it and the one the board holds before it when it is sent.
      const rows = drawn[from].rows;
      const own = rows.findIndex((r) => r.card.id === row.card.id);
      const k = own >= 0 && own < slot ? slot - 1 : slot;
      if (k === own) return shownAt(row.card.id);
      const rest = rows.filter((r) => r.card.id !== row.card.id);
      void rankCard(boardKey, ctx, boardRef.board, columnList(from), rest[k]?.card.id ?? null);
      return shownAt(row.card.id);
    }
    const hold = drops?.start(ctx);
    if (!hold) return shownAt(row.card.id);
    let handed = false;
    try {
      // A drop that moves nothing says why: the column's note goes with the
      // carry, and the carried card may have covered it.
      let moves: MoveView[];
      try {
        moves = await (movesRead ?? readMoves());
      } catch (err) {
        if (hold.holds) addErrorToast(`Could not read where ${row.card.key} can move.`, err);
        return shownAt(row.card.id);
      }
      // The screen went, or shows another board: the drop ended with it.
      if (!hold.holds) return shownAt(row.card.id);
      const into = columnsReached(held.shape.columns, moves).get(column) ?? [];
      if (into.length === 0) {
        addToast('info', `No move of ${row.card.key} reaches ${columns[column].name}.`);
        return shownAt(row.card.id);
      }
      if (into.length > 1) {
        askChoice({ x: at.x, y: at.y, row, column, moves: into, drop: hold });
        handed = true;
        return shownAt(row.card.id);
      }
      moveTo(row, column, into[0], hold);
      return shownAt(row.card.id);
    } finally {
      if (!handed) hold.end();
    }
  }

  // The column a compact screen opens on, until one is picked: the first
  // where work is in progress that holds a card, else the first that
  // holds one, else the first in progress.
  const opening = $derived.by(() => {
    const working = (col: ScreenColumn) => col.statusGroups.includes('in_progress');
    const holds = (col: ScreenColumn) => col.counted > 0;
    for (const wanted of [(col: ScreenColumn) => working(col) && holds(col), holds, working]) {
      const i = columns.findIndex(wanted);
      if (i >= 0) return i;
    }
    return 0;
  });
  const picked = $derived.by(() => {
    const chosen = compactColumn(boardRef);
    return chosen !== null && chosen < columns.length ? chosen : opening;
  });
  // Once the board is read whole, the column it opened on stays as a
  // picked one does: a card that arrives in an earlier column moves
  // nothing under the person.
  $effect(() => {
    if (compact && !firstRead && columns.length > 0 && compactColumn(boardRef) === null) setCompactColumn(boardRef, opening);
  });

  // The picked column's tab is brought inside the strip's view. Only the
  // strip scrolls: scrollIntoView would also move the pane strip.
  function keepInView(tab: HTMLElement): void {
    const strip = tab.parentElement;
    if (!strip) return;
    const left = tab.offsetLeft - strip.offsetLeft;
    if (left < strip.scrollLeft) strip.scrollLeft = left;
    else if (left + tab.offsetWidth > strip.scrollLeft + strip.clientWidth) strip.scrollLeft = left + tab.offsetWidth - strip.clientWidth;
  }

</script>

<div class="flex min-h-0 flex-1 flex-col" data-testid="issues-board">
  {#if noSprint}
    <p class="px-3 py-2 text-sm text-fg-muted" data-testid="issues-board-no-sprint">No sprint is active on this board.</p>
  {:else if columns.length === 0}
    <p class="px-3 py-2 text-sm text-fg-muted" data-testid="issues-board-no-columns">This board has no columns.</p>
  {:else if compact}
    <!-- One row that scrolls sideways: a board of seven columns wrapped to four rows of tabs above the cards. -->
    <div class="flex shrink-0 gap-1 overflow-x-auto border-b border-border-subtle px-2 py-1.5 [scrollbar-width:none]" role="tablist" aria-label="Columns" data-testid="issues-column-strip">
      {#each columns as col, i (i)}
        <button
          type="button"
          role="tab"
          aria-selected={i === picked}
          class="inline-flex h-9 max-w-[60vw] shrink-0 items-center gap-1.5 rounded-[var(--radius-control)] px-2.5 text-sm compact:select-none {i === picked ? 'bg-surface-2 text-fg' : 'text-fg-muted'}"
          data-testid="issues-column-tab"
          {@attach i === picked ? keepInView : undefined}
          onclick={() => setCompactColumn(boardRef, i)}
        >
          <StatusMark group={col.statusGroups[0]} />
          <span class="truncate">{col.name}</span>
          <ColumnLimit column={col} />
          <span class="shrink-0 tabular-nums text-fg-muted">{counts[i]}</span>
        </button>
      {/each}
    </div>
    {#key picked}
      <div class="flex min-h-0 flex-1 px-2 pt-2">
        <BoardColumn
          column={columns[picked]}
          list={lists[picked]}
          rows={drawn[picked].rows}
          count={counts[picked]}
          {filtered}
          {firstRead}
          words={filter.words}
          {unit}
          scale={held.shape.scale}
          {hidden}
          {now}
          paging={pagingOf(columns[picked])}
          failed={failedOf(columns[picked])}
          onNearEnd={moreOf(columns[picked])}
          {shown}
          wide
          {openIssue}
          {boardRef}
          regroups={held.regrouped}
          {typed}
          {compact}
          carriedIssue={null}
          {editing}
          dropNote={null}
          slot={null}
          {onOpenCard}
          {onCardMenu}
          {onEditCard}
          {onMoveCard}
        />
      </div>
    {/key}
  {:else}
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div bind:this={columnsEl} {@attach revealFirstMatch} class="flex min-h-0 flex-1 gap-3 overflow-x-auto px-3 pt-3" data-testid="issues-columns" onpointerdown={press.down}>
      {#each columns as col, i (i)}
        <BoardColumn
          bind:this={columnRefs[i]}
          column={col}
          list={lists[i]}
          rows={drawn[i].rows}
          count={counts[i]}
          {filtered}
          {firstRead}
          words={filter.words}
          {unit}
          scale={held.shape.scale}
          {hidden}
          {now}
          paging={pagingOf(col)}
          failed={failedOf(col)}
          onNearEnd={moreOf(col)}
          {shown}
          {openIssue}
          {boardRef}
          regroups={held.regrouped}
          {typed}
          {compact}
          {carriedIssue}
          {editing}
          dropNote={dropNote(i)}
          slot={carrying?.from === i ? carrying.slot : null}
          {onOpenCard}
          {onCardMenu}
          {onEditCard}
          {onMoveCard}
        />
      {/each}
    </div>
  {/if}
</div>

{#if menu}
  {@const open = menu}
  {@const ctx = cardWriteContext(boardRef, open.row)}
  {#key open}
    <BoardCardMenu
      x={open.x}
      y={open.y}
      row={open.row}
      {ctx}
      shape={held.shape}
      from={open.from}
      {typed}
      url={cardURL(held.shape, open.row.card)}
      moving={cardBusy(boardKey, ctx)}
      atMove={open.atMove}
      onOpen={() => onOpenCard(open.row, false)}
      onOwnPane={() => onOpenCard(open.row, true)}
      onOpenURL={() => { void handleExternalURL(cardURL(held.shape, open.row.card)); }}
      onCopy={(text, what) => { void copy(text, what); }}
      onEdit={(field) => onEditCard(open.row, field)}
      onMove={(column, move) => moveTo(open.row, column, move)}
      onSprint={(sprint) => { void moveCardToSprint(boardKey, ctx, boardRef.board, sprint); }}
      project={ticketProject(ctx.ref)}
      onStartWork={() => onStartWork(open.row)}
      onDismiss={() => { menu = null; }}
    />
  {/key}
{/if}

{#if dropChoice}
  {@const choice = dropChoice}
  <ContextMenu x={choice.x} y={choice.y} ariaLabel="Move {choice.row.card.key} by" onDismiss={endChoice}>
    {#each choice.moves as move (move.id)}
      <MenuItem
        label={move.name}
        description={move.fields?.length ? 'Asks for fields' : undefined}
        testId="issues-card-drop-move"
        onSelect={() => { moveTo(choice.row, choice.column, move, choice.drop); endChoice(); }}
      />
    {/each}
  </ContextMenu>
{/if}
