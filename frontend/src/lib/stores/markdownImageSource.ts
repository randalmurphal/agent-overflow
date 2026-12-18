// A Markdown image has one cache identity. Some sources can serve a
// display tier and provide a separate original for the lightbox. Others
// only serve the original and need no measurement before acquisition.

import type { BackendKey } from '../transport/backendKey';
import {
  acquireForgeAttachment,
  fetchForgeAttachmentBytes,
  forgeAttachmentCacheKey,
} from './forgeAttachmentCache';
import { forgeAttachmentName, type ParsedForgeAttachmentHref } from '../utils/forgeAttachments';
import { acquireLocalImage, fetchLocalImageBytes, localImageCacheKey } from './localImageCache';
import type { ImageSize, MediaBytes, MediaHandle } from '../utils/mediaBlobCache';
import { pathBasename } from '../utils/pathDisplay';

/**
 * An image token a host extension claimed inside link text
 * (`forgeAttachmentExtension.ts`, `pathLinkExtension.ts`) carries
 * `inLink: true`. The author's link is then its one control: the host
 * renders no anchor, button, player or lightbox of its own, and a click
 * follows the link.
 */
export const claimedInLink = (token: object): boolean => (token as { inLink?: unknown }).inLink === true;

export interface MarkdownImageVariant extends MediaBytes, ImageSize {
  originalWidth: number;
  originalHeight: number;
  originalBytes: number;
  derived: boolean;
}

export type MarkdownImageSource = {
  key: string;
  filename: string;
  menuTag: Record<string, string>;
} & (
  | {
      tiered: true;
      acquire(tier: number): MediaHandle<MarkdownImageVariant>;
      original(signal: AbortSignal, maxWidth: number): Promise<Blob>;
    }
  | {
      tiered: false;
      acquire(): MediaHandle<MarkdownImageVariant>;
    }
);

/** A local image on `backend`, the thread's computer. */
export function localMarkdownImageSource(
  backend: BackendKey,
  image: { path: string; workspacePath: string },
  menuTag: Record<string, string>,
): MarkdownImageSource {
  const { path, workspacePath } = image;
  return {
    key: localImageCacheKey(backend, path, workspacePath),
    filename: pathBasename(path) || path,
    tiered: true,
    acquire: (tier) => acquireLocalImage(backend, path, workspacePath, tier),
    original: (signal, maxWidth) => fetchLocalImageBytes(backend, path, workspacePath, maxWidth, signal),
    menuTag,
  };
}

/** A forge image, resolved on the computer that owns the PR. */
export function forgeMarkdownImageSource(
  attachment: ParsedForgeAttachmentHref,
  menuTag: Record<string, string>,
): MarkdownImageSource {
  const { backend, pr, href } = attachment;
  return {
    key: forgeAttachmentCacheKey(backend, pr, href),
    filename: forgeAttachmentName(pr, href) || 'attachment',
    tiered: true,
    acquire: (tier) => acquireForgeAttachment(backend, pr, href, tier),
    original: (signal, maxWidth) => fetchForgeAttachmentBytes(backend, pr, href, maxWidth, signal),
    menuTag,
  };
}
