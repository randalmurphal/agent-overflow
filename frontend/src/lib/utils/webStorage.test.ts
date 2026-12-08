import { afterEach, describe, expect, it } from 'vitest';
import { refuseStorage } from '../../test/helpers/refusedStorage';
import {
  readStorageValue,
  removeStorageValue,
  storageAvailable,
  storageKeysWithPrefix,
  writeStorageValue,
  type StorageArea,
} from './webStorage';

const AREAS: StorageArea[] = ['localStorage', 'sessionStorage'];

describe.each(AREAS)('webStorage on %s', (area) => {
  let restore: (() => void) | null = null;
  afterEach(() => {
    restore?.();
    restore = null;
    globalThis[area].clear();
  });

  it('round-trips a value, lists keys by prefix and removes', () => {
    expect(storageAvailable(area)).toBe(true);
    expect(writeStorageValue('p:a', '1', area)).toBe(true);
    expect(writeStorageValue('q:b', '2', area)).toBe(true);
    expect(readStorageValue('p:a', area)).toBe('1');
    expect(storageKeysWithPrefix('p:', area)).toEqual(['p:a']);
    expect(removeStorageValue('p:a', area)).toBe(true);
    expect(readStorageValue('p:a', area)).toBeNull();
  });

  it('reads refused storage as empty and answers false for writes, without throwing', () => {
    globalThis[area].setItem('p:a', '1');
    restore = refuseStorage(area);
    expect(() => typeof globalThis[area]).toThrow();
    expect(storageAvailable(area)).toBe(false);
    expect(readStorageValue('p:a', area)).toBeNull();
    expect(writeStorageValue('p:a', '2', area)).toBe(false);
    expect(removeStorageValue('p:a', area)).toBe(false);
    expect(storageKeysWithPrefix('p:', area)).toEqual([]);
  });
});
