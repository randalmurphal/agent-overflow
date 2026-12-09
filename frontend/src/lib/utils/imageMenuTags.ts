// The DOM tags that let the one delegated image menu (`ImageMenuHost.svelte`)
// find the image it opens on, and reading a tag back. The attribute names
// live here only; what the menu's actions do is `stores/imageMenuActions.ts`.

import type { BackendKey } from '../transport/backendKey';
import { parseForgeAttachmentHref, type ParsedForgeAttachmentHref } from './forgeAttachments';
import { parseLocalImageHref } from './pathLinkExtension';
import { parseRepositoryImageHref, type RepositoryImageClaim } from './repositoryImageHref';

export type LocalMenuImage = {
  kind: 'local';
  /** The computer the file is read from: the thread's. */
  backend: BackendKey;
  path: string;
  workspacePath: string;
  /** The reference as the agent wrote it; '' when the parse kept none. */
  sourceHref: string;
  alt: string;
};

export type ImageMenuTarget =
  | { kind: 'attachment'; threadId: string; attachmentId: string; filename: string }
  | { kind: 'forge'; attachment: ParsedForgeAttachmentHref }
  | LocalMenuImage
  | { kind: 'repository'; image: RepositoryImageClaim };

const KIND = 'data-image-menu';
const THREAD = 'data-image-menu-thread';
const ID = 'data-image-menu-id';
const FILENAME = 'data-image-menu-filename';
const HREF = 'data-image-menu-href';
const BACKEND = 'data-image-menu-backend';
const ALT = 'data-image-menu-alt';

/** Attributes marking an element as one thread image attachment. */
export function attachmentImageMenuTag(attachment: {
  threadId: string;
  id: string;
  filename: string;
}): Record<string, string> {
  return {
    [KIND]: 'attachment',
    [ID]: attachment.id,
    [THREAD]: attachment.threadId,
    [FILENAME]: attachment.filename,
  };
}

/** Attributes marking an element as one forge image, by its app href. */
export function forgeImageMenuTag(href: string): Record<string, string> {
  return { [KIND]: 'forge', [HREF]: href };
}

/**
 * Attributes marking an element as one local image: the app href the parse
 * built (`buildLocalImageHref`), the computer it is read from and its alt
 * text.
 */
export function localImageMenuTag(image: {
  backend: BackendKey;
  href: string;
  alt: string;
}): Record<string, string> {
  return { [KIND]: 'local', [BACKEND]: image.backend, [HREF]: image.href, [ALT]: image.alt };
}

/** Attributes marking an element as one repository image, by its app href. */
export function repositoryImageMenuTag(href: string): Record<string, string> {
  return { [KIND]: 'repository', [HREF]: href };
}

/** The image `target` belongs to, or null. */
export function taggedMenuImage(
  target: EventTarget | null,
): { element: HTMLElement; target: ImageMenuTarget } | null {
  if (!(target instanceof Element)) return null;
  const element = target.closest<HTMLElement>(`[${KIND}]`);
  if (!element) return null;
  const kind = element.getAttribute(KIND);
  if (kind === 'forge') {
    const attachment = parseForgeAttachmentHref(element.getAttribute(HREF));
    return attachment ? { element, target: { kind: 'forge', attachment } } : null;
  }
  if (kind === 'repository') {
    const image = parseRepositoryImageHref(element.getAttribute(HREF));
    return image?.state === 'found' ? { element, target: { kind: 'repository', image } } : null;
  }
  if (kind === 'local') {
    const local = parseLocalImageHref(element.getAttribute(HREF));
    // HOME is the empty key, so only an absent attribute is no computer.
    const backend = element.getAttribute(BACKEND);
    if (!local || backend === null) return null;
    return {
      element,
      target: {
        kind: 'local',
        backend,
        path: local.path,
        workspacePath: local.workspacePath,
        sourceHref: local.sourceHref,
        alt: element.getAttribute(ALT) ?? '',
      },
    };
  }
  if (kind !== 'attachment') return null;
  const attachmentId = element.getAttribute(ID) ?? '';
  const threadId = element.getAttribute(THREAD) ?? '';
  if (!attachmentId || !threadId) return null;
  return {
    element,
    target: {
      kind: 'attachment',
      threadId,
      attachmentId,
      filename: element.getAttribute(FILENAME) ?? '',
    },
  };
}
