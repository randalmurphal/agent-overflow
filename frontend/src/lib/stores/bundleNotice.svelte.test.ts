import { describe, expect, it } from 'vitest';
import {
  clearBundleNotice,
  dismissBundleNotice,
  getBundleNotice,
  isBundleNoticeTooOld,
  noteBundleReady,
  noteBundleTooOld,
} from './bundleNotice.svelte';

// Whether the notice is the too-old sentence decides whether the strip
// offers an APK update beside it (ComputerTransportStatus.svelte).
describe('the too-old notice', () => {
  it('is marked while the too-old sentence shows, and only then', () => {
    expect(isBundleNoticeTooOld()).toBe(false);
    noteBundleTooOld('desk');
    expect(getBundleNotice()).toContain('This app is too old for desk.');
    expect(isBundleNoticeTooOld()).toBe(true);
    dismissBundleNotice();
    expect(isBundleNoticeTooOld()).toBe(false);
    noteBundleTooOld('desk');
    clearBundleNotice();
    expect(getBundleNotice()).toBe('');
    expect(isBundleNoticeTooOld()).toBe(false);
  });

  it('is not marked once a staged release replaced it', () => {
    noteBundleTooOld('desk');
    noteBundleReady('1.5.0');
    expect(getBundleNotice()).toContain('A newer Agent Overflow is ready.');
    expect(isBundleNoticeTooOld()).toBe(false);
    noteBundleTooOld('desk');
    expect(isBundleNoticeTooOld()).toBe(false);
  });
});
