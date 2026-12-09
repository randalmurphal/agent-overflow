import { afterEach, expect, it, vi } from 'vitest';
import { checkComputerConnection, computerConnectionRoutes } from './computerConnections';
import { computerConnectionDetailsAvailable } from './computerConnectionDetails';
import { stageBackend } from '../../test/helpers/backends';
import { HOME_BACKEND } from '../transport/backendKey';

afterEach(() => { vi.unstubAllGlobals(); });

// The phone holds every pairing itself, home included, and answers from its
// own route record: no binding is called (an unmocked one fails the test).
it('reads and checks a phone pairing through its own record, never the host', async () => {
  vi.stubGlobal('Capacitor', { isNativePlatform: () => true });
  stageBackend({ status: 'reconnecting' });
  expect(computerConnectionDetailsAvailable(HOME_BACKEND)).toBe(true);
  expect(computerConnectionDetailsAvailable('laptop')).toBe(true);
  await expect(computerConnectionRoutes('laptop')).rejects.toThrow('needs a new pairing link');
  await expect(checkComputerConnection('laptop')).rejects.toThrow('needs a new pairing link');
});

it('refuses to check a computer that is no longer attached', async () => {
  await expect(checkComputerConnection('gone')).rejects.toThrow('no longer connected');
});
