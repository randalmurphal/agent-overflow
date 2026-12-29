import { expect, it, onTestFinished, vi } from 'vitest';
import { hasMacIntegratedChrome, installMacWindowChrome, isMacFullscreen } from './macWindowChrome.svelte';

it('tracks the host across late delivery, fullscreen, disposal and a restored document', () => {
  const classes = document.documentElement.classList;
  const check = (present: boolean, fullscreen: boolean) => {
    expect(hasMacIntegratedChrome()).toBe(present);
    expect(isMacFullscreen()).toBe(fullscreen);
    expect(classes.contains('mac-window')).toBe(present);
    expect(classes.contains('mac-fullscreen')).toBe(fullscreen);
  };
  function announce(value: unknown) {
    vi.stubGlobal('__aoMacWindowChrome', { fullscreen: value });
    window.dispatchEvent(new Event('ao-mac-window-chrome'));
  }

  const stop = installMacWindowChrome();
  onTestFinished(stop);
  check(false, false);
  announce('false');
  check(false, false);
  announce(false);
  check(true, false);
  announce(true);
  check(true, true);
  announce(false);
  check(true, false);
  stop();
  announce(true);
  check(false, false);
  onTestFinished(installMacWindowChrome());
  check(true, true);
  announce(null);
  check(false, false);
});
