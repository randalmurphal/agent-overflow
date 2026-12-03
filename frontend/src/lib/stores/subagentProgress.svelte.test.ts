import type { Item } from '../types/models';
import { beforeEach, describe, expect, it } from 'vitest';
import {
  activeSubagentReadCountForTest,
  applySubagentProgress,
  beginSubagentSnapshotRead,
  clearSubagentProgressForThread,
  liveCodexAgent,
  liveSubagentProgress,
  resetForTest,
} from './subagentProgress.svelte';

describe('subagentProgress', () => {
  beforeEach(resetForTest);

  it('is empty for every launch until a tick lands', () => {
    expect(liveSubagentProgress('t1', 'toolu_1')).toBeUndefined();
    expect(liveSubagentProgress(null, 'toolu_1')).toBeUndefined();
    expect(liveSubagentProgress('t1', '')).toBeUndefined();
  });

  it('stores the latest tick per (thread, launch) and keys threads apart', () => {
    applySubagentProgress({
      threadId: 't1', itemId: 'toolu_1', updatedAt: 10,
      progress: { toolUses: 1, totalTokens: 100, durationMs: 500, activity: 'Reading main.go' },
    });
    applySubagentProgress({
      threadId: 't1', itemId: 'toolu_1', updatedAt: 20,
      progress: { toolUses: 2, totalTokens: 250, durationMs: 900, activity: 'Running tests' },
    });
    expect(liveSubagentProgress('t1', 'toolu_1')).toEqual({
      toolUses: 2, totalTokens: 250, durationMs: 900, activity: 'Running tests', updatedAt: 20,
    });
    expect(liveSubagentProgress('t2', 'toolu_1')).toBeUndefined();
  });

  it('ignores malformed frames', () => {
    applySubagentProgress(undefined);
    applySubagentProgress({ threadId: '', itemId: 'x', updatedAt: 0, progress: {} });
    applySubagentProgress({ threadId: 't1', itemId: '', updatedAt: 0, progress: {} });
    expect(liveSubagentProgress('t1', 'x')).toBeUndefined();
  });

  it('drops every launch of a thread on clear and leaves other threads alone', () => {
    applySubagentProgress({ threadId: 't1', itemId: 'a', updatedAt: 1, progress: { toolUses: 1 } });
    applySubagentProgress({ threadId: 't1', itemId: 'b', updatedAt: 1, progress: { toolUses: 1 } });
    applySubagentProgress({ threadId: 't2', itemId: 'a', updatedAt: 1, progress: { toolUses: 1 } });
    clearSubagentProgressForThread('t1');
    expect(liveSubagentProgress('t1', 'a')).toBeUndefined();
    expect(liveSubagentProgress('t1', 'b')).toBeUndefined();
    expect(liveSubagentProgress('t2', 'a')).toBeDefined();
    // A tick after the clear registers the thread again.
    applySubagentProgress({ threadId: 't1', itemId: 'a', updatedAt: 2, progress: { toolUses: 5 } });
    expect(liveSubagentProgress('t1', 'a')?.toolUses).toBe(5);
  });
});

describe('live progress hydration', () => {
  beforeEach(resetForTest);
  const tick = (itemId: string, toolUses: number, threadId = 't1') =>
    ({ threadId, itemId, updatedAt: toolUses, progress: { toolUses } });

  it('installs the snapshot and drops the launches it omits when no tick landed since the read', () => {
    applySubagentProgress(tick('settled', 4));
    const read = beginSubagentSnapshotRead('t1');
    read.hydrateProgress([tick('live', 3)]);
    read.release();
    expect(liveSubagentProgress('t1', 'live')).toEqual({ toolUses: 3, updatedAt: 3 });
    expect(liveSubagentProgress('t1', 'settled')).toBeUndefined();
    expect(activeSubagentReadCountForTest()).toBe(0);
  });

  it('keeps the ticks that landed after the read and fills only what this client lacks', () => {
    const read = beginSubagentSnapshotRead('t1');
    applySubagentProgress(tick('a', 9));
    applySubagentProgress(tick('newer', 2));
    read.hydrateProgress([tick('a', 1), tick('b', 5)]);
    read.release();
    expect(liveSubagentProgress('t1', 'a')?.toolUses).toBe(9);
    expect(liveSubagentProgress('t1', 'b')?.toolUses).toBe(5);
    expect(liveSubagentProgress('t1', 'newer')?.toolUses).toBe(2);
  });

  it('refuses a snapshot read before the thread was cleared and releases cleanly', () => {
    const staleRead = beginSubagentSnapshotRead('t1');
    clearSubagentProgressForThread('t1');
    staleRead.hydrateProgress([tick('a', 1)]);
    staleRead.release();
    expect(liveSubagentProgress('t1', 'a')).toBeUndefined();

    const freshRead = beginSubagentSnapshotRead('t1');
    freshRead.hydrateProgress([tick('a', 1)]);
    freshRead.release();
    expect(liveSubagentProgress('t1', 'a')?.toolUses).toBe(1);
    expect(activeSubagentReadCountForTest()).toBe(0);
  });

  it('keys reads per thread and ignores another thread\'s entries', () => {
    const read = beginSubagentSnapshotRead('t1');
    applySubagentProgress(tick('x', 1, 't2'));
    read.hydrateProgress([tick('a', 1), tick('b', 1, 't2')]);
    read.release();
    expect(liveSubagentProgress('t1', 'a')?.toolUses).toBe(1);
    expect(liveSubagentProgress('t2', 'b')).toBeUndefined();
    expect(liveSubagentProgress('t2', 'x')?.toolUses).toBe(1);
  });
});

describe('Codex runtime hydration', () => {
  beforeEach(resetForTest);
  const agent = (threadId = 't1'): Item => ({
    rev: 0,
    threadId, id: 'spawn', kind: 'tool_call', toolName: 'collab_agent', role: 'assistant',
    turnIndex: 0, itemIndex: 0, status: 'completed', summary: 'Worker', createdAt: 1, updatedAt: 2,
  });

  it('hydrates runtime without erasing progress or decorating history', () => {
    const launch = agent();
    applySubagentProgress({ threadId: 't1', itemId: 'spawn', updatedAt: 5, progress: { totalTokens: 42 } });
    const read = beginSubagentSnapshotRead('t1');
    read.hydrateCodexAgents([launch]);
    read.release();
    expect(liveSubagentProgress('t1', 'spawn')?.totalTokens).toBe(42);
    expect(liveCodexAgent('t1', 'spawn')).toEqual(launch);
    expect(launch.meta).toBeUndefined();
  });

  it('rejects snapshots overtaken by a runtime event, sibling hydration, or teardown', () => {
    const read1 = beginSubagentSnapshotRead('t1');
    applySubagentProgress({ threadId: 't1', itemId: 'spawn', updatedAt: 5, progress: {}, codexAgent: agent() });
    read1.hydrateCodexAgents([]);
    read1.release();
    expect(liveCodexAgent('t1', 'spawn')).toBeDefined();

    const readBeforeClear = beginSubagentSnapshotRead('t1');
    clearSubagentProgressForThread('t1');
    readBeforeClear.hydrateCodexAgents([agent()]);
    readBeforeClear.release();
    expect(liveCodexAgent('t1', 'spawn')).toBeUndefined();
  });

  it('isolates reads across threads and clears one thread\'s runtime', () => {
    const read1 = beginSubagentSnapshotRead('t1');
    const read2 = beginSubagentSnapshotRead('t2');
    read2.hydrateCodexAgents([agent('t2')]);
    read2.release();
    read1.hydrateCodexAgents([agent()]);
    read1.release();
    expect(liveCodexAgent('t1', 'spawn')).toBeDefined();
    clearSubagentProgressForThread('t1');
    expect(liveCodexAgent('t1', 'spawn')).toBeUndefined();
    expect(liveCodexAgent('t2', 'spawn')).toBeDefined();
  });

  it('never loses clear evidence for an in-flight read even after 600 live sibling ticks and clears', () => {
    const readA = beginSubagentSnapshotRead('thread-a');
    const readColdB = beginSubagentSnapshotRead('cold-b');

    clearSubagentProgressForThread('thread-a');

    // Every sibling gets live ticks AND is cleared (exceeding any fixed
    // tombstone cap); thread-a's in-flight read must stay invalidated and
    // cold-b's concurrent read must still commit.
    for (let i = 0; i < 600; i += 1) {
      const sibling = `sibling-${i}`;
      applySubagentProgress({
        threadId: sibling,
        itemId: 'w',
        updatedAt: 1,
        progress: { toolUses: 1 },
        codexAgent: agent(sibling),
      });
      clearSubagentProgressForThread(sibling);
    }

    readA.hydrateCodexAgents([agent('thread-a')]);
    readA.hydrateProgress([{ threadId: 'thread-a', itemId: 'spawn', updatedAt: 99, progress: { toolUses: 99 } }]);
    readA.release();

    expect(liveCodexAgent('thread-a', 'spawn')).toBeUndefined();
    expect(liveSubagentProgress('thread-a', 'spawn')).toBeUndefined();

    readColdB.hydrateCodexAgents([agent('cold-b')]);
    readColdB.hydrateProgress([{ threadId: 'cold-b', itemId: 'b', updatedAt: 2, progress: { toolUses: 3 } }]);
    readColdB.release();

    expect(liveCodexAgent('cold-b', 'spawn')?.threadId).toBe('cold-b');
    expect(liveSubagentProgress('cold-b', 'b')?.toolUses).toBe(3);
    expect(activeSubagentReadCountForTest()).toBe(0);
  });
});
