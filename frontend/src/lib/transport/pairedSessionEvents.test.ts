// A sibling tab's write to a paired session's storage key notifies
// subscribers with that backend, a cleared storage with null, and anything
// else not at all.

import { describe, expect, it } from 'vitest';
import { HOME_BACKEND } from './backendKey';
import { onPairedSessionChanged, SESSION_STORE_KEY } from './pairedSessionEvents';

function siblingWrite(key: string | null, storageArea: Storage = window.localStorage): void {
  window.dispatchEvent(new StorageEvent('storage', { key, storageArea }));
}

describe('onPairedSessionChanged', () => {
  it('hears a sibling tab change a session, and stops hearing once unsubscribed', () => {
    const changed: Array<string | null> = [];
    const stop = onPairedSessionChanged((backend) => changed.push(backend));
    siblingWrite(SESSION_STORE_KEY);
    siblingWrite(`${SESSION_STORE_KEY}:laptop`);
    siblingWrite(null);
    siblingWrite('agent-overflow:deviceKey');
    siblingWrite(`${SESSION_STORE_KEY}:laptop`, window.sessionStorage);
    expect(changed).toEqual([HOME_BACKEND, 'laptop', null]);

    stop();
    siblingWrite(SESSION_STORE_KEY);
    expect(changed).toEqual([HOME_BACKEND, 'laptop', null]);
  });
});
