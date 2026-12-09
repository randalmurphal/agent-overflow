// App's visibilitychange handler snaps every timeline's streaming reveal,
// on hide and on show: root thread panes and the registered scoped surfaces
// (agent panes, tray digests) alike. The snap itself is covered in
// lib/stores/eventsItemStreamHiddenReveal.test.ts; this pins the App wiring.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { render } from '@testing-library/svelte';
import App from '../../App.svelte';
import { flush, installAnimateShim, installAppDefaults } from './_helpers';
import { createThreadPane } from '../../lib/stores/thread.svelte';
import { registerPaneForTest } from '../../lib/stores/panes.svelte';
import { registerTimelineSurface } from '../../lib/stores/timelineSurfaces';
import { registerIdleCacheTrimmer } from '../../lib/stores/idleCacheTrim';

beforeAll(installAnimateShim);

function setVisibility(value: DocumentVisibilityState): void {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => value });
  document.dispatchEvent(new Event('visibilitychange'));
}

describe('App visibilitychange', () => {
  let releaseSurface: (() => void) | undefined;

  beforeEach(installAppDefaults);

  afterEach(() => {
    releaseSurface?.();
    releaseSurface = undefined;
    delete (document as unknown as Record<string, unknown>).visibilityState;
  });

  it('snaps root panes and scoped surfaces on hide and on show', async () => {
    render(App);
    await flush();
    const pane = createThreadPane({ paneId: 'visibility-pane' });
    registerPaneForTest('visibility-pane', pane);
    const paneSnap = vi.spyOn(pane, 'snapSmoothersToReceived');
    const surfaceSnap = vi.fn();
    releaseSurface = registerTimelineSurface({
      threadId: 'visibility-thread',
      backend: () => undefined,
      apply: () => {},
      refresh: async () => {},
      snapToReceived: surfaceSnap,
    });

    setVisibility('hidden');
    expect(paneSnap).toHaveBeenCalledTimes(1);
    expect(surfaceSnap).toHaveBeenCalledTimes(1);

    setVisibility('visible');
    expect(paneSnap).toHaveBeenCalledTimes(2);
    expect(surfaceSnap).toHaveBeenCalledTimes(2);
  });

  it('runs the hidden cache trim on hide, and none on show', async () => {
    render(App);
    await flush();
    const modes: string[] = [];
    const unregister = registerIdleCacheTrimmer((mode) => {
      modes.push(mode);
    });
    try {
      setVisibility('hidden');
      expect(modes).toEqual(['hidden']);
      setVisibility('visible');
      expect(modes).toEqual(['hidden']);
    } finally {
      unregister();
    }
  });
});
