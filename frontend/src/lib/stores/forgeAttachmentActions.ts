// What activating a forge attachment does, in one place, because the anchor
// click delegate and the inline file chip must not drift. Which of the four
// outcomes applies is `fileSaveAction`'s decision; this module only carries
// each one out and makes its result visible.

import { SaveForgeAttachment } from './bindings';
import { addErrorToast, addToast } from './toast.svelte';
import { withBackendTarget } from '../transport/backends';
import { handleExternalURL } from './externalLinks';
import { errString } from '../utils/errors';
import { prReferenceWire } from '../utils/prReference';
import { attachedBackendNameNow } from './attachedBackends.svelte';
import { fileSaveAction, savedFileMessage } from '../utils/fileSaveAction';
import { downloadBlob } from '../utils/blobDownload';
import { acquirePaintedForgeAttachment, fetchForgeAttachmentBytes } from './forgeAttachmentCache';
import {
  browserUrlForForgeAttachment,
  forgeAttachmentName,
  type ParsedForgeAttachmentHref,
} from '../utils/forgeAttachments';

export async function openForgeAttachment(parsed: ParsedForgeAttachmentHref): Promise<void> {
  const browserUrl = browserUrlForForgeAttachment(
    parsed.pr.forge,
    parsed.href,
    parsed.webBase,
    parsed.pr,
  );
  const action = fileSaveAction(parsed.backend, browserUrl);
  if (action === 'open-externally' && browserUrl) {
    await handleExternalURL(browserUrl);
    return;
  }
  if (action === 'save-here' || action === 'save-there') {
    await saveOnOwningComputer(parsed, action);
    return;
  }
  await downloadForgeAttachment(parsed);
}

async function saveOnOwningComputer(
  parsed: ParsedForgeAttachmentHref,
  action: 'save-here' | 'save-there',
): Promise<void> {
  try {
    const path = await withBackendTarget(parsed.backend, () =>
      SaveForgeAttachment(prReferenceWire(parsed.pr), parsed.href),
    );
    addToast('success', savedFileMessage(action, attachedBackendNameNow(parsed.backend) ?? parsed.backend, path));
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
    if (resolved.derived) {
      downloadBlob(await fetchForgeAttachmentBytes(parsed.backend, parsed.pr, parsed.href, 0), filename);
      return;
    }
    const anchor = document.createElement('a');
    anchor.href = resolved.url;
    anchor.download = filename;
    anchor.rel = 'noopener';
    anchor.style.display = 'none';
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
  } catch (err) {
    addErrorToast(errString(err), err);
  } finally {
    // The click has already handed the URL to the download by the time it
    // returns, so this holder's retention can go.
    handle.release();
  }
}
