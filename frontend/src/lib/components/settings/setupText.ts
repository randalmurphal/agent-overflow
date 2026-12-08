// How the computer setup steps word what a destination answered. The
// destination sends stable codes; these sentences name it from this
// window's side, so a "this computer" written there never reaches the page.
import type { InstalledToolsRefresh } from '../../stores/bindings';
import type { SetupCloneResult } from '../../stores/computerSetup.svelte';
import { PROVIDER_DEFINITIONS, type ProviderID } from '../../providers/catalog';

/** The forge, its CLI and its host, read from a `forge:host:id` repository ID. */
function forgeOf(repositoryID: string): { cli: string; host: string } {
  const [forge = '', host = ''] = repositoryID.split(':');
  return { cli: forge === 'gitlab' ? 'glab' : 'gh', host: host || 'the forge' };
}

/** One repository's outcome, worded for the person setting `destination` up. */
export function cloneResultText(row: SetupCloneResult, destination: string): string {
  const { cli, host } = forgeOf(row.repositoryID);
  const where = row.path ? ` at ${row.path}` : '';
  switch (row.status) {
    case 'cloned': return `Cloned${where}.`;
    case 'registered': return `Added the existing checkout${where}.`;
    case 'already_registered': return `Already a project on ${destination}.`;
  }
  switch (row.reason) {
    case 'stopped': return 'Not cloned: the run was stopped.';
    case 'no_identity': return 'It has no verified GitHub or GitLab identity.';
    case 'unsupported_forge':
      return `${destination} does not know ${host} as a GitHub or GitLab host. Sign in to it there with ${cli} (${cli} auth login --hostname ${host}), then use Refresh installed tools.`;
    case 'forge_not_signed_in':
      return `${destination} is not signed in to ${host} with ${cli}, or Git there has no credential helper for it. Run ${cli} auth login${cli === 'gh' ? ' and gh auth setup-git' : ''} there, then use Refresh installed tools.`;
    case 'not_found':
      return `The ${cli} sign-in on ${destination} cannot see this repository on ${host}. Sign in there with an account that has access.`;
    case 'forge_unavailable': return `${destination} could not reach ${host}. Try again later.`;
    case 'clone_failed':
      return `Git could not clone it on ${destination}. Check its ${cli} sign-in and network, then try again.${row.message ? ` Detail from ${destination}: ${row.message}` : ''}`;
    case 'parent_changed': return `The folder on ${destination} was moved or replaced during the clone, so nothing was cloned into it. Choose the folder again.`;
    case 'identity_mismatch': return 'What was cloned is not the selected repository, so it was removed.';
    case 'identity_unverified': return `${destination} could not confirm what it cloned is the selected repository, so it was removed. Check its ${cli} sign-in and try again.`;
    case 'address_rewritten': return `A Git address rule on ${destination} (url.insteadOf) would send the clone elsewhere, so it was not cloned.`;
    case 'exists_unrelated': return `${row.path || 'That folder'} on ${destination} already holds something else. Choose another folder.`;
    case 'exists_ambiguous': return `${row.path || 'That folder'} on ${destination} could not be checked. Choose another folder or try again.`;
    case 'archived_project': return `${destination} has it as an archived project. Restore it there.`;
    case 'invalid_directory': return `Its folder name cannot be used on ${destination}. Choose another folder.`;
    case 'register_failed': return `Cloned${where}, but ${destination} could not add it as a project. Clone it again to add it.`;
  }
  return row.message || 'It could not be cloned.';
}

/** One sentence per part of a tools refresh on `destination`: its PATH, its providers, its browser. */
export function refreshedToolsText(result: InstalledToolsRefresh, destination: string): string {
  const parts: string[] = [];
  if (result.pathRefreshed) {
    const added = result.addedPathEntries;
    parts.push(added > 0
      ? `Found ${added} new ${added === 1 ? 'folder' : 'folders'} on the shell PATH.`
      : result.pathChanged ? 'The shell PATH changed.' : 'The shell PATH is unchanged.');
  } else if (result.pathProblem === 'not_synced') {
    parts.push(`${destination} did not read its login shell at startup, so its PATH was not refreshed.`);
  } else {
    parts.push(`Could not read the login shell on ${destination}, so it keeps its previous PATH.`);
  }
  const ready = (result.providers ?? [])
    .filter((item) => item.status === 'ready')
    .map((item) => PROVIDER_DEFINITIONS[item.provider as ProviderID]?.label ?? item.provider);
  parts.push(ready.length ? `Ready: ${ready.join(', ')}.` : 'No provider tools found.');
  if (result.browserRetried) {
    parts.push(result.browserAvailable
      ? 'Browser tools are now available.'
      : `Browser tools are still unavailable${result.browserError ? ` (${result.browserError.replace(/\.$/, '')})` : ''}.`);
  }
  return parts.join(' ');
}
