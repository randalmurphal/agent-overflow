import { describe, expect, it } from 'vitest';
import type { TimeEntryView, WorklogDays, WorklogView } from '../../../bindings/agent-overflow/internal/trackerapp/models';
import { addDays, cardDays, cardState, isWeekend, localDay, mondayOf, uncountedText, unreadWeek, weekDays, weekDrafted, weekLoading, weekQuestions, weekShape, weekTickets, weekTotalNote } from './trackerTimeModel';

function log(id: string, day: string, spent: number, issue = '10001', key = 'WEB-1', title = 'First story'): WorklogView {
  return { id, issue, key, title, author: 'acct-1', day, spent_seconds: spent, updated: 1 };
}

function answer(worklogs: WorklogView[], extra: Partial<WorklogDays> = {}): WorklogDays {
  return { worklogs, ...extra };
}

const MONDAY = '2026-11-09';

describe('week days', () => {
  it('finds the Monday of every day of a week, across a month and a year', () => {
    expect(weekDays(MONDAY).map(mondayOf)).toEqual(Array(7).fill(MONDAY));
    expect(mondayOf('2026-12-03')).toBe('2026-11-30');
    expect(mondayOf('2027-01-03')).toBe('2026-12-28');
    expect(weekDays('2026-12-28')).toEqual(['2026-12-28', '2026-12-29', '2026-12-30', '2026-12-31', '2027-01-01', '2027-01-02', '2027-01-03']);
  });

  it('moves by days across a daylight saving change, which a day string has none of', () => {
    expect(addDays('2026-03-07', 1)).toBe('2026-03-08');
    expect(addDays('2026-03-08', 1)).toBe('2026-03-09');
    expect(addDays('2026-11-01', -1)).toBe('2026-10-31');
  });

  it('takes today from the window\'s local date', () => {
    expect(localDay(new Date(2026, 0, 5, 23, 59))).toBe('2026-01-05');
  });

  it('knows the weekend', () => {
    expect(weekDays(MONDAY).map(isWeekend)).toEqual([false, false, false, false, false, true, true]);
  });

  it('refuses what is not a day, loudly', () => {
    expect(() => mondayOf('2026-1-9')).toThrow(/is not a day/);
  });
});

describe('weekShape', () => {
  it('shows Monday to Friday with each day\'s entries and total, and the week\'s', () => {
    const shape = weekShape(MONDAY, answer([log('1', '2026-11-09', 3600), log('2', '2026-11-09', 1800, '10002', 'WEB-2', 'Second'), log('3', '2026-11-11', 5400)]));
    expect(shape.days.map((d) => d.day)).toEqual(weekDays(MONDAY).slice(0, 5));
    expect(shape.days.map((d) => d.total)).toEqual([5400, 0, 5400, 0, 0]);
    expect(shape.days[0].entries.map((w) => w.id)).toEqual(['1', '2']);
    expect(shape.total).toBe(10_800);
    expect(shape.uncounted).toBe(0);
  });

  it('adds Saturday or Sunday only for a week that holds time on it', () => {
    expect(weekShape(MONDAY, answer([log('1', '2026-11-15', 600)])).days.map((d) => d.day)).toEqual([...weekDays(MONDAY).slice(0, 5), '2026-11-15']);
    expect(weekShape(MONDAY, answer([], { unread: ['2026-11-14'] })).days).toHaveLength(5);
  });

  it('gives an unread day no total, never 0h, and leaves it out of the week\'s', () => {
    const shape = weekShape(MONDAY, answer([log('1', '2026-11-09', 3600)], { unread: ['2026-11-10', '2026-11-11'] }));
    expect(shape.days.map((d) => [d.total, d.uncounted])).toEqual([[3600, null], [null, 'unread'], [null, 'unread'], [0, null], [0, null]]);
    expect(shape.uncounted).toBe(2);
    expect(shape.total).toBe(3600);
  });

  it('with more, totals only the days before the last worklog\'s day', () => {
    const shape = weekShape(MONDAY, answer([log('1', '2026-11-09', 3600), log('2', '2026-11-10', 60), log('3', '2026-11-10', 60, '10002', 'WEB-2')], { more: true }));
    expect(shape.days.map((d) => d.uncounted)).toEqual([null, 'partial', 'partial', 'partial', 'partial']);
    expect(shape.total).toBe(3600);
    // A ticket's total counts the counted days alone, as the week's does.
    expect(weekTickets(shape).map((t) => [t.key, t.total])).toEqual([['WEB-1', 3600], ['WEB-2', 0]]);
  });

  it('makes a row per ticket by key, with each day\'s entries in its cells', () => {
    const shape = weekShape(MONDAY, answer([
      log('1', '2026-11-09', 3600, '10101', 'WEB-101'),
      log('2', '2026-11-09', 1800, '10012', 'WEB-12'),
      log('3', '2026-11-10', 900, '10012', 'WEB-12'),
      log('4', '2026-11-10', 300, '10012', 'WEB-12'),
      log('5', '2026-11-10', 60, '99', '', ''),
    ]));
    expect(weekTickets(shape).map((t) => t.key || t.issue)).toEqual(['WEB-12', 'WEB-101', '99']);
    const web12 = weekTickets(shape)[0];
    expect(web12.cells.map((c) => c.map((w) => w.id))).toEqual([['2'], ['3', '4'], [], [], []]);
    expect(web12.total).toBe(3000);
  });

  it('names a ticket from any entry that names it', () => {
    const shape = weekShape(MONDAY, answer([log('1', '2026-11-09', 60, '7', '', ''), log('2', '2026-11-10', 60, '7', 'WEB-7', 'Seventh')]));
    expect(weekTickets(shape).map((t) => [t.key, t.title])).toEqual([['WEB-7', 'Seventh']]);
  });
});

function entry(id: number, day: string, minutes: number, extra: Partial<TimeEntryView> = {}): TimeEntryView {
  return { id, revision: 1, connection: 'c1', day, issue: '10001', key: 'WEB-1', title: 'First story', minutes, reason: 'Commits', by: 'agent', thread: 't1', call: 'call-1', state: 'drafted', ...extra };
}

function question(id: number, day: string, minutes: number, extra: Partial<TimeEntryView> = {}): TimeEntryView {
  return entry(id, day, minutes, { issue: undefined, key: undefined, title: undefined, reason: 'A call not on the calendar.', offers: [{ issue: '10002', key: 'WEB-2' }], ...extra });
}

describe('the agent\'s draft in a week', () => {
  it('puts drafted entries under their day and ticket, questions apart, and counts what an approval posts', () => {
    const shape = weekShape(MONDAY, answer([log('1', '2026-11-09', 3600)], { drafted: [
      entry(1, '2026-11-09', 90),
      entry(2, '2026-11-10', 30, { issue: '10002', key: 'WEB-2', title: 'Second story' }),
      question(3, '2026-11-10', 25),
      entry(4, '2026-11-11', 60, { state: 'unknown' }),
    ] }));
    const [mon, tue, wed, thu] = shape.days;
    expect(mon.drafted.map((e) => e.id)).toEqual([1]);
    expect(mon.draftedMinutes).toBe(90);
    expect(tue.questions.map((e) => e.id)).toEqual([3]);
    expect(tue.draftedMinutes).toBe(30);
    // An entry of unknown outcome shows on its day and is never approved.
    expect(wed.drafted.map((e) => e.id)).toEqual([4]);
    expect(wed.draftedMinutes).toBe(0);
    expect([mon.mark, tue.mark, wed.mark, thu.mark]).toEqual(['drafted', 'question', 'drafted', 'none']);
    expect(shape.draft).toEqual({ days: 2, entries: 2, questions: 1, minutes: 120, threads: ['t1'], logged: { seconds: 0, worklogs: 0 } });
    expect(weekDrafted(shape).map((e) => e.id)).toEqual([1, 2, 3]);
    expect(weekQuestions(shape).map((q) => q.map((e) => e.id))).toEqual([[], [3], [], [], []]);
    const rows = weekTickets(shape);
    expect(rows.map((r) => [r.key, r.drafted.map((c) => c.map((e) => e.id))])).toEqual([
      ['WEB-1', [[1], [], [4], [], []]],
      ['WEB-2', [[], [2], [], [], []]],
    ]);
    // A drafted cell's time is not the ticket's logged total.
    expect(rows[0].total).toBe(3600);
  });

  // The worklogs say what is logged: a posted entry whose worklog was
  // deleted or moved is no time on its day.
  it('draws no entry left out or posted, and counts what the draft logged by the worklogs the read holds', () => {
    const shape = weekShape(MONDAY, answer([log('w9', '2026-11-09', 1800)], { drafted: [
      entry(1, '2026-11-09', 30, { state: 'posted', worklog: 'w9' }),
      entry(2, '2026-11-10', 30, { state: 'posted', worklog: 'w10' }),
      question(3, '2026-11-10', 25, { state: 'left_out' }),
    ] }));
    expect(shape.days[0].drafted).toEqual([]);
    expect(shape.days[0].mark).toBe('logged');
    expect(shape.days[1].drafted).toEqual([]);
    expect(shape.days[1].questions).toEqual([]);
    expect(shape.days[1].mark).toBe('none');
    expect(shape.draft.entries).toBe(0);
    expect(shape.draft.logged).toEqual({ seconds: 1800, worklogs: 1 });
  });

  it('shows a weekend day that holds a draft', () => {
    const shape = weekShape(MONDAY, answer([], { drafted: [entry(1, '2026-11-14', 60)] }));
    expect(shape.days.map((d) => d.day).at(-1)).toBe('2026-11-14');
  });

  it('shows a weekend day that is today, so today has a column, and no other empty weekend day', () => {
    const days = (today: string) => weekShape(MONDAY, answer([]), today).days.map((d) => d.day);
    expect(days('2026-11-14')).toEqual(['2026-11-09', '2026-11-10', '2026-11-11', '2026-11-12', '2026-11-13', '2026-11-14']);
    expect(days('2026-11-15').at(-1)).toBe('2026-11-15');
    expect(days('2026-11-11')).toHaveLength(5);
    // Another week's Saturday is not this week's.
    expect(days('2026-11-21')).toHaveLength(5);
  });

  it('draws a week with no answer yet as its days, each unread', () => {
    const shape = weekShape(MONDAY, unreadWeek(MONDAY), '2026-11-10');
    expect(shape.days.map((d) => d.uncounted)).toEqual(['unread', 'unread', 'unread', 'unread', 'unread']);
    expect(weekLoading(shape, true)).toBe(true);
  });
});

describe('a call\'s card', () => {
  it('groups the entries by the days its row names, a day with none left included', () => {
    expect(cardDays([entry(1, '2026-11-10', 60)], ['2026-11-09', '2026-11-10']).map((d) => [d.day, d.entries.map((e) => e.id)])).toEqual([
      ['2026-11-09', []],
      ['2026-11-10', [1]],
    ]);
  });

  it('says what is left: time to approve, questions only, logged time, nothing to approve, or no entry', () => {
    expect(cardState([entry(1, '2026-11-09', 60), entry(2, '2026-11-10', 30), question(3, '2026-11-10', 25)])).toEqual({ kind: 'draft', days: 2, minutes: 90 });
    expect(cardState([question(3, '2026-11-10', 25), entry(1, '2026-11-09', 60, { state: 'posted' })])).toEqual({ kind: 'questions', questions: 1 });
    expect(cardState([entry(1, '2026-11-09', 60, { state: 'posted' }), entry(2, '2026-11-10', 30, { state: 'posted' })])).toEqual({ kind: 'logged', minutes: 90, worklogs: 2 });
    expect(cardState([entry(1, '2026-11-09', 60, { state: 'unknown' })])).toEqual({ kind: 'settled' });
    expect(cardState([])).toEqual({ kind: 'empty' });
  });
});

describe('a week being read', () => {
  const unread = [...weekDays(MONDAY)];

  it('is loading only while its read is out and no day shown holds anything', () => {
    const nothing = weekShape(MONDAY, answer([], { unread }));
    expect(weekLoading(nothing, true)).toBe(true);
    expect(weekLoading(nothing, false), 'a read that ended leaves the days as they are').toBe(false);
    expect(weekLoading(weekShape(MONDAY, answer([log('1', '2026-11-09', 3600)], { unread: unread.slice(1) })), true), 'a day already read').toBe(false);
    expect(weekLoading(weekShape(MONDAY, answer([])), true), 'a week read before, read again').toBe(false);
  });

  it('says what its total leaves out, and that the days never read are being read', () => {
    const partRead = weekShape(MONDAY, answer([log('1', '2026-11-09', 3600)], { unread: ['2026-11-10', '2026-11-11'] }));
    expect(weekTotalNote(partRead, true)).toBe(', reading 2 days more…');
    expect(weekTotalNote(partRead, false)).toBe(', leaving out 2 days with no total');
    expect(weekTotalNote(weekShape(MONDAY, answer([log('1', '2026-11-09', 3600)], { unread: ['2026-11-10'] })), true)).toBe(', reading 1 day more…');
    expect(weekTotalNote(weekShape(MONDAY, answer([log('1', '2026-11-09', 3600)])), true)).toBe('');
    // A day cut short by the answer's end is not one a read in flight fills.
    const cut = weekShape(MONDAY, answer([log('1', '2026-11-09', 3600), log('2', '2026-11-10', 60)], { more: true }));
    expect(weekTotalNote(cut, true)).toBe(`, leaving out ${cut.uncounted} days with no total`);
  });

  it('says a day never read is being read while the read is out', () => {
    expect([uncountedText('unread', true), uncountedText('unread', false), uncountedText('partial', true)]).toEqual(['Reading…', 'Not read yet', 'Not all shown']);
  });
});
