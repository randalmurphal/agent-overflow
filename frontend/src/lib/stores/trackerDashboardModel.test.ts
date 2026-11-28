// How a dashboard's numbers read, and the change mark against the range
// before: none for a number with no earlier value, a gap said in words,
// and the tone by the metric's good direction.

import { describe, expect, it } from 'vitest';
import { changeMark, drillCountWords, formatNum, GAP_TEXT, limitSide, limitWords, numValue, numWords, overLimit, pastLimitWords, showsTotal } from './trackerDashboardModel';
import { formatAmount } from '../utils/dashboardAmount';
import { along, band, categoryLabels, labelEvery, labelPlace, unitScale, valueEnds, valueScale } from '../components/issues/charts/chartScale';

describe('a number', () => {
  it('reads in its unit, as none, or as a gap', () => {
    expect(formatNum({ v: 3 }, 'estimate', 'points')).toBe('3 points');
    expect(formatNum({ v: 1 }, 'estimate', 'points')).toBe('1 point');
    expect(formatNum({ v: 2.25 }, 'days', 'points')).toBe('2.3 days');
    expect(formatNum({ v: 4 }, 'estimate', 'none')).toBe('4 tickets');
    expect(formatNum({ v: 1 }, 'tickets', 'points')).toBe('1 ticket');
    expect(formatNum({ v: 5400 }, 'estimate', 'time')).toBe('1.5h');
    expect(formatNum({}, 'tickets', 'points')).toBe('None');
    expect(formatNum({ gap: true }, 'tickets', 'points')).toBe(GAP_TEXT);
    expect(numValue({ gap: true })).toBeNull();
    expect(numValue({ v: 0 })).toBe(0);
  });

  it('says what it could not count beside it, and is not known when it counted nothing', () => {
    expect(formatNum({ v: 12, nc: 3 }, 'days', 'points')).toBe('12 days, 3 not counted');
    expect(formatNum({ nc: 2 }, 'tickets', 'points')).toBe('Not known, 2 not counted');
    expect(numWords({ nc: 2 }, 'tickets', 'points')).toEqual({ amount: 'Not known', word: '', value: 'Not known', notCounted: '2 not counted', notRead: '' });
    expect(numWords({ v: 1, nc: 1 }, 'tickets', 'points')).toEqual({ amount: '1', word: 'ticket', value: '1 ticket', notCounted: '1 not counted', notRead: '' });
    expect(numValue({ nc: 2 })).toBeNull();
  });

  it('of logged time says the days it could not read, and is not known when it counted nothing', () => {
    expect(formatNum({ ur: 3 }, 'time', 'points')).toBe('Not known, 3 days not read');
    expect(formatNum({ ur: 1 }, 'time', 'points')).toBe('Not known, 1 day not read');
    expect(numWords({ ur: 2 }, 'time', 'points')).toEqual({ amount: 'Not known', word: '', value: 'Not known', notCounted: '', notRead: '2 days not read' });
    expect(formatNum({ gap: true, ur: 2 }, 'time', 'points')).toBe(GAP_TEXT);
    expect(numWords({ old: true }, 'time', 'points')).toEqual({ amount: 'Not known', word: '', value: 'Not known', notCounted: '', notRead: 'older than the logged time kept' });
    expect(formatNum({ v: 0 }, 'time', 'points')).toBe('0m');
  });
});

describe('a drill\'s header', () => {
  it('counts tickets, and rows beside them when a ticket counts more than once', () => {
    expect(drillCountWords(5, 5)).toBe('5 tickets');
    expect(drillCountWords(1, 1)).toBe('1 ticket');
    expect(drillCountWords(6, 5)).toBe('6 rows, 5 tickets');
    expect(drillCountWords(2, 1)).toBe('2 rows, 1 ticket');
  });
});

describe('the change mark', () => {
  it('is none for a number with no earlier value, such as one that counts now', () => {
    expect(changeMark({ v: 3 }, undefined, 'up', 'tickets', 'points', null)).toBeNull();
    expect(changeMark({ v: 3 }, null, 'up', 'tickets', 'points', null)).toBeNull();
  });

  it('is none for a number without a value', () => {
    expect(changeMark({}, { v: 2 }, 'up', 'tickets', 'points', null)).toBeNull();
  });

  it('says how many days of the range before are not read when only those keep it from comparing', () => {
    expect(changeMark({ v: 3600 }, { ur: 10 }, 'up', 'time', 'points', null)).toEqual({ kind: 'gap', text: '10 days of the range before are not read.' });
    expect(changeMark({ v: 3600 }, { ur: 1 }, 'up', 'time', 'points', null)).toEqual({ kind: 'gap', text: '1 day of the range before is not read.' });
    expect(changeMark({ v: 3600 }, { old: true }, 'up', 'time', 'points', null)).toEqual({ kind: 'gap', text: 'The range before is older than the logged time kept.' });
  });

  it('is none when either range is not known, and stands beside what was not counted', () => {
    expect(changeMark({ nc: 2 }, { v: 2 }, 'up', 'tickets', 'points', null)).toBeNull();
    expect(changeMark({ v: 3 }, { nc: 1 }, 'up', 'tickets', 'points', null)).toBeNull();
    expect(changeMark({ v: 3, nc: 1 }, { v: 2 }, 'up', 'tickets', 'points', null)).toMatchObject({ kind: 'change', direction: 'up' });
  });

  it('names the range before and the tickets it did not count', () => {
    const before = { previous: 'the 2 weeks before' };
    expect(changeMark({ v: 1 }, { v: 0.5, nc: 2 }, 'up', 'tickets', 'points', before)).toMatchObject({ direction: 'up', text: 'Up 0.5 tickets from 0.5, the 2 weeks before, 2 not counted then' });
    expect(changeMark({ v: 1 }, { v: 1, nc: 1 }, 'up', 'tickets', 'points', before)).toMatchObject({ direction: 'same', text: 'Same as before, the 2 weeks before, 1 not counted then' });
    expect(changeMark({ v: 1 }, { v: 0.5 }, 'up', 'tickets', 'points', before)).toMatchObject({ text: 'Up 0.5 tickets from 0.5, the 2 weeks before' });
  });

  it('says why when the range before is a gap', () => {
    const why = 'This computer keeps fewer than 5 finished sprints before these to compare with.';
    expect(changeMark({ v: 3 }, { gap: true }, 'up', 'tickets', 'points', { previous_gap: why })).toEqual({ kind: 'gap', text: why });
  });

  it('is good, bad or neutral by the metric\'s good direction', () => {
    expect(changeMark({ v: 12 }, { v: 9 }, 'up', 'estimate', 'points', null)).toEqual({ kind: 'change', direction: 'up', tone: 'good', text: 'Up 3 points from 9' });
    expect(changeMark({ v: 12 }, { v: 9 }, 'down', 'estimate', 'points', null)).toMatchObject({ direction: 'up', tone: 'bad' });
    expect(changeMark({ v: 2 }, { v: 4.5 }, 'down', 'days', 'points', null)).toEqual({ kind: 'change', direction: 'down', tone: 'good', text: 'Down 2.5 days from 4.5' });
    expect(changeMark({ v: 2 }, { v: 4 }, '', 'tickets', 'points', null)).toMatchObject({ direction: 'down', tone: 'neutral' });
    expect(changeMark({ v: 4 }, { v: 4 }, 'up', 'tickets', 'points', null)).toEqual({ kind: 'change', direction: 'same', tone: 'neutral', text: 'Same as before' });
  });
});

describe('an amount below 0', () => {
  it('reads as its size with a minus, time in hours or minutes as above 0', () => {
    expect(formatAmount(-7200, 'time', 'points')).toBe('-2h');
    expect(formatAmount(-5400, 'estimate', 'time')).toBe('-1.5h');
    expect(formatAmount(-600, 'time', 'points')).toBe('-10m');
    expect(formatAmount(-10, 'time', 'points')).toBe('0m');
    expect(formatAmount(7200, 'time', 'points')).toBe('2h');
    expect(formatAmount(-2.5, 'estimate', 'points')).toBe('-2.5');
  });
});

describe('the charts\' geometry', () => {
  it('rounds the value axis to 1, 2 or 5 steps from 0', () => {
    expect(valueScale(0)).toEqual({ min: 0, max: 1, ticks: [0, 1] });
    expect(valueScale(17)).toEqual({ min: 0, max: 20, ticks: [0, 5, 10, 15, 20] });
    expect(valueScale(3)).toEqual({ min: 0, max: 3, ticks: [0, 1, 2, 3] });
    expect(valueScale(0.7).max).toBeCloseTo(0.8);
  });

  it('reads the axis in the numbers\' unit: time in whole hours, labeled as the numbers are', () => {
    const hours = unitScale(7200, 'time', 'points');
    expect(hours.max).toBe(7200);
    expect(hours.ticks.map((t) => t.label)).toEqual(['0m', '30m', '1h', '1.5h', '2h']);
    expect(unitScale(30 * 3600, 'estimate', 'time').ticks.map((t) => t.label)).toEqual(['0m', '10h', '20h', '30h']);
    expect(unitScale(17, 'tickets', 'points').ticks.map((t) => [t.value, t.label])).toEqual([[0, '0'], [5, '5'], [10, '10'], [15, '15'], [20, '20']]);
  });

  it('steps a time axis below an hour in whole minutes, so no two ticks read the same', () => {
    expect(unitScale(60, 'time', 'points').ticks.map((t) => t.label)).toEqual(['0m', '1m']);
    expect(unitScale(150, 'time', 'points').ticks.map((t) => t.label)).toEqual(['0m', '1m', '2m', '3m']);
    expect(unitScale(7 * 60, 'time', 'points').ticks.map((t) => t.label)).toEqual(['0m', '2m', '4m', '6m', '8m']);
    expect(unitScale(20, 'time', 'points').ticks.map((t) => t.label)).toEqual(['0m', '1m']);
    for (let top = 1; top < 2 * 3600; top += 7) {
      const labels = unitScale(top, 'time', 'points').ticks.map((t) => t.label);
      expect(new Set(labels).size, `a top of ${top} s: ${labels.join(', ')}`).toBe(labels.length);
    }
  });

  it('reaches below 0 by the same step when a value is below 0, with 0 a tick', () => {
    expect(valueScale(17, 4, -6)).toEqual({ min: -10, max: 20, ticks: [-10, 0, 10, 20] });
    expect(valueScale(0, 4, -3)).toEqual({ min: -3, max: 0, ticks: [-3, -2, -1, 0] });
    expect(valueScale(2, 4, -2)).toEqual({ min: -2, max: 2, ticks: [-2, -1, 0, 1, 2] });
    // Nothing below 0 is the axis from 0, whatever is passed for it.
    expect(valueScale(17, 4, 0)).toEqual(valueScale(17));
    expect(valueScale(17, 4, 5)).toEqual(valueScale(17));
    expect(valueScale(17, 4, -Infinity)).toEqual(valueScale(17));
    expect(valueEnds([3, null, -2, 7, -5])).toEqual({ top: 7, bottom: -5 });
    expect(valueEnds([null])).toEqual({ top: 0, bottom: 0 });
    expect(valueEnds([4, 2])).toEqual({ top: 4, bottom: 0 });
    const scale = valueScale(17, 4, -6);
    expect([along(-10, scale, 90), along(0, scale, 90), along(20, scale, 90)]).toEqual([0, 30, 90]);
  });

  it('labels a time axis below 0 as its numbers read, in whole minutes below an hour', () => {
    expect(unitScale(7200, 'time', 'points', -3600).ticks.map((t) => t.label)).toEqual(['-1h', '0m', '1h', '2h']);
    expect(unitScale(120, 'time', 'points', -60).ticks.map((t) => t.label)).toEqual(['-1m', '0m', '1m', '2m']);
    expect(unitScale(0, 'time', 'points', -20).ticks.map((t) => t.label)).toEqual(['-1m', '0m']);
    expect(unitScale(5, 'estimate', 'points', -5).ticks.map((t) => [t.value, t.label])).toEqual([[-5, '-5'], [0, '0'], [5, '5']]);
    for (let reach = 1; reach < 2 * 3600; reach += 13) {
      const labels = unitScale(reach / 2, 'time', 'points', -reach).ticks.map((t) => t.label);
      expect(new Set(labels).size, `down to -${reach} s: ${labels.join(', ')}`).toBe(labels.length);
      expect(labels, `down to -${reach} s`).toContain('0m');
    }
  });

  it('counts its ticks whatever the top, the largest number included', () => {
    expect(valueScale(1.79e308, 4, -1.79e308).ticks).toEqual([-1.79e308, 0, 1.79e308]);
    expect(valueScale(0, 4, -Number.MIN_VALUE).ticks.length).toBeLessThanOrEqual(9);
    expect(valueScale(1.79e308)).toEqual({ min: 0, max: 1.79e308, ticks: [0, 1.79e308] });
    expect(valueScale(Number.MAX_VALUE).ticks).toHaveLength(2);
    expect(valueScale(Number.MIN_VALUE).ticks.length).toBeLessThanOrEqual(9);
    expect(valueScale(Infinity)).toEqual({ min: 0, max: 1, ticks: [0, 1] });
  });

  it('lays bands along a length with the gap between them', () => {
    expect(band(0, 3, 100, 2)).toEqual({ start: 0, size: 32 });
    expect(band(2, 3, 100, 2)).toEqual({ start: 68, size: 32 });
    expect(band(0, 0, 100)).toEqual({ start: 0, size: 0 });
  });

  it('draws every label that fits and skips the rest evenly', () => {
    expect(labelEvery(10, 640)).toBe(1);
    expect(labelEvery(10, 320)).toBe(2);
    expect(labelEvery(12, 100)).toBe(12);
  });

  it('cuts category labels to their room, keeping what tells them apart', () => {
    const sprints = Array.from({ length: 10 }, (_, i) => `WEB 6.26 Sprint ${i + 1}`);
    // Ten labels in 640 px: each has about 10 characters.
    const ten = categoryLabels(sprints, 640);
    expect(ten.every).toBe(1);
    expect(ten.texts).toEqual(sprints.map((_, i) => `…Sprint ${i + 1}`));
    expect(new Set(ten.texts).size, 'no two labels read the same').toBe(10);
    // Too narrow for all: every other one, each in its doubled room.
    const narrow = categoryLabels(sprints, 320);
    expect(narrow.every).toBe(2);
    expect(narrow.texts[8]).toBe('…Sprint 9');
    // Labels that fit are whole, a shared start and all.
    expect(categoryLabels(['Nov 3', 'Nov 10', 'Nov 17'], 400).texts).toEqual(['Nov 3', 'Nov 10', 'Nov 17']);
    // One label, or labels with nothing shared, are cut at the end.
    expect(categoryLabels(['A very long name of one bucket'], 60).texts).toEqual(['A very l…']);
    expect(categoryLabels(['Alpha team backlog', 'Beta team backlog'], 130).texts).toEqual(['Alpha tea…', 'Beta team…']);
    // What is shared ends at a word, so no label starts mid-word.
    expect(categoryLabels(['Sprint 10 planning', 'Sprint 11 planning'], 130).texts).toEqual(['…10 plann…', '…11 plann…']);
    for (const set of [ten, narrow]) {
      const room = Math.floor((set === ten ? 640 : 320) / Math.ceil(10 / set.every) / 5.6);
      expect(Math.max(...set.texts.map((t) => t.length))).toBeLessThan(room);
    }
  });

  it('holds a label at the edge it would cross', () => {
    expect(labelPlace(200, 'Sprint 5', 0, 400)).toEqual({ x: 200, anchor: 'middle' });
    expect(labelPlace(395, '…Sprint 10', 0, 400)).toEqual({ x: 400, anchor: 'end' });
    expect(labelPlace(4, '…Sprint 1', 0, 400)).toEqual({ x: 0, anchor: 'start' });
    expect(labelPlace(4, '…Sprint 1', -36, 400)).toEqual({ x: 4, anchor: 'middle' });
  });
});

describe("a number's limit", () => {
  it('warns below it where up is good news, else above it, and not with no limit or no value', () => {
    expect([limitSide('up'), limitSide('down'), limitSide('')]).toEqual(['below', 'above', 'above']);
    const three = { value: 3, unit: 'tickets' };
    expect(overLimit({ v: 4 }, 'tickets', 'points', three, 'down')).toBe(true);
    expect(overLimit({ v: 3 }, 'tickets', 'points', three, 'down')).toBe(false);
    expect(overLimit({ v: 4 }, 'tickets', 'points', three, '')).toBe(true);
    expect(overLimit({ v: 2 }, 'tickets', 'points', three, 'up')).toBe(true);
    expect(overLimit({ v: 3 }, 'tickets', 'points', three, 'up')).toBe(false);
    expect(overLimit({ v: 4 }, 'tickets', 'points', null, 'down')).toBe(false);
    expect(overLimit({ nc: 2 }, 'tickets', 'points', { value: 0, unit: 'tickets' }, 'down')).toBe(false);
    // A number in another unit than its limit's is never past it.
    expect(overLimit({ v: 20 }, 'estimate', 'points', { value: 25, unit: 'tickets' }, 'up')).toBe(false);
    expect(overLimit({ v: 20 }, 'estimate', 'none', { value: 25, unit: 'tickets' }, 'up')).toBe(true);
    // Logged time is in seconds, as its limit is stored.
    expect(overLimit({ v: 7200 }, 'time', 'points', { value: 3600, unit: 'seconds' }, '')).toBe(true);
    expect(overLimit({ v: 1800 }, 'time', 'points', { value: 3600, unit: 'seconds' }, '')).toBe(false);
    expect(overLimit({ v: 15 }, 'estimate', 'time', { value: 25, unit: 'points' }, 'up')).toBe(false);
    expect(overLimit({ v: 15 }, 'estimate', 'time', { value: 25, unit: 'seconds' }, 'up')).toBe(true);
    expect(overLimit({ v: 3 }, 'days', '', { value: 2, unit: 'days' }, 'down')).toBe(true);
  });

  it('reads in the unit it was set in, whatever the count is in', () => {
    expect(limitWords({ value: 7200, unit: 'seconds' })).toBe('2h');
    expect(limitWords({ value: 3, unit: 'points' })).toBe('3 points');
    expect(limitWords({ value: 1, unit: 'tickets' })).toBe('1 ticket');
    expect(limitWords({ value: 2.5, unit: 'days' })).toBe('2.5 days');
    expect(pastLimitWords({ value: 3, unit: 'tickets' }, 'up')).toBe('under your limit of 3 tickets');
  });
});

describe("a table's totals", () => {
  it('are shown for named series that do not overlap, and for no other', () => {
    expect(showsTotal({}, ['Committed', 'Added'])).toBe(true);
    expect(showsTotal({ overlap: true }, ['Committed', 'Done'])).toBe(false);
    expect(showsTotal({}, [''])).toBe(false);
  });
});
