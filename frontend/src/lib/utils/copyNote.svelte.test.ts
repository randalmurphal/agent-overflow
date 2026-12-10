import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { COPY_NOTE_MS, createCopyNote } from './copyNote.svelte';
import { createLifetime } from './lifetime';

const writeText = vi.fn<(text: string) => Promise<void>>();

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  writeText.mockReset();
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } });
});

afterEach(() => {
  vi.useRealTimers();
  delete (navigator as { clipboard?: unknown }).clipboard;
});

describe('createCopyNote', () => {
  it('says copied for COPY_NOTE_MS after a write the clipboard took', async () => {
    writeText.mockResolvedValue(undefined);
    const life = createLifetime();
    const note = createCopyNote(life);

    await note.copy('http://10.0.0.5/');

    expect(writeText).toHaveBeenCalledWith('http://10.0.0.5/');
    expect(note.state).toBe('copied');
    vi.advanceTimersByTime(COPY_NOTE_MS - 1);
    expect(note.state).toBe('copied');
    vi.advanceTimersByTime(1);
    expect(note.state).toBe('idle');
    life.dispose();
  });

  it('says failed, and reports the refusal, when the clipboard refuses', async () => {
    const refusal = new DOMException('denied', 'NotAllowedError');
    writeText.mockRejectedValue(refusal);
    const logged = vi.spyOn(console, 'error').mockImplementation(() => {});
    const life = createLifetime();
    const note = createCopyNote(life);

    await note.copy('secret-free text');

    expect(note.state).toBe('failed');
    expect(logged).toHaveBeenCalledWith('Clipboard write failed:', refusal);
    vi.advanceTimersByTime(COPY_NOTE_MS);
    expect(note.state).toBe('idle');
    logged.mockRestore();
    life.dispose();
  });

  it('restarts the note on a second copy, and clear ends it at once', async () => {
    writeText.mockResolvedValue(undefined);
    const life = createLifetime();
    const note = createCopyNote(life);

    await note.copy('a');
    vi.advanceTimersByTime(COPY_NOTE_MS - 1);
    await note.copy('b');
    vi.advanceTimersByTime(COPY_NOTE_MS - 1);
    expect(note.state).toBe('copied');

    note.clear();
    expect(note.state).toBe('idle');
    expect(vi.getTimerCount()).toBe(0);
    life.dispose();
  });

  it('leaves no timer behind once its lifetime is disposed', async () => {
    writeText.mockResolvedValue(undefined);
    const life = createLifetime();
    const note = createCopyNote(life);

    await note.copy('a');
    life.dispose();

    expect(vi.getTimerCount()).toBe(0);
    expect(note.state).toBe('copied');
  });
});
