import { expect, it } from 'vitest';
import { BUILTIN_MONITORS, MONITOR_COMPATIBILITY_LEGS } from './monitorTypes';

// A leg no built-in monitor belongs to selects nothing.
it('every compatibility leg has a built-in monitor', () => {
  expect(new Set(BUILTIN_MONITORS.map((monitor) => monitor.compatibilityLeg))).toEqual(new Set(MONITOR_COMPATIBILITY_LEGS));
});
