import { describe, expect, it } from 'vitest';
import {
  REMOTE_BACKEND_UUID,
  stageBackend,
} from '../../test/helpers/backends';
import { HOME_BACKEND } from '../transport/backendKey';
import { BROWSER_TOOLS_SERVER, backendHasBrowser, noteBrowserFound } from './browserTools';

// The name is stated in `internal/browser/types.go` and repeated in this
// module, so it gets its own case: a rename there that is not made here
// stops every browser row from being recognised, silently.
describe('browser tools', () => {
  it('names the server the Go side registers', () => {
    expect(BROWSER_TOOLS_SERVER).toBe('ao-browser-tools');
  });

  describe('asking a machine', () => {

    it('answers false for a machine that has not said hello', () => {
      stageBackend();
      expect(backendHasBrowser('laptop')).toBe(false);
    });

    it('answers false for a machine that advertises other things', () => {
      stageBackend({
        hello: { capabilities: ['terminal'], backendId: REMOTE_BACKEND_UUID } as never,
      });
      expect(backendHasBrowser('laptop')).toBe(false);
    });

    it('answers true only for a machine that advertises it', () => {
      stageBackend({
        hello: { capabilities: ['terminal', 'browser'], backendId: REMOTE_BACKEND_UUID } as never,
      });
      expect(backendHasBrowser('laptop')).toBe(true);
    });

    it('answers for a machine that is not attached without inventing one', () => {
      expect(backendHasBrowser('never-seen')).toBe(false);
      expect(backendHasBrowser(HOME_BACKEND)).toBe(false);
    });
  });
});

describe('a browser found after the hello', () => {
  it('counts for the launch that found it, and not after a restart', () => {
    const staged = stageBackend({ hello: { capabilities: [], backendId: REMOTE_BACKEND_UUID, launchId: 'one' } as never });
    expect(backendHasBrowser('laptop')).toBe(false);
    noteBrowserFound('laptop');
    expect(backendHasBrowser('laptop')).toBe(true);
    staged.setHello({ capabilities: [], backendId: REMOTE_BACKEND_UUID, launchId: 'two' } as never);
    expect(backendHasBrowser('laptop')).toBe(false);
  });
});
