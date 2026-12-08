import type { StorageArea } from '../../lib/utils/webStorage';

/**
 * Makes `area` behave as a browser that refuses storage: reading the
 * global, `typeof` included, throws SecurityError. Returns the restore.
 */
export function refuseStorage(area: StorageArea): () => void {
  const owners = [globalThis, ...(typeof window !== 'undefined' && window !== globalThis ? [window] : [])];
  const saved = owners.map((owner) => [owner, Object.getOwnPropertyDescriptor(owner, area)] as const);
  for (const owner of owners) {
    Object.defineProperty(owner, area, {
      configurable: true,
      get() { throw new DOMException('The operation is insecure.', 'SecurityError'); },
    });
  }
  return () => {
    for (const [owner, descriptor] of saved) {
      if (descriptor) Object.defineProperty(owner, area, descriptor);
      else Reflect.deleteProperty(owner, area);
    }
  };
}
