// The ticket screen's rules that hold no state (docs/specs/issues.md,
// "Ticket"): which comments and changes are mounted, the order of the
// rail's fields and of the sections by the project's pins and how a pin
// changes them, which fields are sections, how linked tickets group and
// which side a new link sends, what a poker round's votes add up to,
// which attachment a file in the text names and which the app previews,
// the row of the board the ticket shows its points from, and how its
// sprints are named. What a write's answer means is
// trackerWriteOutcome.ts's. The stores and the components call these;
// each rule is here once.

import type {
  AttachmentView,
  CommentView,
  DetailView,
  EventView,
  FieldValueView,
  FieldView,
  LinkRequest,
  LinkTypeView,
  LinkView,
  MoveView,
  PokerVoteView,
  Setup,
  SitePins,
  SprintChoiceView,
  TicketRowView,
  TicketSprintView,
  WebLinkView,
} from '../../../bindings/agent-overflow/internal/trackerapp/models';

/** Comments shown on open, and how many more each press of the control
 * mounts. */
export const COMMENTS_FIRST = 5;
export const COMMENTS_STEP = 20;
/** Changes of the history mounted on open, and per press. */
export const HISTORY_FIRST = 20;
export const HISTORY_STEP = 20;

/** The ticket's comments held, newest first: the view's first page, then
 * the earlier pages a person loaded in order, each comment once (a page
 * read again after a delete can repeat a newer page's last comment). */
export function heldComments(detail: DetailView, pages: readonly { readonly comments: readonly CommentView[] }[]): readonly CommentView[] {
  const first = detail.comments ?? [];
  if (pages.length === 0) return first;
  const seen = new Set(first.map((c) => c.id));
  const out = [...first];
  for (const page of pages) {
    for (const c of page.comments) {
      if (seen.has(c.id)) continue;
      seen.add(c.id);
      out.push(c);
    }
  }
  return out;
}

export type CommentOrder = 'oldest' | 'newest';

/** The comments mounted, in the order they read, and the earlier ones not
 * mounted: the newest `shown` of the held (newest first), widened to the
 * oldest comment whose edit a person left unsent (`drafted`), so that
 * text is never hidden behind the reveal control and the window stays
 * one run. */
export function commentWindow(
  held: readonly CommentView[],
  shown: number,
  order: CommentOrder,
  drafted: ReadonlySet<string>,
): { readonly comments: readonly CommentView[]; readonly hidden: number } {
  let count = Math.max(0, shown);
  if (drafted.size > 0) {
    for (let i = held.length - 1; i >= count; i--) {
      if (drafted.has(held[i].id)) {
        count = i + 1;
        break;
      }
    }
  }
  const take = held.slice(0, count);
  return { comments: order === 'newest' ? take : take.reverse(), hidden: held.length - take.length };
}

/** The ticket's changes newest first: ordered once per view, and
 * `historyWindow` slices them on each reveal. */
export function newestHistory(history: readonly EventView[]): readonly EventView[] {
  return [...history].sort((a, b) => b.at - a.at);
}

/** The changes mounted from `newest` (newestHistory), and how many older
 * ones are not. */
export function historyWindow(newest: readonly EventView[], shown: number): { readonly events: readonly EventView[]; readonly hidden: number } {
  const take = newest.slice(0, Math.max(0, shown));
  return { events: take, hidden: newest.length - take.length };
}

/** The ticket's links grouped by how the ticket relates to each issue,
 * the groups in the order the tracker lists their first link. */
export function linkGroups(links: readonly LinkView[]): readonly { readonly relation: string; readonly links: readonly LinkView[] }[] {
  const groups = new Map<string, LinkView[]>();
  for (const l of links) {
    const group = groups.get(l.relation);
    if (group) group.push(l);
    else groups.set(l.relation, [l]);
  }
  return [...groups].map(([relation, of]) => ({ relation, links: of }));
}

/** A page outside the tracker as the ticket lists it: `href` only for an
 * http or https address, the one kind a row opens; `host` beside a title
 * that does not already say where the page is. */
export interface WebLinkRow {
  readonly id: string;
  readonly title: string;
  readonly href: string | null;
  readonly host: string;
}

/** The ticket's web links as rows, in the tracker's order. A link with no
 * title is named by its address. */
export function webLinkRows(links: readonly WebLinkView[]): readonly WebLinkRow[] {
  return links.map((l) => {
    const page = webPage(l.url);
    const title = l.title.trim() || l.url;
    const host = page?.host ?? '';
    return { id: l.id, title, href: page?.href ?? null, host: title.includes(host) ? '' : host };
  });
}

/** An http or https address with a host, the test `fieldLink` makes of a
 * field's text, or null. */
function webPage(raw: string): URL | null {
  const value = raw.trim();
  if (!WEB_ADDRESS.test(value)) return null;
  try {
    const url = new URL(value);
    return url.host ? url : null;
  } catch {
    return null;
  }
}

/** One way the ticket can relate to another: a link type's phrase from
 * one of its sides. `outward` is whether the ticket is the type's outward
 * issue ("blocks") or its inward one ("is blocked by"). */
export interface LinkRelation {
  readonly type: string;
  readonly phrase: string;
  readonly outward: boolean;
}

/** Every relation the link types offer, in the tracker's order: each
 * type's outward phrase, then its inward one when it reads differently (a
 * "relates to" type is one relation either way). */
export function linkRelations(types: readonly LinkTypeView[]): readonly LinkRelation[] {
  const out: LinkRelation[] = [];
  for (const t of types) {
    out.push({ type: t.id, phrase: t.outward, outward: true });
    if (t.inward !== t.outward) out.push({ type: t.id, phrase: t.inward, outward: false });
  }
  return out;
}

/** The link that makes `ticket` relate to `other` as `relation` reads,
 * both named by issue ID. */
export function linkRequest(relation: LinkRelation, ticket: string, other: string): LinkRequest {
  return relation.outward
    ? { type: relation.type, outward: ticket, inward: other }
    : { type: relation.type, outward: other, inward: ticket };
}

/** The values the votes show, each with how many chose it, most votes
 * first and the lower value first among equals. A vote whose value the
 * read does not show counts toward none. */
export function pokerResult(votes: readonly PokerVoteView[]): readonly { readonly value: number; readonly count: number }[] {
  const counts = new Map<number, number>();
  for (const v of votes) {
    if (typeof v.value === 'number') counts.set(v.value, (counts.get(v.value) ?? 0) + 1);
  }
  return [...counts].map(([value, count]) => ({ value, count })).sort((a, b) => b.count - a.count || a.value - b.value);
}

/** A revealed round's choice as the poker section and the ticket menu
 * offer it: "Set estimate to 5 hours" and "(2 votes)". */
export function pokerEstimateChoice(r: { readonly value: number; readonly count: number }, hours: boolean): { readonly action: string; readonly votes: string } {
  const unit = hours ? (r.value === 1 ? ' hour' : ' hours') : '';
  return { action: `Set estimate to ${r.value}${unit}`, votes: `(${r.count} ${r.count === 1 ? 'vote' : 'votes'})` };
}

/** The largest image the app previews, in the ticket's text or from its
 * attachment row; a larger one is saved or opened in the tracker, so one
 * image cannot take more than a quarter of the media cache
 * (utils/mediaBlobCache.ts). */
export const PREVIEW_MAX_BYTES = 16 * 1024 * 1024;

/** The attachment a file in the ticket's text names: the one attachment
 * whose name is the text's, or null when none or several have it. The
 * tracker's text names a file by its media ID, which no attachment of the
 * view carries, and by its name. */
export function mediaAttachment(attachments: readonly AttachmentView[], name: string): AttachmentView | null {
  let found: AttachmentView | null = null;
  for (const a of attachments) {
    if (a.name !== name) continue;
    if (found) return null;
    found = a;
  }
  return found;
}

/** Whether the app previews the attachment: the one admission rule for
 * an image in the ticket's text and for Open on its row. */
export function previewsInApp(attachment: AttachmentView): boolean {
  return (attachment.mime_type ?? '').startsWith('image/') && attachment.size <= PREVIEW_MAX_BYTES;
}

/** Whether a field holds a value. */
export function isFilled(value: FieldValueView): boolean {
  return !!value.kind;
}

/** A long text field: its own section of the content, not a rail row. */
export function isSection(field: { readonly kind: string }): boolean {
  return field.kind === 'rich_text';
}

/** What a ticket of one tracker site shows first for the project, as its
 * setup holds it: each list null while it is not set. */
export interface TicketPins {
  readonly fields: readonly string[] | null;
  readonly sections: readonly string[] | null;
}

/** The pins `setup` holds for a ticket of `tracker` `site`. */
export function ticketPinsOf(setup: Setup | null | undefined, tracker: string, site: string): TicketPins {
  const entry = setup?.ticket_pins?.find((p) => p.tracker === tracker && p.site === site);
  return { fields: entry?.fields ?? null, sections: entry?.sections ?? null };
}

/** The sections a ticket may have a place for besides its long text
 * fields, in the ticket's order. */
const BUILT_IN_SECTIONS: readonly string[] = ['description', 'links', 'attachments'];

/** The sections a ticket shows open while its project pins none: those
 * of BUILT_IN_SECTIONS it has a place for (`attachments`: a tracker that
 * stores files, or a ticket that has some), every long text field in the
 * line that names them. The layout and a first pin read this one list. */
function defaultPinnedSections(attachments: boolean): readonly string[] {
  return attachments ? BUILT_IN_SECTIONS : BUILT_IN_SECTIONS.filter((id) => id !== 'attachments');
}

/** The rail's fields past the card's: those the project pins, in pin
 * order, and the rest behind its control (every field that is not a
 * section, filled first, each group in the tracker's order, narrowed to
 * those whose name holds `find`); `missing` is the pinned IDs this ticket
 * has no field of, which the control lists so they can be unpinned.
 * `estimate` is the field the points row shows (the row's `field`, empty
 * for none): the rail shows it there only, so it is in none of the three. */
export function railFields(fields: readonly FieldView[], pinned: readonly string[] | null, find: string, estimate = ''): {
  readonly pinned: readonly FieldView[];
  readonly more: readonly FieldView[];
  readonly missing: readonly string[];
} {
  const pinnedIds = (pinned ?? []).filter((id) => id !== estimate);
  const pins = new Set(pinnedIds);
  const listed = fields.filter((f) => !isSection(f) && f.id !== estimate);
  const byId = new Map(listed.map((f) => [f.id, f]));
  const shown = pinnedIds.flatMap((id) => byId.get(id) ?? []);
  const words = find.trim().toLowerCase();
  const rows = listed.filter((f) => !pins.has(f.id) && (!words || f.name.toLowerCase().includes(words)));
  return {
    pinned: shown,
    more: [...rows.filter((f) => isFilled(f.value)), ...rows.filter((f) => !isFilled(f.value))],
    missing: pinnedIds.filter((id) => !byId.has(id)),
  };
}

/** The ticket's sections by the project's pins: `shown` open, in pin
 * order; `folded` in the one line that names them, in the ticket's order
 * (description, its long text fields in the tracker's order, linked
 * tickets, attachments where the ticket has them: `attachments`);
 * `missing` the pinned long text fields this ticket has none of. Unset
 * pins pin defaultPinnedSections. */
export function ticketSections(fields: readonly { readonly id: string; readonly kind: string }[], pinned: readonly string[] | null, attachments: boolean): {
  readonly shown: readonly string[];
  readonly folded: readonly string[];
  readonly missing: readonly string[];
} {
  const order = ['description', ...fields.filter(isSection).map((f) => f.id), 'links', ...(attachments ? ['attachments'] : [])];
  const has = new Set(order);
  const pins = pinned ?? defaultPinnedSections(attachments);
  const pinnedSet = new Set(pins);
  return {
    shown: pins.filter((id) => has.has(id)),
    folded: order.filter((id) => !pinnedSet.has(id)),
    missing: pins.filter((id) => !has.has(id) && !BUILT_IN_SECTIONS.includes(id)),
  };
}

/** `setup` with `id` pinned or unpinned in the `kind` list of `tracker`
 * `site`: a pin goes last, and a list not set starts from what the ticket
 * shows unpinned (no fields; defaultPinnedSections, by whether it has a
 * place for `attachments`). */
export function withTicketPin(setup: Setup, tracker: string, site: string, kind: 'fields' | 'sections', id: string, pin: boolean, attachments: boolean): Setup {
  const entries = setup.ticket_pins ?? [];
  const at = entries.findIndex((p) => p.tracker === tracker && p.site === site);
  const entry: SitePins = at >= 0 ? entries[at] : { tracker, site };
  const list = entry[kind] ?? (kind === 'sections' ? defaultPinnedSections(attachments) : []);
  const next = pin ? (list.includes(id) ? [...list] : [...list, id]) : list.filter((p) => p !== id);
  const others = entries.filter((_, i) => i !== at);
  return { ...setup, ticket_pins: [...others, { ...entry, [kind]: next }] };
}

/** The long text the ticket shows for field `id`, as Markdown: the
 * description's own, which the view carries apart from its fields, or
 * the field's. A section and a move's form both edit from it. */
export function shownText(detail: DetailView, id: string): string {
  if (id === 'description') return detail.description;
  const f = detail.fields.find((o) => o.id === id);
  return f ? fieldText(f.value) : '';
}

/** A field's value as text, for a row and for a section's Markdown. */
export function fieldText(value: FieldValueView): string {
  switch (value.kind) {
    case 'text':
    case 'rich_text':
    case 'read_only':
      return (value.texts ?? []).join(', ');
    case 'number':
      return (value.numbers ?? []).join(', ');
    case 'date':
      return (value.dates ?? []).join(', ');
    case 'date_time':
      return (value.times ?? []).map((ms) => new Date(ms).toLocaleString()).join(', ');
    case 'user':
    case 'option':
      return (value.choices ?? []).map((c) => c.name || c.id).join(', ');
    default:
      return '';
  }
}

/** A field's value as its row shows it: `fieldText`, with a day as the
 * reader's locale writes one (an editor types the day as `fieldText`
 * gives it). */
export function fieldShown(value: FieldValueView): string {
  return value.kind === 'date' ? (value.dates ?? []).map(shownDay).join(', ') : fieldText(value);
}

function dayOf(day: string): Date | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(day);
  return m ? new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3])) : null;
}

function shownDay(day: string): string {
  return dayOf(day)?.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' }) ?? day;
}

/** An http or https address and nothing else. */
const WEB_ADDRESS = /^https?:\/\/[^\s/]\S*$/;

/** The web address a field's value is, when it is one address and
 * nothing else: its row links it. */
export function fieldLink(value: FieldValueView): string | null {
  if (value.kind !== 'text' && value.kind !== 'read_only') return null;
  const texts = value.texts ?? [];
  return texts.length === 1 && WEB_ADDRESS.test(texts[0]) ? texts[0] : null;
}

/** The due date fields: Jira's and Linear's. */
const DUE_FIELDS: ReadonlySet<string> = new Set(['duedate', 'dueDate']);

/** Whether field `id` is a due date whose day is before `now`'s. The
 * ticket says so while it is not done. */
export function pastDue(id: string, value: FieldValueView, now: Date): boolean {
  if (!DUE_FIELDS.has(id) || value.kind !== 'date') return false;
  const due = dayOf(value.dates?.[0] ?? '');
  return due !== null && due.getTime() < new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
}

/** The moves a ticket's status list offers, each named for where it
 * goes. Two moves into one status, and a move that stays in the ticket's
 * status, cannot be told apart by that name, so they are named for the
 * move itself with where it goes beneath. Any other move whose own name
 * differs carries it beneath. Each carries the mark of the status it
 * goes to, in the group `group` puts that status in. */
export function moveItems(moves: readonly MoveView[], current: string, group: (status: MoveView['to']) => string | undefined): { id: string; name: string; description?: string; status: { group: string | undefined } }[] {
  const into = new Map<string, number>();
  for (const m of moves) into.set(m.to.id, (into.get(m.to.id) ?? 0) + 1);
  return moves.map((m) => {
    const to = m.to.name || m.name;
    const status = { group: group(m.to) };
    if (m.to.id === current) return { id: m.id, name: m.name || to, description: `Stays in ${to}`, status };
    if (m.name && m.name !== to && (into.get(m.to.id) ?? 0) > 1) return { id: m.id, name: m.name, description: `To ${to}`, status };
    return { id: m.id, name: to, description: m.name && m.name !== to ? m.name : undefined, status };
  });
}

/** The row the ticket shows and sets its points on: the board it was
 * opened from when that board has estimates, else the first of its boards
 * that has them, the board an agent's `ticket_read` prints and its
 * `estimate` sets (`estimateTarget` in `internal/trackertools/plan.go`),
 * else its first board; null when no board shows the issue. */
export function ticketRow(rows: readonly TicketRowView[] | null | undefined, board: string | null): TicketRowView | null {
  if (!rows || rows.length === 0) return null;
  const estimates = (r: TicketRowView) => r.unit === 'points' || r.unit === 'time';
  const opened = rows.find((r) => r.board === board);
  if (opened && estimates(opened)) return opened;
  return rows.find(estimates) ?? rows[0];
}

/** Whether a board the ticket is on plans sprints: its Sprint field then
 * shows with none set and takes a pick. */
export function plansSprints(rows: readonly TicketRowView[]): boolean {
  return rows.some((r) => r.plans_sprints);
}

/** The open sprints the ticket is in: what its Sprint picker checks. */
export function openSprints(sprints: readonly TicketSprintView[]): ReadonlySet<string> {
  return new Set(sprints.filter((sp) => sp.state === 'active' || sp.state === 'future').map((sp) => sp.id));
}

/** The board a move of the ticket out of its sprint names: the board of
 * the open sprint it is in, as `choices` lists it; null when it is in
 * none of them, so there is nothing to leave. */
export function backlogBoard(sprints: readonly TicketSprintView[], choices: readonly SprintChoiceView[]): string | null {
  const within = openSprints(sprints);
  return choices.find((c) => within.has(c.id))?.board ?? null;
}

/** The ticket's sprints as its Sprint field says them: each by name, in
 * the order the view gives (`DetailView.sprints`: active, future, closed,
 * then those no board of the ticket holds), the last said in words, since
 * a sprint's ID means nothing to a person. */
export function sprintNames(sprints: readonly TicketSprintView[]): string {
  const named = sprints.filter((sp) => sp.name).map((sp) => sp.name!);
  const other = sprints.length - named.length;
  if (other === 1) named.push('a sprint on another board');
  else if (other > 1) named.push(`${other} sprints on other boards`);
  return named.join(', ');
}
