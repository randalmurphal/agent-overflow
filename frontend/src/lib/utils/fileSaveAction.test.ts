import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fileSaveAction } from './fileSaveAction';

const nativeShell = vi.hoisted(() => ({ value: false }));
const hostScope = vi.hoisted(() => ({ value: false }));

vi.mock('../transport/scopes', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../transport/scopes')>()),
  hasScope: (scope: string) => scope === 'host' && hostScope.value,
}));


describe('deciding what saving a file does on this page', () => {
  beforeEach(() => {
    nativeShell.value = false;
    hostScope.value = false;
  });

  it('saves into Downloads when the page runs on the owning computer', () => {
    hostScope.value = true;
    expect(fileSaveAction('gpu')).toBe('save-here');
  });

  it('requests bytes for the viewing device on every remote surface', () => {
    expect(fileSaveAction('gpu')).toBe('download');
    nativeShell.value = true;
    hostScope.value = true;
    expect(fileSaveAction('gpu')).toBe('download');
  });
});

let capacitorDescriptor: PropertyDescriptor | undefined;
beforeEach(() => {
  capacitorDescriptor = Object.getOwnPropertyDescriptor(window, 'Capacitor');
  (window as Window & { Capacitor?: { isNativePlatform: () => boolean; getPlatform: () => string } }).Capacitor = {
    isNativePlatform: () => nativeShell.value,
    getPlatform: () => 'web',
  };
});
afterEach(() => {
  if (capacitorDescriptor) Object.defineProperty(window, 'Capacitor', capacitorDescriptor);
  else delete (window as Window & { Capacitor?: unknown }).Capacitor;
});
