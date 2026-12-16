// Single frontend boundary for the host-scoped OpenInEditor RPC. Components
// also hide or disable their affordances when the page cannot act on the host
// desktop, but keeping this check next to the binding prevents a missed UI
// guard from reaching the wire.

import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { chooseEditorHost } from './editorHost.svelte';
import { hasScope } from '../transport/scopes';
import { OpenInEditor, OpenSSHWorkspace } from './bindings';

export function openWorkspaceInEditor(backend: BackendKey, root: string, editorID: string): Promise<void> {
  return launch(backend, root, '', 0, 0, editorID);
}

export function openInEditor(
  backend: BackendKey,
  path: string,
  line: number,
  col: number,
  workspacePath: string,
  editorID: string,
): Promise<void> {
  return launch(backend, workspacePath, path, line, col, editorID);
}

async function launch(backend: BackendKey, workspace: string, file: string, line: number, col: number, editorID: string): Promise<void> {
  if (!hasScope('host')) {
    throw new Error('Opening files in an editor needs the app running on this computer.');
  }
  if (backend === HOME_BACKEND) return OpenInEditor(file || workspace, line, col, file ? workspace : '', editorID);
  const alias = await chooseEditorHost(backend);
  if (!alias) return;
  await OpenSSHWorkspace(alias, workspace, file, line, col, editorID);
}
