import { noteThread } from '../../transport/entityIndex';
import { afterEach, beforeEach, expect, it } from 'vitest';
import { mount, unmount, tick } from 'svelte';
import '../../../app.css';
import ChatHeader from './ChatHeader.svelte';
import ComposerWorkspaceStrip from '../composer/ComposerWorkspaceStrip.svelte';
import { buildPane, makeThread } from '../../../test/helpers/chat';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { idleWorkspaceActivity } from '../../../test/helpers/workspaceLock';
import { stageBackend } from '../../../test/helpers/backends';
import { setCompactLayoutForTest, showCompactThread, showCompactList } from '../../stores/layoutMode.svelte';
import { startAmbientPhase } from '../../utils/ambientPhase';
import { AMBIENT_SLOT_MS } from '../../utils/ambientTicker';

let host: HTMLDivElement;
const mounted: ReturnType<typeof mount>[] = [];
beforeEach(() => {
  setCompactLayoutForTest(true);
  host = document.createElement('div');
  document.body.append(host);
  setBindingMock('GetWorkspaceActivity', async () => idleWorkspaceActivity());
  setBindingMock('GitListBranches', async () => []);
  setBindingMock('SubscribeWorkspaceGitStatus', async () => ({ subscriptionId: 'git' }));
  setBindingMock('UnsubscribeWorkspaceGitStatus', async () => {});
  setBindingMock('GetThreadBrowserCompanionState', async () => null);
});
afterEach(async () => {
  for (const app of mounted.splice(0)) await unmount(app);
  host.remove();
  setCompactLayoutForTest(false);
});

const LONG_TITLE = 'Prepare Remote Access Deployment and Validate Every Connected Device IncludingVeryLongUnbrokenNames';

it.each([320, 360, 412])('keeps the title on one swipeable line beside the badge and menu at %ipx', async (width) => {
  host.style.width = `${width}px`;
  const pane = await buildPane(makeThread({ title: LONG_TITLE }));
  mounted.push(mount(ChatHeader, { target: host, props: { pane } }));
  await tick();
  const titleEl = host.querySelector('[data-testid="chat-header-title"]') as HTMLElement;
  const scroller = host.querySelector('[data-testid="chat-header-title-scroller"]') as HTMLElement;
  const badge = host.querySelector('[data-testid="review-toggle"]') as HTMLElement;
  const more = host.querySelector('[data-testid="chat-header-more"]') as HTMLElement;
  const rect = host.getBoundingClientRect();
  // The whole title is in the DOM on one line, no ellipsis: the scroller
  // has text past its edge, fades that edge, and swipes to it.
  expect(scroller.innerText).toBe(LONG_TITLE);
  // One line: the row is its compact tap height (32px), and a wrapped
  // second line would push it past 40.
  expect(titleEl.getBoundingClientRect().height).toBeLessThan(40);
  expect(scroller.scrollWidth).toBeGreaterThan(scroller.clientWidth + 1);
  expect(scroller.style.getPropertyValue('--fade-right')).toBe('2em');
  expect(scroller.style.getPropertyValue('--fade-left')).toBe('0px');
  scroller.scrollLeft = scroller.scrollWidth;
  scroller.dispatchEvent(new Event('scroll'));
  expect(scroller.style.getPropertyValue('--fade-left')).toBe('2em');
  expect(scroller.style.getPropertyValue('--fade-right')).toBe('0px');
  // Badge and menu share the title's row and stay inside the viewport.
  const titleBox = titleEl.getBoundingClientRect();
  expect(badge.getBoundingClientRect().top).toBeLessThan(titleBox.bottom);
  expect(more.getBoundingClientRect().top).toBeLessThan(titleBox.bottom);
  for (const button of host.querySelectorAll('button')) {
    expect(button.getBoundingClientRect().right).toBeLessThanOrEqual(rect.right + 1);
  }
});

it.each([320, 360, 412])('truncates a worktree name before the branch at %ipx', async (width) => {
  host.style.width = `${width}px`;
  const pane = await buildPane(makeThread({
    title: LONG_TITLE,
    branch: 'feature/remote-access',
    workspacePath: '/tmp/proj/.worktrees/a-worktree-with-a-very-long-descriptive-name',
    projectPath: '/tmp/proj',
  }));
  mounted.push(mount(ChatHeader, { target: host, props: { pane } }));
  await tick();
  const facts = host.querySelector('[data-testid="chat-header-facts"]') as HTMLElement;
  const branch = host.querySelector('[data-testid="chat-header-branch"]') as HTMLElement;
  const worktree = host.querySelector('[data-testid="chat-header-worktree"]') as HTMLElement;
  const label = host.querySelector('[data-testid="chat-header-worktree-label"]') as HTMLElement;
  expect(facts.scrollWidth).toBeLessThanOrEqual(facts.clientWidth + 1);
  // The short branch is whole; the long worktree name is what ellipsized,
  // and the icon in front of it keeps its box.
  const branchText = branch.querySelector('.truncate') as HTMLElement;
  expect(branchText.scrollWidth).toBeLessThanOrEqual(branchText.clientWidth + 1);
  expect(label.scrollWidth).toBeGreaterThan(label.clientWidth + 1);
  expect(label.getBoundingClientRect().left).toBeGreaterThanOrEqual(worktree.getBoundingClientRect().left + 12);
  expect(worktree.getBoundingClientRect().right).toBeLessThanOrEqual(host.getBoundingClientRect().right + 1);
});

it.each([320, 360, 412])('keeps the facts line on its own row with the worktree icon pinned at %ipx', async (width) => {
  host.style.width = `${width}px`;
  stageBackend();
  noteThread('thread-1', '');
  const pane = await buildPane(makeThread({ title: LONG_TITLE, branch: 'feature/remote-access-with-a-very-long-branch-name' }));
  mounted.push(mount(ChatHeader, { target: host, props: { pane } }));
  await tick();
  const titleEl = host.querySelector('[data-testid="chat-header-title"]') as HTMLElement;
  const facts = host.querySelector('[data-testid="chat-header-facts"]') as HTMLElement;
  const machine = host.querySelector('[data-testid="chat-header-machine"]') as HTMLElement;
  const branch = host.querySelector('[data-testid="chat-header-branch"]') as HTMLElement;
  const worktree = host.querySelector('[data-testid="chat-header-worktree"]') as HTMLElement;
  const factsBox = facts.getBoundingClientRect();
  // A full-width row under the title row.
  expect(factsBox.top).toBeGreaterThanOrEqual(titleEl.getBoundingClientRect().bottom);
  expect(factsBox.height).toBeLessThan(40);
  // Nothing scrolls: the branch ellipsizes instead, and the icon keeps its
  // full box at the end of the line.
  expect(facts.scrollWidth).toBeLessThanOrEqual(facts.clientWidth + 1);
  const branchText = branch.querySelector('.truncate') as HTMLElement;
  expect(branchText.scrollWidth).toBeGreaterThan(branchText.clientWidth + 1);
  expect(machine.getBoundingClientRect().right).toBeLessThanOrEqual(branch.getBoundingClientRect().left + 1);
  const worktreeBox = worktree.getBoundingClientRect();
  expect(worktreeBox.left).toBeGreaterThanOrEqual(branch.getBoundingClientRect().right - 1);
  expect(worktreeBox.width).toBeGreaterThanOrEqual(20);
  expect(worktreeBox.right).toBeLessThanOrEqual(host.getBoundingClientRect().right + 1);
  expect(host.scrollWidth).toBeLessThanOrEqual(width + 1);
});

it('isolates inactive screen painting without zeroing its layout, through repeated screen changes', async () => {
  host.style.cssText = 'position:relative;width:360px;height:700px';
  host.innerHTML = '<aside class="compact-screen compact-screen-list"><div style="visibility:visible;transform:translateZ(0)">Animated sidebar row<span class="animate-pulse">•</span></div></aside><main class="compact-screen compact-screen-thread"><span class="animate-pulse">Thread content</span></main>';
  const sidebar = host.querySelector('aside')!;
  const thread = host.querySelector('main')!;
  const sidebarPulse = sidebar.querySelector('.animate-pulse')!;
  const threadPulse = thread.querySelector('.animate-pulse')!;
  const initialHeight = sidebar.getBoundingClientRect().height;
  for (let lap = 0; lap < 3; lap++) {
    showCompactThread();
    await tick();
    expect(getComputedStyle(sidebar).opacity).toBe('0');
    expect(getComputedStyle(thread).opacity).toBe('1');
    expect(sidebar.getBoundingClientRect().height).toBe(initialHeight);
    expect(sidebarPulse.getAnimations()).toEqual([]);
    expect(threadPulse.getAnimations()).toHaveLength(1);
    showCompactList();
    await tick();
    expect(getComputedStyle(sidebar).opacity).toBe('1');
    expect(getComputedStyle(thread).opacity).toBe('0');
    expect(sidebarPulse.getAnimations()).toHaveLength(1);
    expect(threadPulse.getAnimations()).toEqual([]);
  }
});

it('restarts a hidden screen\'s indicators on the wall-clock beat when it shows again', async () => {
  const stopPhase = startAmbientPhase();
  try {
    host.style.cssText = 'position:relative;width:360px;height:700px';
    // Small and on screen: Chromium defers animation events off screen.
    // The sprite strip carries its animation inline, as WorkingSprite does.
    host.innerHTML = '<aside class="compact-screen compact-screen-list"><svg class="stepped-spin" width="2" height="2"></svg>'
      + '<span class="working-sprite-strip" style="animation:working-sprite-run 1000ms steps(10) infinite"></span></aside>'
      + '<main class="compact-screen compact-screen-thread"></main>';
    const spinner = host.querySelector('aside .stepped-spin')!;
    const sprite = host.querySelector('aside .working-sprite-strip')!;
    // An aligned animation's local time is wall-clock time modulo its period.
    const phaseDistance = (): number => {
      const time = spinner.getAnimations()[0]?.currentTime;
      if (typeof time !== 'number') return Infinity;
      const apart = Math.abs((time % 1500) - (Date.now() % 1500));
      return Math.min(apart, 1500 - apart);
    };
    // Alignment runs in the frame `animationstart` is delivered in.
    const onBeat = async (): Promise<number> => {
      const deadline = Date.now() + 2000;
      while (phaseDistance() >= AMBIENT_SLOT_MS && Date.now() < deadline) {
        await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
      }
      return phaseDistance();
    };
    showCompactList();
    await tick();
    expect(sprite.getAnimations()).toHaveLength(1);
    expect(await onBeat(), 'shown spinner is off the wall-clock beat').toBeLessThan(AMBIENT_SLOT_MS);
    showCompactThread();
    await tick();
    expect(spinner.getAnimations()).toEqual([]);
    expect(sprite.getAnimations()).toEqual([]);
    // Hidden long enough that an animation held through it would be
    // plainly off the beat when it shows again.
    await new Promise((resolve) => setTimeout(resolve, 320));
    showCompactList();
    await tick();
    expect(sprite.getAnimations()).toHaveLength(1);
    expect(await onBeat(), 'revealed spinner is off the wall-clock beat').toBeLessThan(AMBIENT_SLOT_MS);
  } finally {
    stopPhase();
  }
});

it('restores the desktop header and single-row footer when leaving compact mode', async () => {
  host.style.width = '1100px';
  const pane = await buildPane(makeThread({ title: 'Desktop thread', branch: 'main' }));
  mounted.push(mount(ChatHeader, { target: host, props: { pane } }));
  mounted.push(mount(ComposerWorkspaceStrip, { target: host, props: { pane, readonly: true, usageLabel: '2.5M' } }));
  await tick();
  expect(host.querySelector('[data-testid="composer-workspace-strip"]')).toBeNull();
  setCompactLayoutForTest(false);
  await tick();
  expect(host.querySelector('[data-testid="chat-header-facts"]')).toBeNull();
  expect(host.querySelector('[data-testid="chat-header-title-scroller"]')).toBeNull();
  const crumb = host.querySelector('[data-testid="chat-header-project"]')!;
  const title = host.querySelector('[data-testid="chat-header-title"]')!;
  expect(crumb.getBoundingClientRect().right).toBeLessThanOrEqual(title.getBoundingClientRect().left + 1);
  const strip = host.querySelector('[data-testid="composer-workspace-strip"]')!;
  const branch = strip.querySelector('[data-testid="branch-picker-trigger"]')!;
  const env = strip.querySelector('[data-testid="env-picker-trigger"]')!;
  const usage = strip.querySelector('[data-testid="workspace-strip-usage"]')!;
  expect(env.getBoundingClientRect().top).toBe(branch.getBoundingClientRect().top);
  expect(usage.getBoundingClientRect().top).toBe(branch.getBoundingClientRect().top);
  expect(host.querySelector('[data-testid="compact-back"]')).toBeNull();
  expect(host.scrollWidth).toBeLessThanOrEqual(1101);
});
