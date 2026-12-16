import { hasScope } from '../transport/scopes';
import type { FileLocation } from '../types/fileLocation';
import { isHTMLFile } from '../utils/htmlFile';
import { isImagePath } from '../utils/reviewImageRows';
import { openInEditor } from './openInEditor';
import { openFilePreview } from './filePreviews';

// Capture the origin synchronously. Focus can change while a panel loads.
export async function openFile(event: MouseEvent, origin: Element, file: FileLocation): Promise<void> {
  const { backend, path, workspacePath, line, col } = file;
  if ((event.metaKey || event.ctrlKey) && hasScope('host')) {
    return openInEditor(backend, path, line, col, workspacePath, '');
  }
  if (isHTMLFile(path)) {
    const threadId = origin.closest<HTMLElement>('[data-thread-id]')?.dataset.threadId;
    return openFilePreview(backend, path, workspacePath, threadId);
  }
  if (!hasScope('files:read', backend)) throw new Error('This device cannot read files on this computer.');
  if (isImagePath(path)) {
    const { openImageFile } = await import('./openImageFile');
    return openImageFile(file, origin);
  }
  const paneId = origin.closest<HTMLElement>('[data-pane-id]')?.dataset.paneId;
  if (!paneId) throw new Error('Open this file from its workspace thread.');
  const { showWorkspaceFile } = await import('./workspaceFile');
  if (origin.isConnected) showWorkspaceFile(paneId, file);
}
