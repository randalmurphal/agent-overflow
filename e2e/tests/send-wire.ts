import type { Page } from '@playwright/test';
import { expect } from './base-test.js';

export const SEND_WITH_OPTIONS = 3632185196;

// Hold just the first outbound send. The host still sees any later
// sends, so a duplicate can't silently replace the captured message.
export async function holdNextSend(page: Page) {
  let forward: (() => void) | undefined;
  await page.routeWebSocket(/\/ws(?:\?|$)/, socket => {
    const server = socket.connectToServer();
    socket.onMessage(message => {
      const frame = JSON.parse(String(message));
      if (!forward && frame.type === 'rpc' && frame.methodId === SEND_WITH_OPTIONS) {
        forward = () => server.send(message);
      } else server.send(message);
    });
    server.onMessage(message => socket.send(message));
  });
  return {
    async wait() {
      await expect.poll(() => forward !== undefined).toBe(true);
    },
    release() {
      if (!forward) throw new Error('No outbound send is waiting');
      forward();
    },
  };
}
