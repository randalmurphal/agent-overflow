import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { saveViewerBlob } from './viewerDownload';

import * as platform from '../native/platform';
import * as plugins from '../native/plugins';
import * as pageHost from '../transport/pageHost';
import * as transfer from '../transport/attachmentTransfer';
import * as downloads from '../utils/blobDownload';
import * as toast from './toast.svelte';

const mocks = {
  native: false, desktop: false, save: vi.fn(), download: vi.fn(), toast: vi.fn(),
  picker: { begin: vi.fn(), write: vi.fn(), finish: vi.fn() },
};

afterEach(() => vi.restoreAllMocks());

const payload = new Blob(['A'.repeat(192 * 1024), 'end'], { type: 'text/plain' });
beforeEach(() => {
  vi.clearAllMocks();
  vi.spyOn(platform, 'isNativeShell').mockImplementation(() => mocks.native);
  vi.spyOn(pageHost, 'isWebviewHosted').mockImplementation(() => mocks.desktop);
  vi.spyOn(plugins, 'fileSavePlugin').mockResolvedValue(mocks.picker);
  vi.spyOn(transfer, 'saveDesktopDownload').mockImplementation(mocks.save);
  vi.spyOn(downloads, 'downloadBlob').mockImplementation(mocks.download);
  vi.spyOn(toast, 'addToast').mockImplementation(mocks.toast);
  mocks.native = false;
  mocks.desktop = false;
  mocks.picker.begin.mockResolvedValue({ cancelled: false });
});

it('sends a remote file to the browser or local desktop exactly once', async () => {
  await saveViewerBlob(payload, 'doc');
  expect(mocks.download).toHaveBeenCalledWith(payload, 'doc');
  expect(mocks.save).not.toHaveBeenCalled();
  mocks.desktop = true;
  mocks.save.mockResolvedValue('/Downloads/doc (2)');
  await saveViewerBlob(payload, 'doc');
  expect(mocks.save).toHaveBeenCalledWith(payload, 'doc');
  expect(mocks.toast).toHaveBeenCalledWith('success', 'Saved to /Downloads/doc (2)');
  expect(mocks.download).toHaveBeenCalledTimes(1);
});

it('writes bounded chunks to the chosen Android document and commits after the final byte', async () => {
  mocks.native = mocks.desktop = true;
  await saveViewerBlob(payload, 'doc');
  expect(mocks.picker.begin).toHaveBeenCalledWith({ name: 'doc', mime: payload.type, size: payload.size });
  const chunks = mocks.picker.write.mock.calls.map(([{ data }]) => atob(data));
  expect(chunks).toEqual(['A'.repeat(192 * 1024), 'end']);
  expect(mocks.picker.finish).toHaveBeenCalledWith({ commit: true });
  expect(mocks.save).not.toHaveBeenCalled();
});

it('leaves a cancelled picker alone and discards an incomplete document', async () => {
  mocks.native = true;
  mocks.picker.begin.mockResolvedValueOnce({ cancelled: true });
  await saveViewerBlob(payload, 'doc');
  expect(mocks.picker.finish).not.toHaveBeenCalled();
  expect(mocks.picker.write).not.toHaveBeenCalled();
  mocks.picker.write.mockRejectedValueOnce(new Error('disk full'));
  await expect(saveViewerBlob(payload, 'doc')).rejects.toThrow('disk full');
  expect(mocks.picker.finish).toHaveBeenCalledWith({ commit: false });
  expect(mocks.toast).not.toHaveBeenCalled();
});
