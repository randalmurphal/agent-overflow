import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { flushSync } from 'svelte';
import type { SpeechEngine, SpeechOptions, SpeechOutcome } from '../native/speech';
import {
  pauseReadAloud,
  readAloud,
  readAloudAvailable,
  readAloudPhase,
  readAloudVoices,
  restartReadAloud,
  resumeReadAloud,
  toggleReadAloud,
  watchReadAloudVoices,
} from './readAloud.svelte';
import { reloadReadAloudPreferencesForTest, setReadAloudPreference } from './readAloudPreferences.svelte';
import { frontendErrorCaptureStateForTest, resetFrontendErrorCaptureForTest } from '../utils/frontendErrorCapture';
import * as toast from './toast.svelte';
import { fakeSpeechEngine } from '../../test/helpers/speech';

interface FakePlayback {
  pieces: string[];
  from: number;
  options: SpeechOptions;
  onPiece: (index: number) => void;
  stopped: boolean;
  finish: (outcome: SpeechOutcome) => void;
  fail: (err: Error) => void;
}

function fakeEngine(voiceCount = 1) {
  const playbacks: FakePlayback[] = [];
  const engine: SpeechEngine = {
    voices: async () => Array.from({ length: voiceCount }, (_, i) => ({ id: `v${i}`, name: `Voice ${i}`, lang: 'en-US', isDefault: i === 0 })),
    onVoicesChanged: () => () => undefined,
    speak: (pieces, from, options, onPiece) => {
      let finish!: (outcome: SpeechOutcome) => void;
      let fail!: (err: Error) => void;
      const done = new Promise<SpeechOutcome>((resolve, reject) => {
        finish = resolve;
        fail = reject;
      });
      const record: FakePlayback = { pieces, from, options, onPiece, stopped: false, finish, fail };
      playbacks.push(record);
      onPiece(from);
      return {
        done,
        stop: () => {
          record.stopped = true;
          finish('stopped');
        },
      };
    },
  };
  return { engine, playbacks };
}

const REPLY = 'First sentence. Second sentence. Third sentence.';
// A reply of a thread whose computer offers no OpenAI voices.
const THREAD = { thread: 'thread-1' };

async function settle(): Promise<void> {
  for (let i = 0; i < 3; i += 1) await Promise.resolve();
  flushSync();
}

describe('read-aloud', () => {
  let fake: ReturnType<typeof fakeEngine>;
  let stopWatch: () => void;

  beforeEach(async () => {
    localStorage.clear();
    reloadReadAloudPreferencesForTest();
    setReadAloudPreference('enabled', true);
    fake = fakeEngine();
    stopWatch = watchReadAloudVoices(fake.engine);
    await settle();
  });

  afterEach(() => {
    localStorage.clear();
    reloadReadAloudPreferencesForTest();
    vi.restoreAllMocks();
  });

  it('reads a reply sentence by sentence with this device’s preferences', () => {
    setReadAloudPreference('voiceId', 'v0');
    setReadAloudPreference('rate', 1.5);
    setReadAloudPreference('volume', 0.4);
    readAloud('a', REPLY, THREAD);
    expect(readAloudPhase('a')).toBe('playing');
    expect(readAloudPhase('b')).toBe('idle');
    expect(fake.playbacks[0]).toMatchObject({
      pieces: ['First sentence.', 'Second sentence.', 'Third sentence.'],
      from: 0,
      options: { voiceId: 'v0', rate: 1.5, volume: 0.4 },
    });
  });

  it('resumes at the start of the sentence it paused in, and restarts from the first', async () => {
    readAloud('a', REPLY, THREAD);
    fake.playbacks[0].onPiece(1);
    pauseReadAloud();
    expect(fake.playbacks[0].stopped).toBe(true);
    await settle();
    expect(readAloudPhase('a')).toBe('paused');

    resumeReadAloud();
    expect(fake.playbacks[1].from).toBe(1);
    expect(readAloudPhase('a')).toBe('playing');

    pauseReadAloud();
    restartReadAloud();
    expect(fake.playbacks[2].from).toBe(0);
  });

  it('reads one reply at a time and forgets the place of the one it stopped', async () => {
    readAloud('a', REPLY, THREAD);
    fake.playbacks[0].onPiece(2);
    readAloud('b', 'Other reply.', THREAD);
    expect(fake.playbacks[0].stopped).toBe(true);
    await settle();
    expect(readAloudPhase('a')).toBe('idle');
    expect(readAloudPhase('b')).toBe('playing');

    readAloud('a', REPLY, THREAD);
    expect(fake.playbacks[2].from).toBe(0);
  });

  it.each([
    ['returns a finished reply to the start', 'ended'],
    ['returns to idle when speech is stopped from outside', 'stopped'],
  ] as const)('%s', async (_name, outcome) => {
    readAloud('a', REPLY, THREAD);
    fake.playbacks[0].finish(outcome);
    await settle();
    expect(readAloudPhase('a')).toBe('idle');
    expect(toggleReadAloud()).toBe(false);
  });

  it('a stopped reading that ends late changes nothing of the next', async () => {
    readAloud('a', REPLY, THREAD);
    const first = fake.playbacks[0];
    readAloud('b', REPLY, THREAD);
    first.onPiece(2);
    first.finish('ended');
    await settle();
    expect(readAloudPhase('b')).toBe('playing');
    pauseReadAloud();
    expect(fake.playbacks[1].stopped).toBe(true);
    resumeReadAloud();
    expect(fake.playbacks[2].from).toBe(0);
  });

  it('refuses a speed or volume out of range', () => {
    setReadAloudPreference('rate', 5);
    setReadAloudPreference('volume', -1);
    readAloud('a', REPLY, THREAD);
    expect(fake.playbacks[0].options).toMatchObject({ rate: 1, volume: 1 });
  });

  it('says so and stops when the voice fails', async () => {
    const shown = vi.spyOn(toast, 'addErrorToast').mockImplementation(() => undefined as never);
    readAloud('a', REPLY, THREAD);
    fake.playbacks[0].fail(new Error('speech failed: synthesis-failed'));
    await settle();
    expect(readAloudPhase('a')).toBe('idle');
    expect(shown).toHaveBeenCalledOnce();
  });

  it('pauses and resumes from the chord, and does nothing with nothing read', async () => {
    expect(toggleReadAloud()).toBe(false);
    readAloud('a', REPLY, THREAD);
    expect(toggleReadAloud()).toBe(true);
    await settle();
    expect(readAloudPhase('a')).toBe('paused');
    expect(toggleReadAloud()).toBe(true);
    expect(readAloudPhase('a')).toBe('playing');
  });

  it('reads nothing while off, and turning it off stops a reading', async () => {
    readAloud('a', REPLY, THREAD);
    setReadAloudPreference('enabled', false);
    flushSync();
    expect(fake.playbacks[0].stopped).toBe(true);
    expect(readAloudPhase('a')).toBe('idle');
    expect(readAloudAvailable(null)).toBe(false);
    readAloud('a', REPLY, THREAD);
    expect(fake.playbacks).toHaveLength(1);
  });

  it('hands readers the engine\'s own voice list', async () => {
    stopWatch();
    const list = [{ id: 'v0', name: 'Voice 0', lang: 'en-US', isDefault: true }];
    watchReadAloudVoices({ ...fake.engine, voices: async () => list });
    await settle();
    expect(readAloudVoices()).toBe(list);
  });

  it('is unavailable on a device with no voice', async () => {
    stopWatch();
    const silent = fakeEngine(0);
    watchReadAloudVoices(silent.engine);
    await settle();
    expect(readAloudAvailable(null)).toBe(false);
    readAloud('a', REPLY, THREAD);
    expect(silent.playbacks).toHaveLength(0);
  });

  it('forgets a reading when the device loses its voices, and does not bring it back', async () => {
    stopWatch();
    const device = fakeSpeechEngine();
    watchReadAloudVoices(device.engine);
    await settle();
    for (const pausedFirst of [false, true]) {
      readAloud('a', REPLY, THREAD);
      if (pausedFirst) {
        pauseReadAloud();
        await settle();
      }
      const playback = device.playbacks.at(-1)!;
      device.setVoiceCount(0);
      await settle();
      expect(readAloudPhase('a')).toBe('idle');
      if (!pausedFirst) expect(playback.stopped).toBe(true);
      device.setVoiceCount(1);
      await settle();
      expect(readAloudPhase('a')).toBe('idle');
      expect(toggleReadAloud()).toBe(false);
    }
  });

  it('starts nothing for a reply with nothing to read', () => {
    readAloud('a', '```\ncode only\n```', THREAD);
    expect(fake.playbacks).toHaveLength(0);
    expect(readAloudPhase('a')).toBe('idle');
  });

  it('disposes voice listener, stops playback, ignores late voice responses, and supports remount', async () => {
    stopWatch();
    let resolveLate!: (list: { id: string; name: string; lang: string; isDefault: boolean }[]) => void;
    let unsubscribed = 0;
    const slowEngine: SpeechEngine = {
      voices: () => new Promise((resolve) => { resolveLate = resolve; }),
      onVoicesChanged: () => () => { unsubscribed += 1; },
      speak: fake.engine.speak,
    };

    const stopFirst = watchReadAloudVoices(slowEngine);
    // An overlapping call while active must be a no-op and not steal teardown.
    const overlap = watchReadAloudVoices(fake.engine);
    overlap();
    expect(unsubscribed).toBe(0);

    stopFirst();
    expect(unsubscribed).toBe(1);

    // A late voice enumeration from the disposed engine must not repopulate voices.
    resolveLate([{ id: 'stale', name: 'Stale', lang: 'en-US', isDefault: true }]);
    await settle();
    expect(readAloudVoices()).toEqual([]);

    // Remounting attaches cleanly and cancelling stops active playback.
    const next = fakeEngine();
    const stopSecond = watchReadAloudVoices(next.engine);
    await settle();
    expect(readAloudVoices()).toHaveLength(1);
    readAloud('a', REPLY, THREAD);
    expect(readAloudPhase('a')).toBe('playing');

    stopSecond();
    expect(next.playbacks[0].stopped).toBe(true);
    expect(readAloudPhase('a')).toBe('idle');
    expect(readAloudVoices()).toEqual([]);
  });

  it('reports rejected voice enumeration via frontend diagnostics', async () => {
    stopWatch();
    resetFrontendErrorCaptureForTest();
    const failingEngine: SpeechEngine = {
      voices: () => Promise.reject(new Error('speech subsystem unavailable')),
      onVoicesChanged: () => () => undefined,
      speak: fake.engine.speak,
    };
    const before = frontendErrorCaptureStateForTest().pendingCount;
    const stop = watchReadAloudVoices(failingEngine);
    await settle();
    expect(frontendErrorCaptureStateForTest().pendingCount).toBe(before + 1);
    stop();
  });
});

// The two tests below run in order: the first leaves a watch and a reading
// running, the second sees what the between-test reset left of them.
describe('read-aloud across the reset after a test', () => {
  let leaked: ReturnType<typeof fakeEngine>;
  let unsubscribed = 0;

  it('leaves a watch and a reading running', async () => {
    reloadReadAloudPreferencesForTest();
    setReadAloudPreference('enabled', true);
    leaked = fakeEngine();
    watchReadAloudVoices({ ...leaked.engine, onVoicesChanged: () => () => { unsubscribed += 1; } });
    await settle();
    readAloud('a', REPLY, THREAD);
    expect(readAloudPhase('a')).toBe('playing');
  });

  it('starts with the watch ended, the reading stopped and the voices gone', async () => {
    expect(unsubscribed).toBe(1);
    expect(leaked.playbacks[0].stopped).toBe(true);
    expect(readAloudPhase('a')).toBe('idle');
    expect(readAloudVoices()).toEqual([]);
    // The watch is free again: a new one is not the no-op of an overlap.
    const next = fakeEngine();
    const stop = watchReadAloudVoices(next.engine);
    await settle();
    expect(readAloudVoices()).toHaveLength(1);
    stop();
  });
});
