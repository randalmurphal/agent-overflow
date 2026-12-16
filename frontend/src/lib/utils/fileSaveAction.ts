import type { BackendKey } from '../transport/backendKey';
import { hasScope } from '../transport/scopes';
import { isNativeShell } from '../native/platform';

// Only an owner on this desktop can write directly to our Downloads.
// Every other owner supplies bytes through its existing read grant.
export function fileSaveAction(backend: BackendKey): 'save-here' | 'download' {
  return !isNativeShell() && hasScope('host', backend) ? 'save-here' : 'download';
}
