import { describe, expect, it } from 'vitest';
import { projectMonogram } from './projectMonogram';

describe('projectMonogram', () => {
  it.each([
    // Two words: the first character of each.
    ['agent-overflow', 'AO'],
    ['wails-fork', 'WF'],
    ['my_app', 'MA'],
    ['next.js', 'NJ'],
    ['acme/web', 'AW'],
    ['Side Project', 'SP'],
    ['agentOverflow', 'AO'],
    ['HTTPServer', 'HS'],
    // Three or more: the first and the last, so siblings differ.
    ['acme-app-web', 'AW'],
    ['acme-app-api', 'AA'],
    ['one two three four', 'OF'],
    // One word: its first two characters.
    ['dotfiles', 'DO'],
    ['.dotfiles', 'DO'],
    ['x', 'X'],
    // Punctuation is not an initial.
    ['@acme/web', 'AW'],
    ['(old) site', 'OS'],
    ['--web--', 'WE'],
    // Whole characters only.
    ['über-äpfel', 'ÜÄ'],
    ['e\u0301cole-web', 'E\u0301W'],
    ['日本語', '日本'],
    ['𝒜𝒷-𝒸', '𝒜𝒸'],
    ['👩‍💻🚀', '👩‍💻🚀'],
    ['ßeta-web', 'SW'],
    // Nothing to read.
    ['...', '..'],
    ['  ', '?'],
    ['', '?'],
  ])('%j is %j', (name, expected) => {
    expect(projectMonogram(name)).toBe(expected);
  });

  it.each([
    ['web', 'clients', 'CW'],
    ['web', 'personal', 'PW'],
    ['web', 'clients/acme', 'CW'],
    ['web', '', 'WE'],
    ['agent-overflow', 'work', 'WA'],
    ['web', '@work', 'WW'],
  ])('name %j with prefix %j is %j', (name, prefix, expected) => {
    expect(projectMonogram(name, prefix)).toBe(expected);
  });
});
