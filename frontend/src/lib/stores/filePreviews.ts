import type { BackendKey } from '../transport/backendKey';
import { openComputerPreview } from './previewOpen';
import { hasScope } from '../transport/scopes';
import { getTransportHelloFor } from './transportStatus.svelte';

export function canPreviewFiles(backend: BackendKey): boolean {
  return hasScope('preview:open', backend)
    && (getTransportHelloFor(backend)?.capabilities.includes('preview.files.v1') ?? false);
}

export async function openFilePreview(backend: BackendKey, path: string, workspace: string, threadId = ''): Promise<void> {
  if (!canPreviewFiles(backend)) throw new Error('Update this computer to open HTML previews.');
  await openComputerPreview(backend, threadId, { kind: 'file', path, workspace });
}
