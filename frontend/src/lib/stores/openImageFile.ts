import { fullSizeMaxWidth } from './imageTiers';
import { localImageMenuTag } from '../utils/imageMenuTags';
import { buildLocalImageHref } from '../utils/pathLinkExtension';
import { imageLightbox, openImageLightbox } from './imageLightbox.svelte';
import { localMarkdownImageSource } from './markdownImageSource';
import type { FileLocation } from '../types/fileLocation';

export async function openImageFile(file: FileLocation, origin: Element): Promise<void> {
  const { backend, path, workspacePath } = file;
  const href = buildLocalImageHref(path, workspacePath);
  const source = localMarkdownImageSource(backend, file, localImageMenuTag({ backend, href, alt: '' }));
  const previous = imageLightbox();
  const handle = source.acquire(fullSizeMaxWidth());
  let retained = false;
  try {
    const value = await handle.value;
    if (imageLightbox() !== previous || !origin.isConnected) return;
    openImageLightbox({
      images: [{ id: source.key, filename: source.filename, mimeType: value.mimeType,
        url: value.url, width: value.fluid ? 0 : value.width, height: value.fluid ? 0 : value.height,
        originalBytes: value.originalBytes, menuTag: source.menuTag }],
      index: 0, dispose: () => handle.release(),
    });
    retained = true;
    return;
  } finally {
    if (!retained) handle.release();
  }
}
