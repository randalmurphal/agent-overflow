import { fileSavePlugin } from '../native/plugins';
import { bytesToBase64 } from '../utils/base64';
import { addToast } from './toast.svelte';

export async function saveAndroidFile(blob: Blob, filename: string): Promise<void> {
  const picker = await fileSavePlugin();
  if ((await picker.begin({ name: filename, mime: blob.type, size: blob.size })).cancelled) return;
  // Bound bridge messages so a large file never becomes one JS string.
  const chunk = 192 * 1024;
  let commit = false;
  try {
    for (let start = 0; start < blob.size; start += chunk) {
      const bytes = await blob.slice(start, start + chunk).arrayBuffer();
      await picker.write({ data: bytesToBase64(new Uint8Array(bytes)) });
    }
    commit = true;
  } finally {
    await picker.finish({ commit });
  }
  addToast('success', `Saved ${filename}`);
}
