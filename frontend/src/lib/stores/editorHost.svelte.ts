import { createStore } from '../utils/store.svelte';
import type { BackendKey } from '../transport/backendKey';
import { appStorageGet, appStorageSet } from './appStorage';

interface HostChoice {
  backend: BackendKey;
  previous: string;
  finish(alias?: string): void;
}

const store = createStore();
const choice = store.raw<HostChoice | null>(() => null);

export function editorHostChoice(): HostChoice | null { return choice.current; }

// Keep the mapping on the viewing desktop, in the peer's own storage
// bucket so forgetting the computer also removes its SSH association.
export async function chooseEditorHost(backend: BackendKey, change = false): Promise<string | undefined> {
  const key = 'editor.sshAlias';
  const { computerSSH } = await import('./computerSSH.svelte');
  const target = computerSSH(backend)?.target ?? '';
  const previous = appStorageGet(key, backend) ?? (/^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,254}$/.test(target) ? target : '');
  if (previous && !change) return previous;
  choice.current?.finish();
  return new Promise(resolve => {
    choice.current = {
      backend, previous,
      finish(alias) {
        if (choice.current !== this) return;
        choice.current = null;
        if (alias) appStorageSet(key, alias, backend);
        resolve(alias);
      },
    };
  });
}
