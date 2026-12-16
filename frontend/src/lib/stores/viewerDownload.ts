import { isNativeShell } from '../native/platform';
import { isWebviewHosted } from '../transport/pageHost';
import { saveDesktopDownload } from '../transport/attachmentTransfer';
import { downloadBlob } from '../utils/blobDownload';
import { saveAndroidFile } from './saveAndroidFile';
import { addToast } from './toast.svelte';

export async function saveViewerBlob(blob: Blob, filename: string): Promise<void> {
  if (isNativeShell()) {
    await saveAndroidFile(blob, filename);
  } else if (isWebviewHosted()) {
    const path = await saveDesktopDownload(blob, filename);
    addToast('success', `Saved to ${path}`);
  } else {
    downloadBlob(blob, filename);
  }
}
