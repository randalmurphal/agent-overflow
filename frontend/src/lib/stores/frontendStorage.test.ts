import { afterEach, expect, it, vi } from 'vitest';
import { readFrontendValue, writeFrontendValue } from './frontendStorage';
import { getToasts, removeToast } from './toast.svelte';
import { refuseStorage } from '../../test/helpers/refusedStorage';

const MESSAGE = 'This device could not save its preferences. Changes may be lost when the app closes.';
const failureToasts = () => getToasts().filter((toast) => toast.message === MESSAGE);

afterEach(() => { localStorage.clear(); });

it('reports a failed save once per streak, and again after a save succeeds', () => {
  let refuse = true;
  const setItem = localStorage.setItem.bind(localStorage);
  const spy = vi.spyOn(localStorage, 'setItem').mockImplementation((key, value) => {
    if (refuse) throw new DOMException('full', 'QuotaExceededError');
    setItem(key, value);
  });
  try {
    expect(writeFrontendValue('a', 1)).toBe(false);
    expect(writeFrontendValue('a', 2)).toBe(false);
    expect(failureToasts()).toHaveLength(1);
    refuse = false;
    expect(writeFrontendValue('a', 3)).toBe(true);
    expect(readFrontendValue('a')).toBe(3);
    // The person dismissed it; the next streak reports again.
    for (const toast of getToasts()) removeToast(toast.id);
    refuse = true;
    expect(writeFrontendValue('a', 4)).toBe(false);
    expect(failureToasts()).toHaveLength(1);
  } finally { spy.mockRestore(); }
});

it('reads refused storage as unset and reports the refused write without throwing', () => {
  writeFrontendValue('b', 'kept');
  const restore = refuseStorage('localStorage');
  try {
    expect(readFrontendValue('b')).toBeNull();
    expect(writeFrontendValue('b', 'next')).toBe(false);
    expect(failureToasts()).toHaveLength(1);
  } finally { restore(); }
});
