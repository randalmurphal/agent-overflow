import { afterEach, describe, expect, it, vi } from 'vitest';
import { setFrontendDiagnosticObserverForTest } from '../utils/frontendErrorCapture';
import { browserDictationEnvironment, loudestStretch, recordingMeasurer } from './browserDictation';
import { SILENCE_PEAK } from './dictationSession.svelte';

const RATE = 48_000;
/** The samples loudness is measured over, as a level meter at RATE reads. */
const BLOCK = 1024;
const STRETCH = BLOCK / RATE;

/** `length` samples of silence with `amplitude` over each burst's samples. */
function audio(length: number, bursts: Array<{ from: number; to: number; amplitude: number }>, channels = 1) {
  const samples = new Float32Array(length);
  for (const { from, to, amplitude } of bursts) samples.fill(amplitude, from, to);
  const silent = new Float32Array(length);
  return {
    numberOfChannels: channels,
    sampleRate: RATE,
    // The sound is in the last channel, so every channel must be measured.
    getChannelData: (channel: number) => (channel === channels - 1 ? samples : silent),
  };
}

describe('loudestStretch', () => {
  it('measures silence as silence', () => {
    expect(loudestStretch(audio(2 * RATE, []), STRETCH)).toBe(0);
  });

  it('hears a sound just over the threshold wherever it falls', () => {
    const length = 60 * RATE;
    for (const from of [0, 1, 256, 511, 512, 513, 1023, 1024, 77_777, length - BLOCK]) {
      const loudness = loudestStretch(audio(length, [{ from, to: from + BLOCK, amplitude: 0.021 }]), STRETCH);
      expect(loudness, `a sound from sample ${from}`).toBeCloseTo(0.021, 6);
    }
  });

  it('measures a steady level as that level', () => {
    expect(loudestStretch(audio(RATE, [{ from: 0, to: RATE, amplitude: 0.25 }]), STRETCH)).toBeCloseTo(0.25, 5);
  });

  it('does not take a few samples for a loud moment', () => {
    for (const from of [0, 5000, RATE - 4]) {
      const loudness = loudestStretch(audio(RATE, [{ from, to: from + 4, amplitude: 0.1 }]), STRETCH);
      expect(loudness, `a click at sample ${from}`).toBeLessThan(SILENCE_PEAK);
    }
    // Shorter than one stretch altogether.
    expect(loudestStretch(audio(4, [{ from: 0, to: 4, amplitude: 0.1 }]), STRETCH)).toBeLessThan(SILENCE_PEAK);
  });

  it('measures over the stretch it is given', () => {
    // Half a stretch at RATE: loud over a stretch that long, diluted over
    // one twice as long.
    const sound = audio(RATE, [{ from: 9000, to: 9000 + BLOCK / 2, amplitude: 0.025 }]);
    expect(loudestStretch(sound, STRETCH / 2)).toBeCloseTo(0.025, 6);
    expect(loudestStretch(sound, STRETCH)).toBeLessThan(SILENCE_PEAK);
  });

  it('measures every channel', () => {
    expect(loudestStretch(audio(RATE, [{ from: 20_000, to: 30_000, amplitude: 0.2 }], 2), STRETCH)).toBeCloseTo(0.2, 5);
  });
});

describe('the level meter', () => {
  it('says how long a stretch it reads at the rate the engine runs at', () => {
    class Context {
      sampleRate = 96_000;
      createAnalyser() {
        return { fftSize: 2048, getFloatTimeDomainData: (out: Float32Array) => { out.fill(0.5); } };
      }
      createMediaStreamSource() {
        return { connect() {}, disconnect() {} };
      }
      close() {
        return Promise.resolve();
      }
    }
    vi.stubGlobal('AudioContext', Context);
    try {
      const meter = browserDictationEnvironment.createLevelMeter({} as MediaStream)!;
      expect(meter.stretchSeconds).toBeCloseTo(BLOCK / 96_000, 9);
      expect(meter.read()).toBeCloseTo(0.5, 6);
      meter.close();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});

describe('closing the level meter\'s audio context', () => {
  function stubContext(createAnalyser: () => unknown) {
    const closed = vi.fn(() => Promise.reject(new Error('device busy')));
    class Context {
      sampleRate = RATE;
      createAnalyser = createAnalyser;
      createMediaStreamSource() {
        return { connect() {}, disconnect() {} };
      }
      close = closed;
    }
    vi.stubGlobal('AudioContext', Context);
    return closed;
  }

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('records a refused close instead of dropping it', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const observed = vi.fn();
    setFrontendDiagnosticObserverForTest(observed);
    const closed = stubContext(() => ({ fftSize: BLOCK, getFloatTimeDomainData() {} }));
    browserDictationEnvironment.createLevelMeter({} as MediaStream)!.close();
    expect(closed).toHaveBeenCalledTimes(1);
    await vi.waitFor(() => expect(observed).toHaveBeenCalledWith('dictation: closing an audio context failed', 'device busy'));
    expect(warn).toHaveBeenCalledWith('dictation: closing an audio context failed', expect.any(Error));
  });

  it('records a refused close after a failed setup and still throws the setup error', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const observed = vi.fn();
    setFrontendDiagnosticObserverForTest(observed);
    stubContext(() => { throw new Error('no analyser'); });
    expect(() => browserDictationEnvironment.createLevelMeter({} as MediaStream)).toThrow('no analyser');
    await vi.waitFor(() => expect(observed).toHaveBeenCalledWith('dictation: closing an audio context failed', 'device busy'));
  });
});

describe('recordingMeasurer', () => {
  const recording = new Blob(['x']);
  const loud = audio(RATE, [{ from: 10_000, to: 20_000, amplitude: 0.3 }]);

  it('rejects when the engine cannot decode the recording', async () => {
    const measure = recordingMeasurer(async () => { throw new Error('not audio'); }, 1000);
    await expect(measure(recording, STRETCH)).rejects.toThrow('not audio');
  });

  it('rejects, and measures the next recording, when decoding throws at once', async () => {
    let fails = true;
    const measure = recordingMeasurer(() => {
      if (fails) throw new Error('no decoder');
      return Promise.resolve(loud);
    }, 1000);
    await expect(measure(recording, STRETCH)).rejects.toThrow('no decoder');
    fails = false;
    expect(await measure(recording, STRETCH)).toBeCloseTo(0.3, 5);
  });

  it('gives up on a decode that does not finish, and decodes nothing beside it', async () => {
    const decodes: Array<(decoded: typeof loud) => void> = [];
    const measure = recordingMeasurer(() => new Promise((resolve) => { decodes.push(resolve); }), 20);
    await expect(measure(recording, STRETCH)).rejects.toThrow('too long');
    // The engine is still decoding the first.
    await expect(measure(recording, STRETCH)).rejects.toThrow('still being measured');
    expect(decodes).toHaveLength(1);
    // Once it settles, the next recording is measured.
    decodes[0](loud);
    await new Promise((resolve) => setTimeout(resolve, 0));
    const next = measure(recording, STRETCH);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(decodes).toHaveLength(2);
    decodes[1](loud);
    expect(await next).toBeCloseTo(0.3, 5);
  });

  it('measures one recording after another', async () => {
    const measure = recordingMeasurer(async () => loud, 1000);
    expect(await measure(recording, STRETCH)).toBeCloseTo(0.3, 5);
    expect(await measure(recording, STRETCH)).toBeCloseTo(0.3, 5);
  });
});
