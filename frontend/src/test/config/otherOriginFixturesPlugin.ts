// Serves `src/test/fixtures/images/*` on a second IPv4 loopback origin
// (`127.0.0.1:<ephemeral>`) for real-browser tests that assert an authored
// image loads from another origin while the page's own origin is refused.
//
// Flipping `127.0.0.1` to `localhost` on Vitest's own port collides on macOS
// whenever another process (such as Agent Overflow itself) listens on `[::1]`
// at that same port: `localhost` resolves to `::1` first and hits the wrong
// server. A dedicated `127.0.0.1:0` listener avoids IPv6 and port collisions.
import { createServer, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import type { Plugin } from 'vite';

const ORIGIN_ENDPOINT = '/__ao-other-origin';
const IMAGE_PREFIX = '/src/test/fixtures/images/';

export function otherOriginFixturesPlugin(): Plugin {
  return {
    name: 'agent-overflow-other-origin-fixtures',
    configureServer(server) {
      let fixtureServer: Server | null = null;
      let originPromise: Promise<string> | null = null;

      const ensureOrigin = (): Promise<string> => {
        originPromise ??= new Promise<string>((resolveOrigin, rejectOrigin) => {
          const srv = createServer((req, res) => {
            const urlPath = (req.url ?? '').split('?')[0] ?? '';
            if (req.method !== 'GET' || !urlPath.startsWith(IMAGE_PREFIX)) {
              res.writeHead(404).end();
              return;
            }
            res.setHeader('Access-Control-Allow-Origin', '*');
            server.middlewares(req, res, () => {
              if (!res.writableEnded) res.writeHead(404).end();
            });
          });
          srv.once('error', rejectOrigin);
          srv.listen(0, '127.0.0.1', () => {
            fixtureServer = srv;
            const addr = srv.address() as AddressInfo;
            resolveOrigin(`http://127.0.0.1:${addr.port}`);
          });
        });
        return originPromise;
      };

      server.httpServer?.once('close', () => {
        fixtureServer?.close();
        fixtureServer = null;
      });

      server.middlewares.use((req, res, next) => {
        const urlPath = (req.url ?? '').split('?')[0];
        if (urlPath !== ORIGIN_ENDPOINT) {
          next();
          return;
        }
        void ensureOrigin().then(
          (origin) => {
            res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8', 'Cache-Control': 'no-store' });
            res.end(origin);
          },
          (err) => {
            res.writeHead(500, { 'Content-Type': 'text/plain; charset=utf-8' });
            res.end(String(err));
          },
        );
      });
    },
  };
}
