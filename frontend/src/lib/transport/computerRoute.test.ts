import { expect, it } from 'vitest';
import { mergeComputerRoutes, repairComputerRouteCandidates, MAX_COMPUTER_ROUTES } from './computerRoute';

it('keeps route origins separate from credentials and enforces HTTPS and exact pins', () => {
  // Normalization is reached through the merge, the one door every route takes.
  expect(mergeComputerRoutes([], [{ endpoint: ' https://GPU.Example:0443/ ' }])).toEqual([{ endpoint: 'https://gpu.example' }]);
  for (const endpoint of ['http://gpu', 'https://user:secret@gpu', 'https://gpu/path', 'https://gpu/?ticket=secret', 'https://gpu/?', 'https://gpu/#secret', 'https://gpu/#', 'https://gpu/a/..', 'https://gp\tu', 'https://gpu:0', 'https://gpu:65536', 'https://gpu:', 'https://gpu%00', 'https://[fe80::1%25en0]', 'https://gpu..example', 'https://-gpu', 'https://gpu_/', 'https://gpu/%2f']) {
    expect(mergeComputerRoutes([], [{ endpoint }]), endpoint).toEqual([]);
  }
  expect(mergeComputerRoutes([], [{ endpoint: 'https://gpu', certFingerprint: 'sha256:broken' }])).toEqual([]);
});

it('retains routes omitted by older hosts, prefers current trust, and bounds the catalog', () => {
  const old = { endpoint: 'https://gpu', certFingerprint: `sha256:${'a'.repeat(64)}` };
  const next = { ...old, certFingerprint: `sha256:${'b'.repeat(64)}` };
  expect(mergeComputerRoutes([old], undefined)).toEqual([old]);
  expect(mergeComputerRoutes([old], [next, next])).toEqual([next]);
  expect(mergeComputerRoutes([], Array.from({ length: 32 }, (_, n) => ({ endpoint: `https://computer-${n}` })))).toHaveLength(MAX_COMPUTER_ROUTES);
});

it('repairs addresses with existing private pins or the same WebPKI hostname', () => {
  const privateRoute = { endpoint: 'https://192.168.1.4', certFingerprint: `sha256:${'a'.repeat(64)}` };
  const publicRoute = { endpoint: 'https://gpu.tailnet.test' };
  expect(repairComputerRouteCandidates(privateRoute, [], 'https://192.168.1.8:8443')).toEqual([{ ...privateRoute, endpoint: 'https://192.168.1.8:8443' }]);
  expect(repairComputerRouteCandidates(publicRoute, [], 'https://gpu.tailnet.test:8443')).toEqual([{ endpoint: 'https://gpu.tailnet.test:8443' }]);
  expect(() => repairComputerRouteCandidates(publicRoute, [], 'https://another.test')).toThrow('saved computer trust');
  expect(repairComputerRouteCandidates(publicRoute, [privateRoute], 'https://192.168.1.8')).toEqual([{ ...privateRoute, endpoint: 'https://192.168.1.8' }]);
  expect(() => repairComputerRouteCandidates(privateRoute, [], 'http://192.168.1.8')).toThrow('HTTPS');
  const replacement = { ...privateRoute, certFingerprint: `sha256:${'b'.repeat(64)}` };
  expect(repairComputerRouteCandidates({ ...privateRoute, endpoint: 'https://192.168.1.4:443/' }, [replacement], 'https://192.168.1.8')).toEqual([{ ...replacement, endpoint: 'https://192.168.1.8' }]);
});

it('classifies route kinds as internal/computerroute KindOf does', async () => {
  const { computerRouteKind } = await import('./computerRoute');
  const cases: Record<string, string> = {
    'https://gpu.tail1234.ts.net': 'tailnet',
    'https://100.101.102.103:7777': 'tailnet',
    'https://[fd7a:115c:a1e0::1]:7777': 'tailnet',
    'https://192.168.1.4:7777': 'lan',
    'https://10.0.0.8': 'lan',
    'https://172.20.1.1:443': 'lan',
    'https://[fe80::1]:7777': 'lan',
    'https://[fd00::4]:7777': 'lan',
    'https://127.0.0.1:7777': 'lan',
    'https://studio.local:7777': 'lan',
    'https://agents.example.com': 'address',
    'https://8.8.8.8': 'address',
    'https://100.128.0.1': 'address',
    'https://ts.net.example.com': 'address',
    'not a url': 'address',
  };
  for (const [endpoint, kind] of Object.entries(cases)) expect([endpoint, computerRouteKind(endpoint)]).toEqual([endpoint, kind]);
});

it('names a failed check from its typed verdict or the native bridge sentence', async () => {
  const { ComputerRouteCheckError, computerRouteCheckOutcome } = await import('./computerRoute');
  const pinned = { endpoint: 'https://192.168.1.4:8443', certFingerprint: `sha256:${'a'.repeat(64)}` };
  const webPKI = { endpoint: 'https://studio.example.com' };
  const refused = { message: 'The computer\'s certificate could not be verified. Pair it again to verify its identity.' };
  expect(computerRouteCheckOutcome(new ComputerRouteCheckError('starting', 'starting'), pinned)).toEqual({ outcome: 'starting', detail: '' });
  expect(computerRouteCheckOutcome(refused, pinned)).toEqual({ outcome: 'pin-mismatch', detail: '' });
  // No pin to mismatch: a WebPKI refusal is an ordinary TLS failure.
  expect(computerRouteCheckOutcome(refused, webPKI)).toEqual({ outcome: 'unreachable', detail: refused.message });
  expect(computerRouteCheckOutcome(new Error('The computer did not respond in time'), pinned)).toEqual({ outcome: 'timeout', detail: '' });
  expect(computerRouteCheckOutcome(new Error('x'.repeat(400)), webPKI).detail).toHaveLength(161);
});
