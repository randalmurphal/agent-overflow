import { afterEach, describe, expect, it } from 'vitest';
import { getSidebarJumpThreadIds, getVisibleSidebarThreadIds } from './sidebarThreadOrder';

afterEach(() => { document.body.innerHTML = ''; });

it('numbers front-burner targets across projects without changing cursor navigation', () => {
  document.body.innerHTML = `
    <section>
      <div data-sidebar-thread-id="draft"></div>
      <div data-sidebar-thread-id="front-a" data-sidebar-jump-target></div>
      <div data-sidebar-thread-id="child"></div>
      <div data-sidebar-thread-id="front-b" data-sidebar-jump-target></div>
      <div data-sidebar-thread-id="front-c" data-sidebar-jump-target></div>
      <div data-sidebar-thread-id="back"></div>
      <div data-sidebar-thread-id="unpinned"></div>
    </section>
    <section>
      <div data-sidebar-group-id="group"></div>
      <div data-sidebar-thread-id="member"></div>
      <div data-sidebar-thread-id="front-d" data-sidebar-jump-target></div>
      <div data-sidebar-thread-id="front-e" data-sidebar-jump-target></div>
    </section>`;
  expect(getSidebarJumpThreadIds()).toEqual(['front-a', 'front-b', 'front-c', 'front-d', 'front-e']);
  expect(getVisibleSidebarThreadIds()).toEqual([
    'draft', 'front-a', 'child', 'front-b', 'front-c', 'back', 'unpinned', 'member', 'front-d', 'front-e',
  ]);
});

it('caps jumps at nine distinct targets and ignores empty ids', () => {
  document.body.innerHTML = '<div data-sidebar-thread-id="" data-sidebar-jump-target></div>'
    + Array.from({ length: 12 }, (_, i) =>
      `<div data-sidebar-thread-id="t${i}" data-sidebar-jump-target></div>`
      + `<div data-sidebar-thread-id="t${i}" data-sidebar-jump-target></div>`,
    ).join('');
  expect(getSidebarJumpThreadIds()).toEqual(Array.from({ length: 9 }, (_, i) => `t${i}`));
});

it('returns no targets for an empty or absent sidebar', () => {
  expect(getSidebarJumpThreadIds()).toEqual([]);
  expect(getSidebarJumpThreadIds(null)).toEqual([]);
});

/** A rendered row the way SidebarTreeList and ThreadRow mark it. */
function row(id: string, opts: { group?: string; focused?: boolean; pin?: boolean } = {}): string {
  const shell = `<div data-testid="thread-row-shell"${opts.focused ? ' data-focused="true"' : ''}>`
    + `<div data-sidebar-thread-id="${id}"${opts.pin ? ' data-sidebar-jump-target' : ''}></div></div>`;
  return `<div role="listitem"${opts.group ? ` data-group-member="${opts.group}"` : ''}>${shell}</div>`;
}

describe('group-aware jumps', () => {
  const sidebar = (focused: string | null) => [
    row('pin-a', { pin: true, focused: focused === 'pin-a' }),
    '<div data-sidebar-group-id="old"></div>',
    row('old-1', { group: 'old', focused: focused === 'old-1' }),
    row('old-2', { group: 'old', focused: focused === 'old-2' }),
    row('pin-b', { pin: true }),
    '<div data-sidebar-group-id="new"></div>',
    row('new-1', { group: 'new' }),
    row('old-3', { group: 'old' }),
  ].join('');

  it('setting off: counts the top-level pins even while a group member is active', () => {
    document.body.innerHTML = sidebar('old-2');
    expect(getSidebarJumpThreadIds()).toEqual(['pin-a', 'pin-b']);
    expect(getSidebarJumpThreadIds(document, false)).toEqual(['pin-a', 'pin-b']);
  });

  it("setting on: numbers the active thread's group in sidebar order", () => {
    document.body.innerHTML = sidebar('old-2');
    expect(getSidebarJumpThreadIds(document, true)).toEqual(['old-1', 'old-2', 'old-3']);
  });

  it('setting on: falls back to the pins when the active thread is in no group', () => {
    document.body.innerHTML = sidebar('pin-a');
    expect(getSidebarJumpThreadIds(document, true)).toEqual(['pin-a', 'pin-b']);
    document.body.innerHTML = sidebar(null);
    expect(getSidebarJumpThreadIds(document, true)).toEqual(['pin-a', 'pin-b']);
  });

  it('setting on: caps a large group at nine', () => {
    document.body.innerHTML = Array.from({ length: 12 }, (_, i) =>
      row(`m${i}`, { group: 'big', focused: i === 0 })).join('');
    expect(getSidebarJumpThreadIds(document, true)).toEqual(Array.from({ length: 9 }, (_, i) => `m${i}`));
  });
});
