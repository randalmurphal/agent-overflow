// A layer that grows in place (a toast added to the stack) starts covering a
// native view without registering again: the one shared resize observer
// tells the listeners a view re-judges its obscurity on.
import { afterEach, expect, it, vi } from 'vitest';
import { airspaceIntersects, airspaceSurface, onAirspaceChange } from './paneAirspace.svelte';

afterEach(() => {
  document.body.replaceChildren();
});

it('a layer resized in place changes what it covers, and the listeners hear so', async () => {
  const toast = document.createElement('div');
  toast.style.cssText = 'position:fixed;right:0;bottom:0;width:100px;height:40px';
  document.body.append(toast);
  const action = airspaceSurface(toast, { overlay: false });
  const view = { left: 0, top: 0, right: window.innerWidth - 150, bottom: window.innerHeight };
  expect(airspaceIntersects(view)).toBe(false);
  let changes = 0;
  const stop = onAirspaceChange(() => { changes += 1; });
  // The observer's first report, of the size the layer registered at.
  await vi.waitFor(() => expect(changes).toBeGreaterThan(0));
  const before = changes;

  toast.style.width = '400px';
  await vi.waitFor(() => expect(changes).toBeGreaterThan(before));
  expect(airspaceIntersects(view)).toBe(true);
  stop();
  action.destroy();
  expect(airspaceIntersects(view)).toBe(false);
});
