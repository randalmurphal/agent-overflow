import { describe, expect, it } from 'vitest';
import { timeInStatus } from './boardFormat';

describe('a card\'s time in its status', () => {
  const DAY = 86_400_000;
  const now = 10 * DAY;

  it('counts whole days, says under a day within the first, and says nothing while the time is unknown', () => {
    expect(timeInStatus(now - 3 * DAY - 1000, now, 'To Do')).toBe('3 days in To Do');
    expect(timeInStatus(now - DAY, now, 'To Do')).toBe('1 day in To Do');
    expect(timeInStatus(now - DAY + 1, now, 'In Progress')).toBe('Under a day in In Progress');
    expect(timeInStatus(now, now, '')).toBe('Under a day in this status');
    expect(timeInStatus(0, now, 'To Do')).toBeNull();
    expect(timeInStatus(undefined, now, 'To Do')).toBeNull();
    expect(timeInStatus(now + 1, now, 'To Do'), 'a time after now is no time in the status').toBeNull();
  });
});
