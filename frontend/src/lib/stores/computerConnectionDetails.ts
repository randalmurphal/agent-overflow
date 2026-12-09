// Whether a page can show a paired computer's connection details. Its own
// module, apart from computerConnections.ts, because the startup status
// strip asks it while the routes and Check now load with Settings.
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { isNativeShell } from '../native/platform';
import { isClientMode, isFrontendOnly } from '../transport/runMode';
import { hasScope } from '../transport/scopes';
import { remoteAccessAvailable } from '../transport/buildVariant';

/** Whether this page holds the connection to `backend` and so can show its
 * routes: a phone holds every pairing itself; a desktop or frontend-only
 * window holds its other computers' pairings in its local process, which
 * only `host` may ask (Settings → Connect to a computer lists the same). */
export function computerConnectionDetailsAvailable(backend: BackendKey): boolean {
  if (!remoteAccessAvailable()) return false;
  if (isNativeShell() && !isClientMode()) return true;
  return backend !== HOME_BACKEND && hasScope('host') && (!isClientMode() || isFrontendOnly());
}
