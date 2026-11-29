// How the Board screen words a card's values. Marks are picked by the
// value's name or level: the board answer carries no tracker icon, and the
// app fetches none.

import type { ChoiceView, IssueTypeView, PaceView, SectionTotal, SupportView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import type { ScreenColumn, ShownColumn } from '../../stores/trackerBoardModel';
import type { SectionNumbers } from '../../stores/trackerBacklogModel';

const DAY_MS = 86_400_000;

/** A row's estimate in the board's unit: points with every digit they
 * hold, the shortest that reads back as the same number, as the ticket's
 * field and an agent's read print them (Go's trackertools `estimate`), so
 * a value passed back is the value held; time (seconds) as hours or
 * minutes; null for a board without estimates or a row with none. */
export function formatEstimate(value: number | null | undefined, unit: string): string | null {
  return estimateIn(value, unit, String);
}

/** A sum of estimates, or an average of them, as `formatEstimate` words
 * one but with points to one decimal: a sum of fractions prints no
 * floating-point remainder. */
export function formatEstimateSum(value: number | null | undefined, unit: string): string | null {
  return estimateIn(value, unit, trim);
}

function estimateIn(value: number | null | undefined, unit: string, points: (n: number) => string): string | null {
  if (value == null || unit === 'none' || unit === '') return null;
  if (unit === 'time') {
    if (value < 3600) return `${Math.round(value / 60)}m`;
    return `${trim(value / 3600)}h`;
  }
  return points(value);
}

function trim(n: number): string {
  return Number.isInteger(n) ? String(n) : n.toFixed(1).replace(/\.0$/, '');
}

/** A sum in the unit a board is counted in, with no word: points or
 * time as `formatEstimateSum` words them, tickets as a count. */
function bareAmount(v: number, unit: string): string {
  return unit === 'points' || unit === 'time' ? (formatEstimateSum(v, unit) ?? '0') : trim(v);
}

/** The word after a sum in `unit`: none for time, which carries its own. */
function amountWord(v: number, unit: string): string {
  return unit === 'points' ? (v === 1 ? ' point' : ' points') : unit === 'time' ? '' : v === 1 ? ' ticket' : ' tickets';
}

/** A usual pace in the unit a board is counted in, to a tenth, as sprint
 * planning and Settings say it: "7.3 points", "10h", "3 tickets". */
export function formatPace(v: number, unit: string): string {
  return `${bareAmount(Math.round(v * 10) / 10, unit)}${amountWord(v, unit)}`;
}

/** What `seconds` logged on `issue` are worth when it is a support
 * ticket of the board the Time screen shows (`support`, the board's
 * computer's answer): its hours over the newest hours a point, in the
 * unit the project counts the board in, "1.5 points" or "0.8 tickets",
 * with the rule as `title`. Null when it is no support ticket there, or
 * the answer shows no line (no credit, a board estimated in time). */
export function supportWorth(support: SupportView | null, issue: string, seconds: number): { text: string; title: string } | null {
  const hours = support?.hours_per_point;
  const unit = support?.counts;
  if (!hours || !unit || !support.issues.includes(issue)) return null;
  return { text: formatPace(seconds / 3600 / hours, unit), title: `Support ticket: every ${hours} hours logged count as 1${amountWord(1, unit)}.` };
}

/** A column's count and, for a board with estimates, its sum. */
function formatTotal(total: SectionTotal, unit: string): string {
  const sum = formatEstimateSum(total.estimate, unit);
  return sum === null ? String(total.rows) : `${total.rows} · ${sum}${unit === 'points' ? ' pts' : ''}`;
}

/** A column's header count, every number of it a count of the rows a
 * total counts: its total, or the held rows while it has none; under a
 * filter the matching rows (`shown`) with their sum, or how much of the
 * column has loaded while it has more. */
export function columnCount(col: ScreenColumn, shown: ShownColumn, filtered: boolean, unit: string): string {
  if (filtered) {
    if (col.moreFrom === null) return formatTotal({ rows: shown.counted, estimate: shown.estimate }, unit);
    return col.total ? `${col.counted} of ${col.total.rows} loaded` : `${col.counted} loaded`;
  }
  return col.total ? formatTotal(col.total, unit) : String(col.counted);
}

/** What a card's state line says of the time since it entered its status
 * (`status`, its name): the whole days, "Under a day" within the first,
 * and null while the time is unknown, when the card has no such line. */
export function timeInStatus(since: number | undefined, now: number, status: string): string | null {
  if (!since || since > now) return null;
  const days = Math.floor((now - since) / DAY_MS);
  const name = status || 'this status';
  if (days === 0) return `Under a day in ${name}`;
  return `${days} ${days === 1 ? 'day' : 'days'} in ${name}`;
}

export type TypeMark = 'epic' | 'subtask' | 'bug' | 'story' | 'task' | 'other';

export function typeMark(type: IssueTypeView | null | undefined): TypeMark {
  if (!type) return 'other';
  if (type.level >= 1) return 'epic';
  if (type.level < 0) return 'subtask';
  const name = (type.name ?? '').toLowerCase();
  if (name.includes('bug') || name.includes('defect')) return 'bug';
  if (name.includes('story')) return 'story';
  if (name.includes('task')) return 'task';
  return 'other';
}

export type PriorityMark = 'urgent' | 'highest' | 'high' | 'medium' | 'low' | 'lowest' | 'none' | 'other';

const PRIORITY_NAMES: Readonly<Record<string, PriorityMark>> = {
  urgent: 'urgent', blocker: 'urgent', critical: 'urgent',
  highest: 'highest', high: 'high', major: 'high',
  medium: 'medium', normal: 'medium',
  low: 'low', minor: 'low', lowest: 'lowest', trivial: 'lowest',
  'no priority': 'none', none: 'none',
};

export function priorityMark(priority: ChoiceView | null | undefined): PriorityMark {
  if (!priority) return 'none';
  return PRIORITY_NAMES[(priority.name ?? '').trim().toLowerCase()] ?? 'other';
}

/** What a board's tracker calls a sprint, in the app's own sentences: a
 * Linear team plans cycles. */
export type PlanWord = 'sprint' | 'cycle';

export function planWord(kind: string | null | undefined): PlanWord {
  return kind === 'linear' ? 'cycle' : 'sprint';
}

/** What a pace counted with credit is made of (`PaceView.credit`), each
 * part an average a sprint in the unit the board is counted in, and how
 * many tickets' credit it leaves out; '' for a pace without credit. */
export function paceCreditWords(pace: PaceView | null, unit: string, plan: PlanWord = 'sprint'): string {
  const c = pace?.credit;
  if (!pace || !c) return '';
  const estimated = unit === 'points' || unit === 'time';
  const part = (a: { rows: number; estimate: number }) => formatPace(estimated ? a.estimate : a.rows, unit);
  const said = `A ${plan}'s pace: finished tickets ${part(c.finished)}, review credit ${part(c.review)}, support credit ${part(c.support)}.`;
  if (!c.unread) return said;
  return `${said} The review or support credit of ${c.unread} ${c.unread === 1 ? 'ticket' : 'tickets'} is not counted: who worked on ${c.unread === 1 ? 'it' : 'them'} is not read.`;
}

/** A part of a Backlog section's numbers line: plain, what a moved row
 * makes it (`to`, after an arrow), or a warning. */
export interface LinePart {
  readonly text: string;
  readonly tone?: 'to' | 'warn';
}

/** A Backlog section's numbers line (`SectionNumbers`), in the board's
 * measure: its points or time, else its tickets. An active sprint says how
 * much is done once it is read; a future sprint its total of about the
 * pace, and how far over; the backlog its tickets, points and, on a board
 * with estimates (`estimates`, the board's own unit), its tickets with no
 * estimate whatever unit it is counted in (`unit`). A moved row shows as
 * the number before, an arrow and the number it makes. */
export function sectionLine(kind: 'active' | 'future' | 'backlog', n: SectionNumbers, unit: string, estimates: string, plan: PlanWord = 'sprint'): LinePart[] {
  const estimated = unit === 'points' || unit === 'time';
  const measure = (t: { rows: number; estimate: number }) => (estimated ? t.estimate : t.rows);
  const bare = (v: number) => bareAmount(v, unit);
  const word = (v: number) => amountWord(v, unit);
  const tickets = (v: number) => (v === 1 ? ' ticket' : ' tickets');
  const parts: LinePart[] = [];
  /** `now`, after `was` and an arrow when a moved row changes it. */
  const moving = (was: number | null, now: number, after: string) => {
    if (was !== null && was !== now) parts.push({ text: `${bare(was)} ` }, { text: `→ ${bare(now)}${after}`, tone: 'to' });
    else parts.push({ text: `${bare(now)}${after}` });
  };
  const now = measure(n.total);
  const was = n.before ? measure(n.before) : null;
  if (kind === 'active') {
    if (n.done) parts.push({ text: `${bare(measure(n.done))} of ` });
    moving(was, now, `${word(now)}${n.done ? ' done' : ''}`);
    return parts;
  }
  if (kind === 'future') {
    if (!n.pace) {
      moving(was, now, word(now));
      return parts;
    }
    const pace = measure(n.pace);
    moving(was, now, '');
    const last = n.pace.sprints === 1 ? `the last ${plan}` : `the last ${n.pace.sprints} ${plan}s' average`;
    parts.push({ text: ` of about ${formatPace(pace, unit)}, ${last}${n.pace.credit ? ' with credit' : ''}` });
    if (n.over > 0) parts.push({ text: ' · ' }, { text: `${bare(Math.round(n.over * 10) / 10)} over`, tone: 'warn' });
    const unread = n.pace.credit?.unread ?? 0;
    if (unread > 0) parts.push({ text: ' · ' }, { text: `credit of ${unread}${tickets(unread)} not counted`, tone: 'warn' });
    return parts;
  }
  const wasRows = n.before ? n.before.rows : null;
  if (wasRows !== null && wasRows !== n.total.rows) parts.push({ text: `${wasRows} ` }, { text: `→ ${n.total.rows}${tickets(n.total.rows)}`, tone: 'to' });
  else parts.push({ text: `${n.total.rows}${tickets(n.total.rows)}` });
  if (estimated) {
    parts.push({ text: ' · ' });
    moving(n.before ? n.before.estimate : null, n.total.estimate, word(n.total.estimate));
  }
  if (estimates !== 'points' && estimates !== 'time') return parts;
  const none = n.total.unestimated ?? 0;
  if (none > 0) parts.push({ text: ' · ' }, { text: `${none} without an estimate`, tone: 'warn' });
  return parts;
}
