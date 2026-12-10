import { errString } from '../utils/errors';
import { truncateEnd } from '../utils/truncate';
/** Credential-free alternatives to one paired computer. Mirror
 * internal/computerroute; a valid origin still needs identity verification. */
export interface ComputerRoute { endpoint: string; certFingerprint?: string }
export const MAX_COMPUTER_ROUTES = 4;
const PIN = /^sha256:[0-9a-f]{64}$/;

function hasControlOrSpace(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    if (value.charCodeAt(i) <= 0x20) return true;
  }
  return false;
}

function hasNonAscii(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    if (value.charCodeAt(i) > 0x7f) return true;
  }
  return false;
}

function normalizeComputerRoute(value: unknown): ComputerRoute | null {
  if (!value || typeof value !== 'object') return null;
  const route = value as Record<string, unknown>;
  if (typeof route.endpoint !== 'string' || route.endpoint.length > 2048 || route.endpoint.includes('\\')) return null;
  const text = route.endpoint.trim();
  // Validate the raw origin before URL can erase tabs or normalize /a/.. .
  if (!/^https:\/\/[^/?#]+\/?$/.test(text) || hasControlOrSpace(text)) return null;
  try {
    const url = new URL(text);
    if (!url.hostname || url.username || url.password || url.pathname !== '/' || text.includes('?') || text.includes('#')) return null;
    const authority = text.slice('https://'.length).split('/')[0];
    if (authority.endsWith(':') || url.port === '0' || hasNonAscii(authority)) return null;
    if (!url.hostname.startsWith('[') && (url.hostname.length > 253 || url.hostname.split('.').some((label) => !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label)))) return null;
    if (route.certFingerprint !== undefined && route.certFingerprint !== '' && (typeof route.certFingerprint !== 'string' || !PIN.test(route.certFingerprint))) return null;
    return { endpoint: url.origin, ...(route.certFingerprint ? { certFingerprint: route.certFingerprint as string } : {}) };
  } catch { return null; }
}

export function mergeComputerRoutes(previous: readonly ComputerRoute[], advertised: unknown): ComputerRoute[] {
  const result: ComputerRoute[] = [];
  for (const source of [Array.isArray(advertised) ? advertised : [], previous]) {
    for (const value of source.slice(0, MAX_COMPUTER_ROUTES * 8)) {
      const route = normalizeComputerRoute(value);
      if (route && !result.some((held) => held.endpoint === route.endpoint)) result.push(route);
      if (result.length === MAX_COMPUTER_ROUTES) return result;
    }
  }
  return result;
}

/** Explicit address repair reuses a saved private pin or WebPKI for the same
 * hostname. A new public domain cannot prove ownership by claiming a UUID. */
export function repairComputerRouteCandidates(primary: ComputerRoute, known: readonly ComputerRoute[], endpoint: string): ComputerRoute[] {
  const target = normalizeComputerRoute({ endpoint });
  if (!target) throw new Error('Enter an HTTPS computer address without a path or sign-in link.');
  const trusted = mergeComputerRoutes([], known);
  const original = normalizeComputerRoute(primary);
  if (original && !trusted.some((route) => route.endpoint === original.endpoint)) trusted.push(original);
  const hostname = new URL(target.endpoint).hostname;
  const candidates: ComputerRoute[] = [];
  for (const route of trusted) {
    if (!route.certFingerprint && new URL(route.endpoint).hostname !== hostname) continue;
    if (!candidates.some((candidate) => (candidate.certFingerprint || '') === (route.certFingerprint || ''))) {
      candidates.push({ endpoint: target.endpoint, ...(route.certFingerprint ? { certFingerprint: route.certFingerprint } : {}) });
    }
  }
  if (!candidates.length) throw new Error('This address cannot be verified with the saved computer trust. Use a new pairing link from that computer.');
  return candidates;
}

/** The network an endpoint is reached through, for display only: every kind
 * is verified the same way. Mirrors internal/computerroute KindOf. */
export type ComputerRouteKind = 'tailnet' | 'lan' | 'address';

function ipv4(host: string): number[] | null {
  const parts = host.split('.');
  if (parts.length !== 4 || parts.some((part) => !/^\d{1,3}$/.test(part) || Number(part) > 255)) return null;
  return parts.map(Number);
}

export function computerRouteKind(endpoint: string): ComputerRouteKind {
  let host: string;
  try { host = new URL(endpoint).hostname.toLowerCase().replace(/\.$/, ''); } catch { return 'address'; }
  if (host.startsWith('[')) {
    const ip = host.slice(1, -1);
    if (ip.startsWith('fd7a:115c:a1e0:')) return 'tailnet';
    if (/^f[cd][0-9a-f]{2}:/.test(ip) || /^fe[89ab][0-9a-f]:/.test(ip) || ip === '::1') return 'lan';
    return 'address';
  }
  const v4 = ipv4(host);
  if (v4) {
    const [a, b] = v4;
    if (a === 100 && b >= 64 && b <= 127) return 'tailnet';
    if (a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168) || (a === 169 && b === 254) || a === 127) return 'lan';
    return 'address';
  }
  if (host.endsWith('.ts.net')) return 'tailnet';
  if (host.endsWith('.local')) return 'lan';
  return 'address';
}

/** The last credential-free health check of one route, in memory only.
 * Mirrors internal/deviceclient RouteOutcome; absent is not checked yet. */
export type ComputerRouteOutcome = 'ok' | 'timeout' | 'pin-mismatch' | 'different-computer' | 'http-status' | 'starting' | 'unreachable';

/** One known route of a paired computer as Settings shows it: the wire shape
 * of internal/deviceclient RouteStatus, which `ListBackends` and
 * `CheckBackendRoutes` answer on the desktop. */
export interface ComputerRouteStatus {
  endpoint: string;
  kind: ComputerRouteKind | string;
  original?: boolean;
  inUse?: boolean;
  outcome?: ComputerRouteOutcome | string;
  detail?: string;
  checkedAtMs?: number;
}

/** A health check that reached a verdict about the route itself. */
export class ComputerRouteCheckError extends Error {
  constructor(readonly outcome: ComputerRouteOutcome, message: string, readonly detail = '') {
    super(message);
    this.name = 'ComputerRouteCheckError';
  }
}

const MAX_ROUTE_DETAIL = 160;

/** Names a failed check of `route`. The native bridge reports TLS and socket
 * failures as fixed sentences (Android NetworkPlugin.failureMessage). A
 * certificate refusal is a changed pin only on a pinned route; on a WebPKI
 * route it is an ordinary TLS failure, as deviceclient classifies it. Any
 * other failure keeps the network's own reason, bounded. */
export function computerRouteCheckOutcome(error: unknown, route: ComputerRoute): { outcome: ComputerRouteOutcome; detail: string } {
  if (error instanceof ComputerRouteCheckError) return { outcome: error.outcome, detail: error.detail };
  const message = errString(error);
  if (route.certFingerprint && /certificate/i.test(message)) return { outcome: 'pin-mismatch', detail: '' };
  if (/did not respond in time/i.test(message)) return { outcome: 'timeout', detail: '' };
  return { outcome: 'unreachable', detail: truncateEnd(message, MAX_ROUTE_DETAIL) };
}
