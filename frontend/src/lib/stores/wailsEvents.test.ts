// The event hub's delivery contract: the payload, the connection it
// arrived on, and the frame's own sequence and replay mark. Driven through
// the runtime mock, which delivers them the way the production shim does.
import { describe, expect, it, vi } from 'vitest';
import { emitTypedWailsEvent, emitWailsEvent } from '../../test/mocks/wailsio-runtime';
import { setBackendIdentityFromBootstrap } from '../transport/backendIdentity';
import { wailsEventOn } from './wailsEvents';

const BACKEND = '62c8a1de-0a3f-4f4b-9d0a-2b6b1a5b0f11';

describe('wailsEventOn', () => {
  it('unwraps the payload and names the connection it arrived on', () => {
    setBackendIdentityFromBootstrap(BACKEND, 'gen-1');
    const handler = vi.fn();
    const off = wailsEventOn('thread:updated', handler);

    emitTypedWailsEvent('thread:updated', { action: 'deleted', id: 'thread-a' });

    expect(handler).toHaveBeenCalledWith({ action: 'deleted', id: 'thread-a' }, { backendId: BACKEND }, undefined, false);
    off();
    emitTypedWailsEvent('thread:updated', { action: 'deleted', id: 'thread-b' });
    expect(handler).toHaveBeenCalledTimes(1);
  });

  it('reports an unknown origin rather than assuming the attached backend', () => {
    const handler = vi.fn();
    const off = wailsEventOn('thread:updated', handler);

    emitWailsEvent('thread:updated', { id: 'thread-a' });

    // No identity: a subscriber must not read the missing stamp as "the
    // backend I am attached to".
    expect(handler).toHaveBeenCalledWith({ id: 'thread-a' }, { backendId: '' }, undefined, false);
    off();
  });

  it('hands the frame\'s sequence and replay mark beside the connection\'s origin', () => {
    setBackendIdentityFromBootstrap(BACKEND, 'gen-1');
    const handler = vi.fn();
    const off = wailsEventOn('provider:item_event', handler);

    emitWailsEvent('provider:item_event', { n: 1 }, undefined, { sequence: 7 });
    emitWailsEvent('provider:item_event', { n: 2 }, undefined, { sequence: 8, replayed: true });

    expect(handler.mock.calls).toEqual([
      [{ n: 1 }, { backendId: BACKEND }, 7, false],
      [{ n: 2 }, { backendId: BACKEND }, 8, true],
    ]);
    off();
  });
});
