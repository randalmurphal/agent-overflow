import { copyToClipboard } from './clipboard';
import type { Lifetime } from './lifetime';

export type CopyNoteState = 'idle' | 'copied' | 'failed';

/** How long a Copy control says "Copied" or "Copy failed" before it reads Copy again. */
export const COPY_NOTE_MS = 1500;

export interface CopyNote {
  readonly state: CopyNoteState;
  /** Writes `text` through `copyToClipboard`, which reports a refusal, and shows the outcome. */
  copy(text: string): Promise<void>;
  /** Back to idle now, with no outcome left to expire. */
  clear(): void;
}

/**
 * The outcome note of a text Copy control: `copied` or `failed` for
 * COPY_NOTE_MS after each write, on a timer `life` owns.
 */
export function createCopyNote(life: Lifetime): CopyNote {
  let state = $state<CopyNoteState>('idle');
  let expire: (() => void) | undefined;
  return {
    get state() {
      return state;
    },
    async copy(text) {
      state = (await copyToClipboard(text)) ? 'copied' : 'failed';
      expire?.();
      expire = life.timeout(() => {
        state = 'idle';
      }, COPY_NOTE_MS);
    },
    clear() {
      expire?.();
      expire = undefined;
      state = 'idle';
    },
  };
}
