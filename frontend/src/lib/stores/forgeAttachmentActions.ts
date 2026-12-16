import { SaveForgeAttachment } from './bindings';
import { addErrorToast, addToast } from './toast.svelte';
import { withBackendTarget } from '../transport/backends';
import { errString } from '../utils/errors';
import { prReferenceWire } from '../utils/prReference';
import { fileSaveAction } from '../utils/fileSaveAction';
import { acquirePaintedForgeAttachment, fetchForgeAttachmentBytes } from './forgeAttachmentCache';
import {
  forgeAttachmentName,
  type ParsedForgeAttachmentHref,
} from '../utils/forgeAttachments';

export async function openForgeAttachment(parsed: ParsedForgeAttachmentHref): Promise<void> {
  if (fileSaveAction(parsed.backend) === 'save-here') {
    await saveOnOwningComputer(parsed);
    return;
  }
  await downloadForgeAttachment(parsed);
}

async function saveOnOwningComputer(parsed: ParsedForgeAttachmentHref): Promise<void> {
  try {
    const path = await withBackendTarget(parsed.backend, () =>
      SaveForgeAttachment(prReferenceWire(parsed.pr), parsed.href),
    );
    addToast('success', `Saved to ${path}`);
  } catch (err) {
    addErrorToast(errString(err), err);
  }
}

async function downloadForgeAttachment(parsed: ParsedForgeAttachmentHref): Promise<void> {
  // The bytes the page already holds, which are the attachment itself unless
  // the timeline painted an image from a display-size derivative.
  const handle = acquirePaintedForgeAttachment(parsed.backend, parsed.pr, parsed.href);
  try {
    const resolved = await handle.value;
    if (typeof document === 'undefined') return;
    const filename = resolved.filename || forgeAttachmentName(parsed.pr, parsed.href);
    const { saveViewerBlob } = await import('./viewerDownload');
    await saveViewerBlob(resolved.derived
      ? await fetchForgeAttachmentBytes(parsed.backend, parsed.pr, parsed.href, 0)
      : resolved.blob, filename);
  } catch (err) {
    addErrorToast(errString(err), err);
  } finally {
    handle.release();
  }
}
