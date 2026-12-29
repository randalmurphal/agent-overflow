import type { ThreadPane } from '../../stores/thread.svelte';
import { openDraftThreadForProject } from '../../stores/threadCreation.svelte';
import { addErrorToast } from '../../stores/toast.svelte';
import { isModClick } from '../../utils/modClick';
import { userFacingError } from '../../utils/userFacingError';

export interface ProjectNewThreadOptions {
  openInNewPane?: boolean;
}

export type ProjectNewThreadHandler = (
  projectId: string,
  options?: ProjectNewThreadOptions,
) => void | Promise<void>;

export function shouldOpenProjectThreadInNewPane(event: MouseEvent): boolean {
  return isModClick(event);
}

/** Opens a chat draft in the project: a row's "+" and the menus' New Thread. */
export async function newThreadInProject(
  pane: ThreadPane | null,
  projectId: string,
  options: ProjectNewThreadOptions = {},
): Promise<void> {
  try {
    await openDraftThreadForProject({
      projectId,
      targetPane: pane,
      openInNewPane: options.openInNewPane ?? false,
    });
  } catch (err) {
    addErrorToast(userFacingError(err), err);
  }
}

/**
 * Create a terminal thread for a project (the compact project menu's New
 * Terminal) or, when `projectId` is omitted, a standalone "home" terminal
 * (the global `+terminal`). Unlike new chat threads there is no `openInNewPane` option:
 * terminals always open in a fresh pane, so the gesture carries no modifier
 * meaning.
 */
export type ProjectNewTerminalHandler = (projectId?: string) => void | Promise<void>;
