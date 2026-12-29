// A hidden page runs no animation frame, so the streaming reveal must not
// wait for one: every timeline, root pane and scoped agent surface alike,
// presents its received text and settles the rows that text completes. The
// fake smoothing clock never ticks here, which is what a hidden page's
// `requestAnimationFrame` does.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createAgentScopeView, type AgentScopeView } from './agentScopeView.svelte';
import { createThreadPane, __setSmoothingClockForTest, type ThreadPane } from './thread.svelte';
import { installPaneMocks, installTimelineScopeCapability, makeItem, makeThread } from '../../test/helpers/chat';
import { FakeSmoothingClock } from '../../test/helpers/smoothingClock';
import {
  applyItemStreamEvent,
  flushItemEventQueue,
  registerCatchupSnapGate,
  snapAllTimelinesToReceived,
} from './eventsItemStream';
import { registerPaneForTest, resetPaneRegistry } from './panes.svelte';
import { THINKING_TAIL_RUNES, trimToTailRunes } from './threadPaneShared';
import type { Item, ItemKind } from '../types/models';

const threadId = 'hidden-reveal-thread';
const agent = makeItem({ id: 'agent', threadId, kind: 'tool_call', toolName: 'Agent', status: 'running', itemIndex: 0 });
const views: AgentScopeView[] = [];
let clock: FakeSmoothingClock;

function setVisibility(value: DocumentVisibilityState | null): void {
  if (value === null) {
    delete (document as unknown as Record<string, unknown>).visibilityState;
    return;
  }
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => value });
}

async function setup(): Promise<{ pane: ThreadPane; view: AgentScopeView }> {
  installPaneMocks([agent]);
  const pane = createThreadPane({ paneId: 'main' });
  registerPaneForTest('main', pane);
  await pane.switchThread(makeThread({ id: threadId }));
  const view = createAgentScopeView(pane, agent.id, { viewKey: 'agent', openAgentPane: vi.fn() });
  views.push(view);
  view.start();
  await vi.waitFor(() => expect(view.pane.loading).toBe(false));
  return { pane, view };
}

function words(prefix: string, count: number): string[] {
  return Array.from({ length: count }, (_, i) => `${prefix}${i} `);
}

function open(id: string, kind: ItemKind, itemIndex: number, parentId?: string): void {
  const item: Item = makeItem({ id, threadId, kind, status: 'streaming', summary: '', itemIndex, parentId, updatedAt: 1 });
  applyItemStreamEvent({ action: 'upsert', threadId, item });
}

function stream(id: string, kind: ItemKind, chunks: string[], parentId?: string): void {
  for (const delta of chunks) {
    applyItemStreamEvent({ action: 'delta', threadId, itemId: id, parentId, kind, delta, updatedAt: 2 });
  }
}

function complete(id: string, kind: ItemKind, parentId?: string): void {
  applyItemStreamEvent({ action: 'patch', threadId, itemId: id, parentId, kind, patch: { rev: 3, status: 'completed', updatedAt: 3 } });
}

beforeEach(() => {
  installTimelineScopeCapability();
  clock = new FakeSmoothingClock();
  __setSmoothingClockForTest(clock);
});

afterEach(() => {
  for (const view of views.splice(0)) view.dispose();
  __setSmoothingClockForTest(undefined);
  setVisibility(null);
  resetPaneRegistry();
});

describe('streaming reveal while the page is hidden', () => {
  it('settles rows that stream and complete, trimming reasoning to its tail', async () => {
    const { pane, view } = await setup();
    setVisibility('hidden');
    const thinking = words('reason', 120);
    const answer = words('answer', 40);
    const childThinking = words('child', 120);

    // The answer streams behind the open thinking row, so its smoother is
    // paused behind the reveal frontier.
    open('think', 'thinking', 1);
    open('answer', 'assistant_text', 2);
    open('child-think', 'thinking', 1, agent.id);
    flushItemEventQueue();
    stream('think', 'thinking', thinking.slice(0, 60));
    stream('answer', 'assistant_text', answer.slice(0, 20));
    stream('child-think', 'thinking', childThinking.slice(0, 60), agent.id);
    flushItemEventQueue();
    stream('think', 'thinking', thinking.slice(60));
    complete('think', 'thinking');
    stream('answer', 'assistant_text', answer.slice(20));
    stream('child-think', 'thinking', childThinking.slice(60), agent.id);
    complete('child-think', 'thinking', agent.id);
    flushItemEventQueue();
    complete('answer', 'assistant_text');
    flushItemEventQueue();

    expect(pane.__itemSmootherCountForTest()).toBe(0);
    expect(view.pane.__itemSmootherCountForTest()).toBe(0);
    expect(clock.pendingCount()).toBe(0);
    const fullThinking = thinking.join('');
    expect(fullThinking.length).toBeGreaterThan(THINKING_TAIL_RUNES);
    expect(pane.getItemById('think')?.summary).toBe(trimToTailRunes(fullThinking, THINKING_TAIL_RUNES));
    expect(view.pane.getItemById('child-think')?.summary)
      .toBe(trimToTailRunes(childThinking.join(''), THINKING_TAIL_RUNES));
    expect(pane.getItemById('answer')?.summary).toBe(answer.join(''));
    expect(pane.revealBoundary).toBeNull();
  });

  it('leaves a visible page reveal to its frames', async () => {
    const { pane, view } = await setup();
    open('answer', 'assistant_text', 1);
    open('child', 'assistant_text', 1, agent.id);
    flushItemEventQueue();
    stream('answer', 'assistant_text', words('answer', 20));
    stream('child', 'assistant_text', words('child', 20), agent.id);
    complete('answer', 'assistant_text');
    complete('child', 'assistant_text', agent.id);
    flushItemEventQueue();

    expect(pane.__itemSmootherCountForTest()).toBe(1);
    expect(view.pane.__itemSmootherCountForTest()).toBe(1);
    expect(pane.getItemById('answer')?.summary).toBe('');
  });
});

describe('snapAllTimelinesToReceived', () => {
  it('settles mid-reveal rows in root panes and scoped agent surfaces', async () => {
    const { pane, view } = await setup();
    const answer = words('answer', 40);
    const child = words('child', 40);
    open('answer', 'assistant_text', 1);
    open('child', 'assistant_text', 1, agent.id);
    flushItemEventQueue();
    stream('answer', 'assistant_text', answer);
    stream('child', 'assistant_text', child, agent.id);
    complete('answer', 'assistant_text');
    complete('child', 'assistant_text', agent.id);
    flushItemEventQueue();
    for (let frame = 0; frame < 4; frame++) clock.tickFrame(16);
    const partial = pane.getItemById('answer')?.summary ?? '';
    expect(partial.length).toBeGreaterThan(0);
    expect(partial.length).toBeLessThan(answer.join('').length);
    expect(view.pane.__itemSmootherCountForTest()).toBe(1);

    snapAllTimelinesToReceived();

    expect(pane.__itemSmootherCountForTest()).toBe(0);
    expect(view.pane.__itemSmootherCountForTest()).toBe(0);
    expect(clock.pendingCount()).toBe(0);
    expect(pane.getItemById('answer')?.summary).toBe(answer.join(''));
    expect(view.pane.getItemById('child')?.summary).toBe(child.join(''));
  });

  it('snaps flushed events while a catch-up epoch is open even when visible, and skips when none is open', async () => {
    const { pane, view } = await setup();
    let catchingUp = true;
    const unregister = registerCatchupSnapGate({
      hasOpen: () => catchingUp,
      matches: () => catchingUp,
    });
    try {
      const backlog = words('backlog', 25);
      open('answer', 'assistant_text', 1);
      open('child', 'assistant_text', 1, agent.id);
      flushItemEventQueue();
      stream('answer', 'assistant_text', backlog);
      stream('child', 'assistant_text', backlog, agent.id);
      complete('answer', 'assistant_text');
      complete('child', 'assistant_text', agent.id);
      flushItemEventQueue();

      expect(pane.__itemSmootherCountForTest()).toBe(0);
      expect(view.pane.__itemSmootherCountForTest()).toBe(0);
      expect(pane.getItemById('answer')?.summary).toBe(backlog.join(''));

      // Once the epoch closes, live streaming resumes normal frame-driven reveal.
      catchingUp = false;
      open('live', 'assistant_text', 2);
      flushItemEventQueue();
      stream('live', 'assistant_text', words('live', 20));
      complete('live', 'assistant_text');
      flushItemEventQueue();
      expect(pane.__itemSmootherCountForTest()).toBe(1);
      expect(pane.getItemById('live')?.summary).toBe('');
    } finally {
      unregister();
    }
  });
});
