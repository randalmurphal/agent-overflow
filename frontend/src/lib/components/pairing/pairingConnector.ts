export interface PairingSocketClient {
  getStatus(): { status: string };
  redialAfterPairing(): Promise<void>;
}

export interface PairingConnector {
  connect(): Promise<boolean>;
  ensureConnectedOnDone(): Promise<void>;
}

/**
 * Coordinates the post-pairing socket redial between the optional passkey
 * enrollment offer (`connect`) and the final handoff (`ensureConnectedOnDone`).
 *
 * The first post-pairing connect always redials even when a pre-pairing
 * loopback socket is already `'connected'`. Once a post-pairing redial has
 * succeeded, a subsequent handoff skips redialing only if the socket is still
 * live; if it dropped in the meantime, it redials again.
 */
export function createPairingConnector(
  resolveClient: () => Promise<PairingSocketClient | undefined>,
  onBeforeConnect?: () => Promise<void> | void,
): PairingConnector {
  let redialedAfterPair = false;
  const isConnected = (client: PairingSocketClient | undefined): boolean =>
    client?.getStatus().status === 'connected';

  const connect = async (): Promise<boolean> => {
    await onBeforeConnect?.();
    const client = await resolveClient();
    if (redialedAfterPair && isConnected(client)) return true;
    await client?.redialAfterPairing();
    const connected = isConnected(client);
    if (connected) redialedAfterPair = true;
    return connected;
  };

  const ensureConnectedOnDone = async (): Promise<void> => {
    if (redialedAfterPair && isConnected(await resolveClient())) return;
    await connect();
  };

  return { connect, ensureConnectedOnDone };
}
