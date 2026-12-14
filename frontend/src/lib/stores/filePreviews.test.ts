import { beforeEach, describe, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';

import { grantBackendScopes, revokeBackendScopes } from '../../test/helpers/scopes';
import { stageBackend, resetStagedBackends } from '../../test/helpers/backends';
import { afterEach } from 'vitest';
import { PROTOCOL_VERSION } from '../generated/transportConstants';
import { SCOPES } from '../transport/scopes';
import { canPreviewFiles, openFilePreview } from './filePreviews';

function connect(capable = true) {
  return stageBackend({ id: 'gpu', hello: { protocolVersion: PROTOCOL_VERSION, capabilities: capable ? ['preview.files.v1'] : [] } as never });
}

describe('computer-owned HTML previews', () => {
  beforeEach(async () => {
    await grantBackendScopes('gpu', SCOPES);
  });
  afterEach(() => {
    revokeBackendScopes('gpu');
    resetStagedBackends();
  });

  it('pins identical filesystem paths to the owning computer', async () => {
    connect();
    const opened = setBindingMock('OpenExternalURL', async () => undefined);
    const url = 'https://gpu:50000/index.html?ao_preview=ticket';
    const mint = setBindingMock('MintFilePreviewURL', async () => url);
    await openFilePreview('gpu', 'index.html', '/repo');
    expect(mint).toHaveBeenCalledWith('index.html', '/repo');
    expect(opened).toHaveBeenCalledWith(url);
  });

  it('does not offer unsupported or ungranted previews', () => {
    connect(false);
    expect(canPreviewFiles('gpu')).toBe(false);
    resetStagedBackends();
    connect();
    expect(canPreviewFiles('gpu')).toBe(true);
    revokeBackendScopes('gpu');
    expect(canPreviewFiles('gpu')).toBe(false);
  });

  it('refuses an offline computer before sending', async () => {
    const mint = setBindingMock('MintFilePreviewURL', vi.fn());
    connect().setStatus('reconnecting');
    await expect(openFilePreview('gpu', 'index.html', '/repo')).rejects.toThrow('Reconnect');
    expect(mint).not.toHaveBeenCalled();
  });

  it('ignores a completed mint from a forgotten and re-paired computer', async () => {
    connect();
    const opened = setBindingMock('OpenExternalURL', async () => undefined);
    setBindingMock('MintFilePreviewURL', async () => {
      resetStagedBackends();
      connect();
      return 'https://old:50000/';
    });
    await expect(openFilePreview('gpu', 'index.html', '/repo')).rejects.toThrow('connection changed');
    expect(opened).not.toHaveBeenCalled();
  });
});
