import { describe, expect, it, vi } from 'vitest';
import { createPairingConnector } from './pairingConnector';

describe('createPairingConnector', () => {
  it('always redials on the first post-pairing connect even if a pre-pairing socket is connected', async () => {
    let status = 'connected';
    const redialAfterPairing = vi.fn(async () => {
      status = 'connected';
    });
    const connector = createPairingConnector(async () => ({
      getStatus: () => ({ status }),
      redialAfterPairing,
    }));

    await connector.ensureConnectedOnDone();
    expect(redialAfterPairing).toHaveBeenCalledTimes(1);
  });

  it('skips a second redial onDone when the post-pairing socket is still connected', async () => {
    let status = 'disconnected';
    const onBeforeConnect = vi.fn();
    const redialAfterPairing = vi.fn(async () => {
      status = 'connected';
    });
    const connector = createPairingConnector(
      async () => ({
        getStatus: () => ({ status }),
        redialAfterPairing,
      }),
      onBeforeConnect,
    );

    await expect(connector.connect()).resolves.toBe(true);
    await connector.ensureConnectedOnDone();

    expect(redialAfterPairing).toHaveBeenCalledTimes(1);
    expect(onBeforeConnect).toHaveBeenCalledTimes(1);
  });

  it('redials again onDone if the socket dropped after the optional post-pairing connect', async () => {
    let status = 'disconnected';
    const redialAfterPairing = vi.fn(async () => {
      status = 'connected';
    });
    const connector = createPairingConnector(async () => ({
      getStatus: () => ({ status }),
      redialAfterPairing,
    }));

    await expect(connector.connect()).resolves.toBe(true);
    expect(redialAfterPairing).toHaveBeenCalledTimes(1);

    // Socket drops while the passkey offer is on screen before Done is clicked.
    status = 'reconnecting';
    await connector.ensureConnectedOnDone();
    expect(redialAfterPairing).toHaveBeenCalledTimes(2);
  });
});
