import { makeThread as makeBaseThread } from '../../test/helpers/chat';
import { resetRegistry } from '../../test/resetRegistry';
import { describe, expect, it } from 'vitest';
import type { Thread } from '../types/models';
import {
  activeAutoCompactPercent,
  clearLiveUsageSnapshot,
  forgetLiveUsageSnapshot,
  liveUsageSnapshotRevision,
  normalizeContextWindowForThread,
  recordLiveUsageSnapshot,
  seedContextWindow,
} from './threadContextWindow';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    ...overrides,
  });
}

describe('threadContextWindow', () => {
  it('returns null when a thread has no usage and no declared context window', () => {
    expect(seedContextWindow(makeFixtureThread())).toBeNull();
    expect(seedContextWindow(null)).toBeNull();
  });

  it('seeds an empty context snapshot from the thread context window', () => {
    expect(seedContextWindow(makeFixtureThread({ contextWindow: 200000 }))).toEqual({
      usedTokens: 0,
      maxTokens: 200000,
      usedPercentage: 0,
      autoCompactPercent: 90,
      autoCompactTokenLimit: 180000,
    });
  });

  it('parses persisted token usage and trusts the wire percentage', () => {
    // Go side computes UsedPercentage with a provider-aware formula
    // (Codex subtracts a 12000-token baseline; Claude uses the plain
    // ratio). Frontend must trust the wire value rather than recomputing.
    const thread = makeFixtureThread({
      contextWindow: 272000,
      autoCompactStandardPercent: 80,
      autoCompactExtendedPercent: 88,
      lastTokenUsage: JSON.stringify({
        usedTokens: 136000,
        maxTokens: 1050000,
        contextPercent: 12.95,
      }),
    });

    expect(seedContextWindow(thread)).toEqual({
      usedTokens: 136000,
      maxTokens: 1050000,
      usedPercentage: 12.95,
      autoCompactPercent: 88,
      autoCompactTokenLimit: 924000,
    });
  });

  it('falls back to plain ratio when wire percentage is absent', () => {
    // Legacy persisted blobs (or any future event missing the field) are
    // recomputed locally so the meter still renders something sensible.
    const thread = makeFixtureThread({
      contextWindow: 272000,
      lastTokenUsage: JSON.stringify({
        usedTokens: 136000,
        maxTokens: 1050000,
      }),
    });
    const seeded = seedContextWindow(thread);
    expect(seeded?.usedPercentage).toBeCloseTo(12.95238095238095, 9);
  });

  it('drops malformed or incomplete persisted token usage', () => {
    for (const raw of ['{nope', 'null', '[]', '42', '"text"']) {
      expect(seedContextWindow(makeFixtureThread({ lastTokenUsage: raw }))).toBeNull();
    }
    expect(seedContextWindow(makeFixtureThread({
      lastTokenUsage: JSON.stringify({ maxTokens: 200000 }),
    }))).toBeNull();
  });

  it('normalizes live snapshots and trusts the wire percentage', () => {
    const thread = makeFixtureThread({
      contextWindow: 272000,
      autoCompactStandardPercent: 80,
      autoCompactExtendedPercent: 88,
    });

    expect(normalizeContextWindowForThread({
      usedTokens: 136000,
      maxTokens: 1050000,
      usedPercentage: 12.95,
      autoCompactPercent: 88,
      autoCompactTokenLimit: 924000,
    }, thread)).toEqual({
      usedTokens: 136000,
      maxTokens: 1050000,
      usedPercentage: 12.95,
      autoCompactPercent: 88,
      autoCompactTokenLimit: 924000,
    });
  });

  it('propagates the exceeded sentinel through normalize and seed', () => {
    // Codex `total.totalTokens === modelContextWindow` is the
    // ContextWindowExceeded sentinel (set by `fill_to_context_window`);
    // the meter renders it distinctly. The persisted JSON arrives with
    // `exceeded: true` after Go-side classification.
    const thread = makeFixtureThread({
      provider: 'codex',
      contextWindow: 200000,
      lastTokenUsage: JSON.stringify({
        usedTokens: 200000,
        maxTokens: 200000,
        contextPercent: 100,
        exceeded: true,
      }),
    });
    const seeded = seedContextWindow(thread);
    expect(seeded?.exceeded).toBe(true);

    const normalized = normalizeContextWindowForThread({
      usedTokens: 200000,
      maxTokens: 200000,
      usedPercentage: 100,
      exceeded: true,
    }, thread);
    expect(normalized.exceeded).toBe(true);
  });

  it('prefers thread-specific compact overrides by context tier', () => {
    const thread = makeFixtureThread({
      autoCompactStandardPercent: 75,
      autoCompactExtendedPercent: 85,
    });

    expect(activeAutoCompactPercent(thread, 272000)).toBe(75);
    expect(activeAutoCompactPercent(thread, 1050000)).toBe(85);
  });

  it('disables auto-compact thresholds for providers without autoCompact support', () => {
    const agyThread = makeFixtureThread({
      provider: 'agy',
      model: 'gemini-4-neon',
      contextWindow: 1048576,
      autoCompactStandardPercent: 80,
      autoCompactExtendedPercent: 90,
    });

    expect(activeAutoCompactPercent(agyThread, 1048576)).toBe(0);
    expect(seedContextWindow(agyThread)).toEqual({
      usedTokens: 0,
      maxTokens: 1048576,
      usedPercentage: 0,
    });
  });

  it('changes the revision on record/clear and releases entries on forget', () => {
    const thread = makeFixtureThread({ id: 't-rev', contextWindow: 100 });
    const untouched = liveUsageSnapshotRevision('t-rev');
    expect(untouched).toBe(liveUsageSnapshotRevision('t-other'));

    recordLiveUsageSnapshot('t-rev', '{"usedTokens":10,"maxTokens":100,"contextPercent":10}');
    const afterRecord = liveUsageSnapshotRevision('t-rev');
    expect(afterRecord).not.toBe(untouched);
    expect(seedContextWindow(thread)?.usedTokens).toBe(10);

    // Clearing keeps changing the per-thread revision so an in-flight GetThread
    // started before a live reset sees the revision mismatch.
    clearLiveUsageSnapshot('t-rev');
    const afterClear = liveUsageSnapshotRevision('t-rev');
    expect(afterClear).not.toBe(afterRecord);
    expect(seedContextWindow(thread)?.usedTokens).toBe(0);

    // Forgetting on thread removal releases the revision map entry too.
    forgetLiveUsageSnapshot('t-rev');
    expect(liveUsageSnapshotRevision('t-rev')).toBe(untouched);
  });

  it('matches no revision captured before a reset', async () => {
    const before = liveUsageSnapshotRevision('t-rev');
    recordLiveUsageSnapshot('t-other', '{"usedTokens":10,"maxTokens":100,"contextPercent":10}');
    const recorded = liveUsageSnapshotRevision('t-other');
    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    expect(liveUsageSnapshotRevision('t-rev')).not.toBe(before);
    recordLiveUsageSnapshot('t-other', '{"usedTokens":10,"maxTokens":100,"contextPercent":10}');
    expect(liveUsageSnapshotRevision('t-other')).not.toBe(recorded);
  });
});
