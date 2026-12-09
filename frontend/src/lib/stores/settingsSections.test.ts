import { describe, expect, it } from 'vitest';
import { settingsUsesComputer } from './settingsSections';

describe('settingsUsesComputer', () => {
  // Each computer has its own Assistants switch: the page follows the
  // computer picked at the top of Settings.
  it('gives the Experimental page the computer picker', () => {
    expect(settingsUsesComputer('experimental')).toBe(true);
  });
});
