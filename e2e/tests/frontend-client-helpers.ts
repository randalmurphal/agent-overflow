import { createInterface } from 'node:readline';
import { fileURLToPath } from 'node:url';
import type { Page } from '@playwright/test';
import { productBinary, spawnProduct } from '../src/product-process.js';
import { launchStep, processDiagnostics } from '../src/harness-launch-step.js';

const FRONTEND_STARTUP_MS = 10_000;

/** Owns only a frontend controller. Both execution hosts are independent
 * harness processes, so stopping either cannot stop this screen. */
export async function launchFrontendClient(profiles: string, config: string, computer: string, port = 0) {
  const child = spawnProduct(productBinary('ao-frontendclient-test'), [], {
    stdio: ['pipe', 'pipe', 'pipe'], memoryLimitBytes: 512 * 1024 * 1024,
    env: { AO_TEST_FRONTEND_FIXTURE: '1', AO_TEST_FRONTEND_PROFILES: profiles,
      AO_TEST_FRONTEND_CONFIG: config, AO_TEST_FRONTEND_COMPUTER: computer, AO_TEST_FRONTEND_PORT: String(port),
      AO_TEST_FRONTEND_ASSETS: fileURLToPath(new URL('../../frontend/dist', import.meta.url)) },
  });
  const lines = createInterface({ input: child.stdout! });
  const iterator = lines[Symbol.asyncIterator]();
  let diagnostic = '';
  child.stderr!.on('data', (chunk: Buffer) => { diagnostic = (diagnostic + chunk.toString()).slice(-4096); });
  const exited = new Promise<void>((resolve, reject) => { child.once('exit', () => resolve()); child.once('error', reject); });
  const close = async () => {
    child.stdin?.end(); lines.close();
    if (child.exitCode !== null || child.signalCode !== null) return;
    child.kill('SIGTERM');
    const kill = setTimeout(() => child.kill('SIGKILL'), 5000);
    try { await exited; } finally { clearTimeout(kill); }
  };
  try {
    const next = await launchStep('frontend client startup line', FRONTEND_STARTUP_MS, () => Promise.race([
      iterator.next(),
      exited.then(() => { throw new Error(`Frontend exited during startup: ${diagnostic}`); }),
    ]), processDiagnostics('frontend client', child, () => diagnostic.split('\n')));
    if (next.done) throw new Error(`Frontend closed before startup: ${diagnostic}`);
    const { origin, token } = JSON.parse(next.value) as { origin: string; token: string };
    return {
      origin,
      /** The controller's last stderr, where its device client logs. */
      stderrLines: (): readonly string[] => diagnostic.split('\n'),
      async open(page: Page): Promise<void> {
        const response = await fetch(`${origin}/pageurl`, { headers: { Authorization: `Bearer ${token}` }, signal: AbortSignal.timeout(10_000) });
        if (!response.ok) throw new Error(`Frontend page ticket failed: ${response.status}`);
        await page.goto((await response.text()).trim());
      },
      close,
    };
  } catch (error) { await close(); throw error; }
}

export interface ControllerSocketWatch {
  readonly methodNotFound: string[];
  waitForReply(method: string, methodId: number): Promise<{ result?: unknown; error?: unknown }>;
}

/** Observes the standalone frontend controller's /ws traffic for method_not_found
 * refusals and allows waiting for a specific RPC reply by method name or ID. */
export function watchControllerSocket(page: Page, origin: string): ControllerSocketWatch {
  const host = new URL(origin).host;
  const methodNotFound: string[] = [];
  const pendingByID = new Map<string, { method?: string; methodId?: number }>();
  const replies: Array<{ method?: string; methodId?: number; frame: { result?: unknown; error?: unknown } }> = [];
  const waiters: Array<{
    match: (entry: { method?: string; methodId?: number }) => boolean;
    resolve: (frame: { result?: unknown; error?: unknown }) => void;
  }> = [];

  page.on('websocket', (ws) => {
    const parsed = new URL(ws.url());
    if (parsed.host !== host || parsed.pathname !== '/ws') return;
    ws.on('framesent', ({ payload }) => {
      if (typeof payload !== 'string') return;
      try {
        const frame = JSON.parse(payload) as { type?: string; id?: string; method?: string; methodId?: number };
        if (frame.type === 'rpc' && frame.id) {
          pendingByID.set(frame.id, { method: frame.method, methodId: frame.methodId });
        }
      } catch { /* ignore non-JSON frames */ }
    });
    ws.on('framereceived', ({ payload }) => {
      if (typeof payload !== 'string') return;
      if (payload.includes('"method_not_found"')) methodNotFound.push(payload);
      try {
        const frame = JSON.parse(payload) as { type?: string; id?: string; result?: unknown; error?: unknown };
        if (frame.type !== 'rpc' || !frame.id) return;
        const sent = pendingByID.get(frame.id);
        if (!sent) return;
        pendingByID.delete(frame.id);
        const entry = { ...sent, frame: { result: frame.result, error: frame.error } };
        const waiterIndex = waiters.findIndex((w) => w.match(entry));
        if (waiterIndex >= 0) {
          const [waiter] = waiters.splice(waiterIndex, 1);
          waiter.resolve(entry.frame);
        } else {
          replies.push(entry);
        }
      } catch { /* ignore non-JSON frames */ }
    });
  });

  return {
    methodNotFound,
    waitForReply(method: string, methodId: number): Promise<{ result?: unknown; error?: unknown }> {
      const matches = (entry: { method?: string; methodId?: number }): boolean =>
        entry.method === method || entry.methodId === methodId;
      const existingIndex = replies.findIndex(matches);
      if (existingIndex >= 0) {
        const [entry] = replies.splice(existingIndex, 1);
        return Promise.resolve(entry.frame);
      }
      return new Promise((resolve) => {
        waiters.push({ match: matches, resolve });
      });
    },
  };
}
