import { certificatePin } from '../native/networkTrust';
import { PinnedSocket } from '../native/networkSocket';
import { pairedComputerSocketRoute } from './deviceSession';
import { HOME_BACKEND, type BackendKey } from './backendKey';
import { createLifetime } from '../utils/lifetime';

export function createNetworkSocket(url: string, backend: BackendKey = HOME_BACKEND): WebSocket | PinnedSocket {
  const route = pairedComputerSocketRoute(backend, url);
  const pin = route ? route.pin : certificatePin(url);
  const target = route?.url ?? url;
  const socket = pin ? new PinnedSocket(target, pin) : new globalThis.WebSocket(target);
  if (route) {
    // Reports the route's failure until the socket closes.
    const life = createLifetime();
    life.listen(socket, 'error', route.failed);
    life.listen(socket, 'close', (event) => {
      life.dispose();
      if (!event.wasClean) route.failed();
    });
  }
  return socket;
}
