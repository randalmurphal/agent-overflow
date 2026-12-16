// Desktop fits the project, title and inline workspace into the space
// ahead of the actions. Only panes too small for both groups wrap.
// Real layout: happy-dom reports no geometry.

import { afterEach, beforeEach, expect, it } from 'vitest';
import { mount, unmount, tick } from 'svelte';
import '../../../app.css';
import ChatHeader from './ChatHeader.svelte';
import { buildPane, makeThread } from '../../../test/helpers/chat';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { listProjectLocal } from '../../stores/projects.svelte';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { __seedGitStatusForTest } from '../../stores/gitStatusStore.svelte';
import { PANE_DENSITY_MIN_WIDTHS } from '../../utils/paneWidths';
import { enterCreateBranchMode } from '../../stores/worktreeIntent.svelte';
import { stageBackend, resetStagedBackends } from '../../../test/helpers/backends';
import { noteThread } from '../../transport/entityIndex';
import { TransportError } from '../../transport/wsClient';

const PROJECT = 'agent-overflow';
const LONG_PROJECT = 'a-project-with-a-very-long-descriptive-name-indeed';
const LONG_TITLE = 'BLITZ-965 adversarial review (MR !515 + release two) and every follow-up it turned up';
const TITLE_FLOOR_PX = 128;
const ONE_ROW_MAX_PX = 48;
// The narrowest a thread pane gets on the desktop.
const NARROWEST_PANE_PX = PANE_DENSITY_MIN_WIDTHS.compact;

let host: HTMLDivElement;
const mounted: ReturnType<typeof mount>[] = [];

function addProject(name: string): void {
  listProjectLocal({
    id: 'project-1',
    path: '/tmp/workspace',
    name,
    sortPosition: 0,
    createdAt: 0,
    updatedAt: 0,
    archived: false,
  });
}

beforeEach(() => {
  setCompactLayoutForTest(false);
  host = document.createElement('div');
  document.body.append(host);
  addProject(PROJECT);
  // The cluster at its usual fullest: PR badge, diff badge, the git split
  // button and the actions menu.
  __seedGitStatusForTest('/tmp/workspace', {
    isRepo: true,
    branch: 'feature/header',
    isDefaultBranch: false,
    hasChanges: true,
    insertions: 128,
    deletions: 64,
    fileCount: 3,
    hasUpstream: true,
    aheadCount: 0,
    behindCount: 0,
    hasOriginRemote: true,
    forge: 'gitlab',
    openPrUrl: 'https://gitlab.example.com/o/r/-/merge_requests/515',
    openPrNumber: 515,
  });
  setBindingMock('ListAvailableEditors', async () => []);
  setBindingMock('GetEditorSettings', async () => ({ preference: '' }));
});

afterEach(async () => {
  for (const app of mounted.splice(0)) await unmount(app);
  host.remove();
  resetStagedBackends();
});

async function mountHeader(width: number, title = LONG_TITLE) {
  host.style.width = `${width}px`;
  const pane = await buildPane(makeThread({ title }));
  mounted.push(mount(ChatHeader, { target: host, props: { pane } }));
  const q = (id: string) => host.querySelector<HTMLElement>(`[data-testid="${id}"]`)!;
  await tick();
  await new Promise(requestAnimationFrame);
  await new Promise(requestAnimationFrame);
  return {
    pane,
    branch: q('branch-picker-trigger'),
    env: q('env-picker-trigger'),
    header: q('chat-header'),
    crumb: q('chat-header-project'),
    title: q('chat-header-title'),
    promote: q('pane-promote'),
    close: q('pane-close'),
    prBadge: q('chat-header-pr-badge'),
    more: q('chat-header-more'),
  };
}

function expectOneRow(header: HTMLElement): void {
  expect(header.getBoundingClientRect().height, 'the cluster shares the title row').toBeLessThan(ONE_ROW_MAX_PX);
}

function expectNothingPastTheHeader(header: HTMLElement): void {
  const right = header.getBoundingClientRect().right;
  for (const el of header.querySelectorAll('*')) {
    expect(el.getBoundingClientRect().right, el.outerHTML.slice(0, 80)).toBeLessThanOrEqual(right + 1);
  }
}

it.each([1200, 1000, 900])('shows the whole project name and truncates the title at %ipx', async (width) => {
  const { header, crumb, title } = await mountHeader(width);
  const separators = Array.from(header.querySelectorAll('span[aria-hidden="true"]')).filter(el => el.textContent === '/');
  expect(separators).toHaveLength(2);
  expect(getComputedStyle(separators[1]).fontSize).toBe(getComputedStyle(separators[0]).fontSize);
  const label = crumb.querySelector('span')!;
  expect(label.textContent).toBe(PROJECT);
  expect(label.scrollWidth, 'the crumb is not truncated').toBeLessThanOrEqual(label.clientWidth);
  expect(title.scrollWidth, 'the title is what truncates').toBeGreaterThan(title.clientWidth);
  expect(getComputedStyle(title).textOverflow).toBe('ellipsis');
  expect(title.getBoundingClientRect().width, 'the title keeps its floor').toBeGreaterThanOrEqual(TITLE_FLOOR_PX);
  expectOneRow(header);
  expectNothingPastTheHeader(header);
});

it.each([720, 620, NARROWEST_PANE_PX])('keeps the branch label and direct worktree button at %ipx', async width => {
  const { header, crumb, title, branch, env } = await mountHeader(width);
  expect(crumb.textContent?.trim()).toBe(PROJECT);
  expect(crumb.querySelector('span')!.clientWidth).toBeGreaterThan(0);
  expect(branch.textContent?.trim()).toBe('feature/header');
  expect(branch.offsetWidth).toBeGreaterThan(70);
  expect(env.offsetWidth).toBeGreaterThanOrEqual(20);
  expect(env.innerText.trim()).toBe('');
  expect(env.title).toContain('Base');
  expect(title.clientWidth).toBeGreaterThan(40);
  expectOneRow(header);
  expectNothingPastTheHeader(header);
});

it('retains a truncated project label at split widths', async () => {
  addProject(LONG_PROJECT);
  const { header, crumb, title, prBadge } = await mountHeader(640);
  expect(crumb.textContent?.trim()).toBe(LONG_PROJECT);
  const label = crumb.querySelector('span')!;
  expect(label.clientWidth).toBeGreaterThan(0);
  expect(label.scrollWidth).toBeGreaterThan(label.clientWidth);
  expect(title.clientWidth).toBeGreaterThan(80);
  expect(prBadge.getBoundingClientRect().top).toBeLessThan(title.getBoundingClientRect().bottom);
  expectOneRow(header);
  expectNothingPastTheHeader(header);
});

it('wraps the cluster itself only in a pane narrower than the cluster', async () => {
  const { header, prBadge, more } = await mountHeader(240);
  expect(more.getBoundingClientRect().top).toBeGreaterThan(prBadge.getBoundingClientRect().top);
  expectNothingPastTheHeader(header);
});

async function startRename(title: HTMLElement): Promise<HTMLInputElement> {
  title.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
  await tick();
  await tick();
  return host.querySelector<HTMLInputElement>('[data-testid="chat-header-title-input"]')!;
}

it('gives the rename editor the spare width of the row', async () => {
  const { header, title, close, prBadge } = await mountHeader(1100, 'Ops');
  const input = await startRename(title);
  const inputBox = input.getBoundingClientRect();
  expect(prBadge.getBoundingClientRect().top).toBeLessThan(inputBox.bottom);
  // It fills the row up to the controls after it rather than hugging "Ops".
  expect(inputBox.width).toBeGreaterThan(300);
  expect(close.getBoundingClientRect().left).toBeGreaterThanOrEqual(inputBox.right);
  expectOneRow(header);
  expectNothingPastTheHeader(header);
});

it('keeps the rename editor at the title floor, with the cluster where it was', async () => {
  // The wrapped header: entering and leaving rename must not pull the
  // cluster back onto the first row and squeeze the editor.
  addProject(LONG_PROJECT);
  const { header, title, prBadge } = await mountHeader(440);
  expect(prBadge.getBoundingClientRect().top).toBeGreaterThanOrEqual(title.getBoundingClientRect().bottom);
  const input = await startRename(title);
  const inputBox = input.getBoundingClientRect();
  expect(inputBox.width).toBeGreaterThanOrEqual(TITLE_FLOOR_PX);
  expect(prBadge.getBoundingClientRect().top).toBeGreaterThanOrEqual(inputBox.bottom);
  expectNothingPastTheHeader(header);

  input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
  await tick();
  const restored = host.querySelector<HTMLElement>('[data-testid="chat-header-title"]')!;
  expect(prBadge.getBoundingClientRect().top).toBeGreaterThanOrEqual(restored.getBoundingClientRect().bottom);
  expectNothingPastTheHeader(header);
});

it('keeps a refused rename beside its editor, with the cluster where it was', async () => {
  setBindingMock('RenameThread', async () => {
    throw new TransportError('assistant_name_taken', 'The assistant "Ops" already has that name; names are unique on this computer.');
  });
  addProject(LONG_PROJECT);
  const { header, title, prBadge } = await mountHeader(440);
  const input = await startRename(title);
  const before = header.getBoundingClientRect().height;
  input.value = 'ops';
  input.dispatchEvent(new Event('input', { bubbles: true }));
  input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
  await expect.poll(() => host.querySelector('[data-testid="pane-title-rename-error"]')).not.toBeNull();
  const error = host.querySelector<HTMLElement>('[data-testid="pane-title-rename-error"]')!;
  const inputBox = input.getBoundingClientRect();
  const errorBox = error.getBoundingClientRect();
  // One row for the editor and its refusal, the refusal cut to what is left.
  expect(errorBox.top).toBeLessThan(inputBox.bottom);
  expect(errorBox.left).toBeGreaterThanOrEqual(inputBox.right);
  expect(errorBox.width).toBeGreaterThan(0);
  // The refusal takes at most half of the editor's place.
  expect(errorBox.width).toBeLessThanOrEqual((errorBox.right - inputBox.left) / 2 + 1);
  expect(prBadge.getBoundingClientRect().top).toBeGreaterThanOrEqual(inputBox.bottom);
  expect(header.getBoundingClientRect().height, 'the refusal adds no row').toBe(before);
  expectNothingPastTheHeader(header);
});

it('shrinks the rename editor on a phone too narrow for it, clear of the controls beside it', async () => {
  // The compact title row does not wrap: what the editor cannot have, it
  // gives up, and it never lies over the badge or the menu.
  setCompactLayoutForTest(true);
  const { header, title, more } = await mountHeader(320);
  const badge = host.querySelector<HTMLElement>('[data-testid="review-toggle"]')!;
  const input = await startRename(title);
  const inputBox = input.getBoundingClientRect();
  expect(inputBox.width).toBeGreaterThan(0);
  expect(inputBox.right).toBeLessThanOrEqual(badge.getBoundingClientRect().left + 0.5);
  expect(more.getBoundingClientRect().right).toBeLessThanOrEqual(header.getBoundingClientRect().right + 0.5);
});

it.each([900, NARROWEST_PANE_PX])('leaves a short title its own width, with the pane controls at the far right, at %ipx', async (width) => {
  const { header, title, promote, close } = await mountHeader(width, 'Ops');
  expect(title.scrollWidth).toBeLessThanOrEqual(title.clientWidth);
  expect(title.getBoundingClientRect().width).toBeLessThan(64);
  expect(promote.getBoundingClientRect().left).toBeGreaterThanOrEqual(header.querySelector('[data-testid="chat-header-more"]')!.getBoundingClientRect().right);
  expect(close.getBoundingClientRect().left - promote.getBoundingClientRect().right).toBeLessThan(16);
  expectOneRow(header);
});

it('gives the cluster a second row in a header narrower than the pane minimum, with nothing cut off', async () => {
  // A maximized pane is as wide as the strip, which a small window makes
  // narrower than the pane minimum. With the cluster at its fullest the
  // title is at its floor there, so the cluster wraps whole.
  const { header, title, prBadge, more } = await mountHeader(440);
  const titleBox = title.getBoundingClientRect();
  expect(titleBox.width).toBeGreaterThanOrEqual(TITLE_FLOOR_PX);
  expect(prBadge.getBoundingClientRect().top).toBeGreaterThanOrEqual(titleBox.bottom);
  expect(more.getBoundingClientRect().top).toBe(prBadge.getBoundingClientRect().top);
  expectNothingPastTheHeader(header);
});

it('fits the pickers to the title and responds to a resize without changing the pane', async () => {
  const { header, pane } = await mountHeader(720, 'Ops');
  const env = header.querySelector<HTMLElement>('[data-testid="env-picker-trigger"]')!;
  expect(env.innerText.trim()).toBe('Base');
  await pane.switchThread(makeThread({ id: 'thread-2', title: LONG_TITLE }));
  await expect.poll(() => env.innerText.trim()).toBe('');
  expectOneRow(header);
  host.style.width = '1200px';
  await expect.poll(() => env.innerText.trim()).toBe('Base');
});

it('hides the computer label before the worktree label and keeps both buttons', async () => {
  stageBackend();
  noteThread('thread-1', '');
  const { header, env, branch, prBadge } = await mountHeader(1200, 'Ops');
  const machine = header.querySelector<HTMLElement>('[data-testid="machine-picker-trigger"]')!;
  const name = machine.innerText.trim();
  expect(name).not.toBe('');
  const spare = prBadge.getBoundingClientRect().left - env.getBoundingClientRect().right;
  host.style.width = `${header.clientWidth - spare - machine.offsetWidth / 2}px`;
  await expect.poll(() => machine.innerText.trim()).toBe('');
  expect(machine.title).toContain(name);
  expect(machine.offsetWidth).toBeGreaterThanOrEqual(20);
  expect(env.innerText.trim()).toBe('Base');
  host.style.width = '560px';
  await expect.poll(() => env.innerText.trim()).toBe('');
  expect(env.offsetWidth).toBeGreaterThanOrEqual(20);
  expect(branch.textContent?.trim()).toBe('feature/header');
  expectNothingPastTheHeader(header);
  host.style.width = '1200px';
  await expect.poll(() => machine.innerText.trim()).toBe(name);
});

it('keeps an open branch picker anchored to the visible control across a resize', async () => {
  setBindingMock('GitListBranches', async () => []);
  setBindingMock('GitMaybeFetchRemotes', async () => false);
  setBindingMock('GitListTags', async () => []);
  const { branch, env } = await mountHeader(1200, 'Ops');
  branch.click();
  const menu = () => document.querySelector<HTMLElement>('[role="menu"][aria-label="Branches"]');
  const anchored = (trigger: HTMLElement) => {
    const button = trigger.getBoundingClientRect();
    const box = menu()?.getBoundingClientRect();
    return button.width > 0 && box && box.top >= button.bottom && box.top < button.bottom + 16
      && box.left < button.right && box.right > button.left;
  };
  await expect.poll(() => anchored(branch)).toBe(true);
  host.style.width = '560px';
  await expect.poll(() => env.innerText.trim()).toBe('');
  await expect.poll(() => anchored(branch)).toBe(true);
});

it('keeps the branch name editor focused and usable when a pane narrows', async () => {
  addProject(LONG_PROJECT);
  const { header, pane, crumb, title, branch, env } = await mountHeader(1300);
  enterCreateBranchMode(pane.thread!, 'new-branch');
  await tick();
  const input = header.querySelector<HTMLInputElement>('[data-testid="worktree-branch-name-input"]')!;
  input.focus();
  host.style.width = '560px';
  await expect.poll(() => env.innerText.trim()).toBe('');
  const row = title.getBoundingClientRect();
  for (const control of [crumb, branch, env]) {
    const box = control.getBoundingClientRect();
    expect(box.top).toBeLessThan(row.bottom);
    expect(box.bottom).toBeGreaterThan(row.top);
  }
  expect(input.getBoundingClientRect().top).toBeGreaterThanOrEqual(row.bottom);
  expect(header.querySelectorAll('[data-testid="worktree-branch-name-input"]')).toHaveLength(1);
  expect(document.activeElement).toBe(input);
  expect(input.clientWidth).toBeGreaterThan(80);
  expect(crumb.querySelector('span')!.clientWidth).toBeGreaterThan(0);
  expectNothingPastTheHeader(header);
});

it('uses spare space for the branch and preserves both ends when even the short title cannot make it fit', async () => {
  const { header, pane, branch, env } = await mountHeader(1400, 'Ops');
  const checkout = (branch: string) => __seedGitStatusForTest('/tmp/workspace', { ...pane.gitStatus.status!, branch });
  const long = 'feature/a-very-long-branch-that-would-take-up-the-whole-header';
  checkout(long);
  await expect.poll(() => branch.offsetWidth).toBeGreaterThan(300);
  host.style.width = '720px';
  await expect.poll(() => env.innerText.trim()).toBe('');
  expect(branch.title).toContain(long);
  const head = branch.querySelector<HTMLElement>('[data-branch-head]')!;
  expect(head.scrollWidth).toBeGreaterThan(head.clientWidth);
  expect(head.clientWidth).toBeGreaterThan(20);
  expect(head.nextElementSibling!.clientWidth).toBeGreaterThan(20);
  expectNothingPastTheHeader(header);
  checkout('main');
  await expect.poll(() => env.innerText.trim()).toBe('Base');
  expect(branch.textContent?.trim()).toBe('main');
  expectOneRow(header);
});

it('only suppresses a linked worktree label while it repeats the live branch', async () => {
  const { pane, env } = await mountHeader(1400, 'Ops');
  const status = pane.gitStatus.status!;
  __seedGitStatusForTest('/tmp/feature-header', status);
  await pane.switchThread(makeThread({ id: 'thread-2', title: 'Ops', projectPath: '/tmp/base', workspacePath: '/tmp/feature-header', branch: 'feature/header' }));
  await expect.poll(() => env.title).toContain('feature-header');
  expect(env.innerText.trim()).toBe('');
  const checkout = (branch: string) => __seedGitStatusForTest('/tmp/feature-header', { ...status, branch });
  checkout('other');
  await expect.poll(() => env.innerText.trim()).toBe('feature-header');
  checkout('feature-header');
  await expect.poll(() => env.innerText.trim()).toBe('');
});

it('steps down and back up while scrolled wholly left of the window', async () => {
  host.style.position = 'fixed';
  host.style.left = '0px';
  host.style.top = '0px';
  const { header } = await mountHeader(1200);
  const identity = header.querySelector<HTMLElement>('.chat-identity')!;
  // The title group is display: contents: it lays out no box of its own.
  expect([...identity.children].some(child => child.getClientRects().length === 0)).toBe(true);
  const frames = async () => {
    for (let i = 0; i < 4; i += 1) await new Promise(requestAnimationFrame);
  };
  host.style.width = `${NARROWEST_PANE_PX}px`;
  await frames();
  const narrower = identity.dataset.density;
  host.style.width = '1200px';
  await frames();
  const wider = identity.dataset.density;
  expect(narrower, 'the two widths fit different rungs').not.toBe(wider);

  // A pane scrolled off the left of the pane strip, resized there.
  host.style.left = '-2400px';
  await frames();
  expect(header.getBoundingClientRect().right).toBeLessThan(0);
  host.style.width = `${NARROWEST_PANE_PX}px`;
  await frames();
  expect(header.getBoundingClientRect().right).toBeLessThan(0);
  expect(identity.dataset.density).toBe(narrower);
  host.style.width = '1200px';
  await frames();
  expect(header.getBoundingClientRect().right).toBeLessThan(0);
  expect(identity.dataset.density).toBe(wider);
});
