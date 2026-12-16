// Copy and save for the images the image menu (`ImageMenuHost.svelte`)
// opens on, and the DOM tags that let that one delegated menu find them.
//
// Four kinds of image carry the menu:
//
//   attachment  A thread's image attachment. Every surface that paints one
//               (the user message grid, the composer and editor thumbs, a
//               generated image) spreads `attachmentImageMenuTag` onto the
//               element that owns the picture; the lightbox spreads its
//               item's `menuTag`, which `attachmentPreview.svelte.ts` builds
//               with it. Both actions work on the ORIGINAL bytes from the
//               download route, never the thumbnail a tile is painted from.
//   forge       An image a PR/MR body or comment references, painted by
//               `ForgeAttachmentHost` through `forgeImageMenuTag`. The tag
//               carries the nonce-gated href the host was given, and
//               `taggedMenuImage` accepts it only through
//               `parseForgeAttachmentHref`, so text a forge wrote cannot
//               name one. Copy uses the original: the bytes the page
//               already holds when they are not a display-size derivative;
//               save is the forge attachment activation
//               (`openForgeAttachment`).
//   local       An image an agent wrote as a path, painted by
//               `StreamdownImageHost` through `localImageMenuTag`. The tag
//               carries the nonce-gated href the parse built and the
//               computer the file is read from; `taggedMenuImage` accepts
//               the href only through `parseLocalImageHref`. Copy and save
//               work on the file itself, never the timeline's display-size
//               derivative, and Copy Path and Copy Markdown give back the
//               reference as the agent wrote it.
//   repository  A file of the PR's repository a PR/MR body shows, painted by
//               `RepositoryImageHost` through `repositoryImageMenuTag`. The
//               tag carries the nonce-gated href the parse built, and
//               `taggedMenuImage` accepts it only through
//               `parseRepositoryImageHref`, and only for a found blob. Copy
//               uses the blob's original bytes, held or fetched. Save writes
//               the original to the viewing device. Copy Path gives the repository path.
//
// The tags themselves, and reading one back, are `utils/imageMenuTags.ts`.

import { SaveAttachment, SaveGitBlobImage, SaveLocalImage } from './bindings';
import type { BackendKey } from '../transport/backendKey';
import { addErrorToast, addToast } from './toast.svelte';
import { fetchAttachmentBytes } from '../transport/attachmentTransfer';
import { requireEntityBackend, withBackendTarget } from '../transport/backends';
import { resolveThreadBackend } from '../transport/entityIndex';
import { scopeGrant, type ScopeGrant } from '../transport/scopes';
import { copyToClipboard } from '../utils/clipboard';
import { errString } from '../utils/errors';
import { fileSaveAction } from '../utils/fileSaveAction';
import { openForgeAttachment } from './forgeAttachmentActions';
import { acquirePaintedForgeAttachment, fetchForgeAttachmentBytes } from './forgeAttachmentCache';
import { type ParsedForgeAttachmentHref } from '../utils/forgeAttachments';
import { fullSizeMaxWidth } from './imageTiers';
import { fetchLocalImageBytes } from './localImageCache';
import { pathBasename } from '../utils/pathDisplay';
import type { ImageMenuTarget, LocalMenuImage } from '../utils/imageMenuTags';
import { asPng, writePngToClipboard } from '../utils/pngClipboard';
import type { RepositoryImageClaim } from '../utils/repositoryImageHref';
import { acquirePaintedRepositoryImage, fetchRepositoryImageBytes, repositoryImageWorkspace } from './repositoryImages';

/**
 * Put the image on the clipboard as PNG. Resolves once the clipboard holds
 * it; throws a toast-ready message otherwise. Call it directly from the
 * click: the clipboard write is reached before anything is awaited
 * (`pngClipboard.ts` note 2).
 */
export function copyMenuImage(target: ImageMenuTarget): Promise<void> {
  const original = target.kind === 'forge'
    ? () => heldForgeImage(target.attachment)
    : target.kind === 'repository'
      ? () => heldRepositoryImage(target.image)
      : target.kind === 'local'
      ? () => fetchLocalImageBytes(target.backend, target.path, target.workspacePath, fullSizeMaxWidth())
        : () => fetchAttachmentBytes(target.threadId, target.attachmentId);
  return writePngToClipboard(async () => asPng(await original()), 'Could not copy the image');
}

/** The reference Copy Path puts on the clipboard: as the agent wrote it. */
export function localImagePathText(image: LocalMenuImage): string {
  return image.sourceHref || image.path;
}

/**
 * The image reference Copy Markdown puts on the clipboard, as CommonMark
 * that parses back to the same image: brackets and backslashes in the alt
 * are escaped, and a destination with whitespace, parentheses or angle
 * brackets is written in angle brackets, where only `<` and `>` need
 * escaping. A plain path is copied as the agent wrote it.
 */
export function localImageMarkdownText(image: LocalMenuImage): string {
  const alt = image.alt.replace(/[\\[\]]/g, (char) => `\\${char}`);
  return `![${alt}](${markdownDestination(localImagePathText(image))})`;
}

function markdownDestination(destination: string): string {
  // eslint-disable-next-line no-control-regex -- a bare destination may not hold control characters.
  if (destination !== '' && !/[\s()<>\u0000-\u001f]/.test(destination)) return destination;
  return `<${destination.replace(/[<>]/g, (char) => `\\${char}`)}>`;
}

/**
 * Copy Path and Copy Markdown. The clipboard write is reached before
 * anything is awaited, inside the click; the outcome is a toast, and a
 * refused write is recorded by `copyToClipboard`.
 */
export function copyLocalImagePath(image: LocalMenuImage): Promise<void> {
  return copyText(localImagePathText(image), 'Path');
}

/** Copy Path on a repository image: the repository path the claim names. */
export function copyRepositoryImagePath(image: RepositoryImageClaim): Promise<void> {
  return copyText(image.path, 'Path');
}

export function copyLocalImageMarkdown(image: LocalMenuImage): Promise<void> {
  return copyText(localImageMarkdownText(image), 'Markdown');
}

async function copyText(text: string, what: 'Path' | 'Markdown'): Promise<void> {
  if (await copyToClipboard(text)) {
    addToast('success', `${what} copied`);
  } else {
    addToast('error', `Could not copy the ${what.toLowerCase()}`);
  }
}

// The forge image's original bytes: the ones the page painted it from when
// those are the original, under a claim of this copy's own so the cache
// cannot evict them mid-read, else a fetch of the original behind the
// display-size derivative.
async function heldForgeImage(attachment: ParsedForgeAttachmentHref): Promise<Blob> {
  const handle = acquirePaintedForgeAttachment(attachment.backend, attachment.pr, attachment.href);
  try {
    const resolved = await handle.value;
    if (resolved.kind !== 'image') throw new Error('this attachment is not an image');
    if (!resolved.derived) return resolved.blob;
  } finally {
    handle.release();
  }
  return await fetchForgeAttachmentBytes(attachment.backend, attachment.pr, attachment.href, fullSizeMaxWidth());
}

// The repository image's original bytes, as `heldForgeImage` reads a forge
// image's: the painted ones when they are not a derivative, else a fetch.
async function heldRepositoryImage(image: RepositoryImageClaim): Promise<Blob> {
  const handle = acquirePaintedRepositoryImage(image);
  try {
    const resolved = await handle.value;
    if (!resolved.derived) return resolved.blob;
  } finally {
    handle.release();
  }
  return await fetchRepositoryImageBytes(image, fullSizeMaxWidth());
}

function saveBackend(target: ImageMenuTarget): BackendKey | null {
  if (target.kind === 'forge') return target.attachment.backend;
  if (target.kind === 'local') return target.backend;
  if (target.kind === 'repository') return target.image.backend;
  try {
    return requireEntityBackend(resolveThreadBackend(target.threadId));
  } catch {
    return null;
  }
}

export function saveMenuImageGrant(target: ImageMenuTarget): ScopeGrant {
  const backend = saveBackend(target);
  if (backend === null || fileSaveAction(backend) === 'download') return 'granted';
  return scopeGrant(SAVE_SCOPE[target.kind], backend);
}

const SAVE_SCOPE = {
  attachment: 'attachments:write',
  forge: 'git:operate',
  local: 'attachments:write',
  repository: 'attachments:write',
} as const;

export async function saveMenuImage(target: ImageMenuTarget): Promise<void> {
  if (target.kind === 'forge') {
    await openForgeAttachment(target.attachment);
    return;
  }
  if (target.kind === 'local') {
    await saveLocalImage(target);
    return;
  }
  if (target.kind === 'repository') {
    await saveRepositoryImage(target.image);
    return;
  }
  try {
    const backend = requireEntityBackend(resolveThreadBackend(target.threadId));
    const action = fileSaveAction(backend);
    if (action === 'save-here') {
      const path = await withBackendTarget(backend, () => SaveAttachment(target.threadId, target.attachmentId));
      addToast('success', `Saved to ${path}`);
      return;
    }
    const blob = await fetchAttachmentBytes(target.threadId, target.attachmentId);
    const { saveViewerBlob } = await import('./viewerDownload');
    await saveViewerBlob(blob, downloadName(target.filename, blob.type));
  } catch (err) {
    addErrorToast(errString(err), err);
  }
}

async function saveLocalImage(image: LocalMenuImage): Promise<void> {
  try {
    const action = fileSaveAction(image.backend);
    if (action === 'save-here') {
      const path = await withBackendTarget(image.backend, () => SaveLocalImage(image.path, image.workspacePath));
      addToast('success', `Saved to ${path}`);
      return;
    }
    const blob = await fetchLocalImageBytes(image.backend, image.path, image.workspacePath, 0);
    const { saveViewerBlob } = await import('./viewerDownload');
    await saveViewerBlob(blob, downloadName(pathBasename(image.path), blob.type));
  } catch (err) {
    addErrorToast(errString(err), err);
  }
}

async function saveRepositoryImage(image: RepositoryImageClaim): Promise<void> {
  try {
    const action = fileSaveAction(image.backend);
    const name = pathBasename(image.path) || image.path;
    if (action === 'save-here') {
      const workspace = repositoryImageWorkspace(image);
      const path = await withBackendTarget(image.backend, () => SaveGitBlobImage(workspace, image.oid, name));
      addToast('success', `Saved to ${path}`);
      return;
    }
    const blob = await fetchRepositoryImageBytes(image, 0);
    const { saveViewerBlob } = await import('./viewerDownload');
    await saveViewerBlob(blob, downloadName(name, blob.type));
  } catch (err) {
    addErrorToast(errString(err), err);
  }
}

const IMAGE_EXTENSIONS: Record<string, string> = {
  'image/png': '.png',
  'image/jpeg': '.jpg',
  'image/jpg': '.jpg',
  'image/webp': '.webp',
  'image/gif': '.gif',
};

/**
 * The name a browser download is saved under: the attachment's filename,
 * given the extension its bytes call for when it has none. The store
 * requires a filename, but a message row without one names the image by
 * its id (`userMessageMeta.ts`), and a name with no extension would open
 * as an unknown file.
 */
export function downloadName(filename: string, mimeType: string): string {
  const name = filename.trim() || 'image';
  if (/\.[A-Za-z0-9]{1,5}$/.test(name)) return name;
  return name + (IMAGE_EXTENSIONS[mimeType.toLowerCase()] ?? '');
}
