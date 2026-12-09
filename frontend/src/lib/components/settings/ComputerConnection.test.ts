import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, waitFor, within } from '@testing-library/svelte';
import ComputerConnection from './ComputerConnection.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { stageBackend } from '../../../test/helpers/backends';
import { pairViewOnly, resetToLocalPage } from '../../../test/helpers/scopes';
import { HOME_BACKEND } from '../../transport/backendKey';
import { closeSettingsOverlay, openComputerConnectionDetails, openSettingsOverlay, requestedComputerConnectionDetails } from '../../stores/settingsOverlay.svelte';
import { formatCalendarDate, formatTimeOfDay } from '../../utils/format';

const LAN = 'https://192.168.1.4:7777';
const TAILNET = 'https://studio.tail1.ts.net';
const DOMAIN = 'https://studio.example.com';
const row = (routes: unknown[]) => [{
  id: 'laptop', backendId: 'laptop', name: 'Laptop', nickname: '', endpoint: LAN, lastReachedMs: 0, routes,
}];
const LISTED = [
  { endpoint: LAN, kind: 'lan', original: true, inUse: true },
  { endpoint: TAILNET, kind: 'tailnet' },
  { endpoint: DOMAIN, kind: 'address' },
];

beforeEach(() => { resetToLocalPage(); });
afterEach(() => { cleanup(); closeSettingsOverlay(); resetToLocalPage(); });

function routeRows(view: { getAllByTestId(id: string): HTMLElement[] }) {
  return view.getAllByTestId('computer-route').map((item) => within(item));
}

it('lists every known address on open and refreshes each outcome with Check now', async () => {
  const remote = stageBackend({ status: 'reconnecting' });
  setBindingMock('ListBackends', async () => row(LISTED));
  const view = render(ComputerConnection, { backend: 'laptop' });
  const details = view.getByTestId('computer-connection') as HTMLDetailsElement;
  expect(details.open).toBe(false);
  await fireEvent.click(view.getByText('Connection details'));
  details.open = true;
  await fireEvent(details, new Event('toggle'));
  await waitFor(() => expect(view.getAllByTestId('computer-route')).toHaveLength(3));
  const [lan, tailnet, domain] = routeRows(view);
  expect(lan.getByText('Local network')).toBeInTheDocument();
  expect(lan.getByText('Paired address')).toBeInTheDocument();
  expect(lan.getByTestId('computer-route-in-use')).toHaveTextContent('In use');
  expect(lan.getByText(LAN)).toBeInTheDocument();
  expect(tailnet.getByText('Tailscale')).toBeInTheDocument();
  expect(tailnet.queryByTestId('computer-route-in-use')).toBeNull();
  expect(domain.getByText('Address')).toBeInTheDocument();
  for (const item of [lan, tailnet, domain]) expect(item.getByTestId('computer-route-outcome')).toHaveTextContent('Not checked yet');

  let answer!: (routes: unknown[]) => void;
  const check = setBindingMock('CheckBackendRoutes', () => new Promise((resolve) => { answer = resolve; }));
  await fireEvent.click(view.getByRole('button', { name: 'Check now' }));
  expect(view.getByRole('button', { name: 'Checking…' })).toBeDisabled();
  expect(check).toHaveBeenCalledWith('laptop');
  const at = Date.now();
  answer([
    { ...LISTED[0], outcome: 'timeout', checkedAtMs: at },
    { ...LISTED[1], outcome: 'ok', checkedAtMs: at },
    { ...LISTED[2], outcome: 'unreachable', detail: 'connect: connection refused', checkedAtMs: at },
  ]);
  await waitFor(() => expect(view.getByRole('button', { name: 'Check now' })).toBeEnabled());
  const [lanAfter, tailnetAfter, domainAfter] = routeRows(view);
  expect(lanAfter.getByTestId('computer-route-outcome')).toHaveTextContent(`Timed out · checked ${formatTimeOfDay(at)}`);
  expect(tailnetAfter.getByTestId('computer-route-outcome')).toHaveTextContent('Reachable');
  expect(domainAfter.getByTestId('computer-route-outcome')).toHaveTextContent('Unreachable');
  expect(domainAfter.getByText('connect: connection refused')).toBeInTheDocument();
  // A route answered while the computer is offline: reconnect now.
  expect(remote.reconnect).toHaveBeenCalledTimes(1);
});

it('names every outcome, keeps a failed check visible and retryable, and reconnects only on an answer', async () => {
  const remote = stageBackend({ status: 'reconnecting' });
  setBindingMock('ListBackends', async () => row([]));
  openComputerConnectionDetails('laptop');
  const view = render(ComputerConnection, { backend: 'laptop' });
  // The strip's deep link opens this computer's details with the card, once.
  expect((view.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(true);
  expect(requestedComputerConnectionDetails()).toBeNull();
  await waitFor(() => expect(view.getByText('No addresses are known for this computer.')).toBeInTheDocument());

  setBindingMock('CheckBackendRoutes', async () => { throw new Error('Laptop did not answer.'); });
  await fireEvent.click(view.getByRole('button', { name: 'Check now' }));
  await waitFor(() => expect(view.getByRole('alert')).toHaveTextContent('Laptop did not answer.'));
  expect(view.getByRole('button', { name: 'Check now' })).toBeEnabled();

  const outcomes = [
    ['pin-mismatch', 'Certificate changed'],
    ['different-computer', 'Different computer'],
    ['http-status', 'HTTP 502'],
    ['starting', 'Starting'],
    ['timeout', 'Timed out'],
  ] as const;
  setBindingMock('CheckBackendRoutes', async () => outcomes.map(([outcome], i) => ({
    endpoint: `https://10.0.0.${i + 1}`, kind: 'lan', outcome, ...(outcome === 'http-status' ? { detail: 'HTTP 502' } : {}), checkedAtMs: 1,
  })));
  await fireEvent.click(view.getByRole('button', { name: 'Check now' }));
  await waitFor(() => expect(view.getAllByTestId('computer-route')).toHaveLength(outcomes.length));
  expect(view.queryByRole('alert')).toBeNull();
  routeRows(view).forEach((item, i) => expect(item.getByTestId('computer-route-outcome')).toHaveTextContent(outcomes[i][1]));
  expect(remote.reconnect).not.toHaveBeenCalled();
});

it('copies an address', async () => {
  stageBackend();
  setBindingMock('ListBackends', async () => row(LISTED));
  const writeText = vi.fn(async (_text: string) => {});
  Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true, writable: true });
  try {
    openComputerConnectionDetails('laptop');
    const view = render(ComputerConnection, { backend: 'laptop' });
    await waitFor(() => expect(view.getAllByTestId('computer-route')).toHaveLength(3));
    await fireEvent.click(routeRows(view)[1].getByRole('button', { name: 'Copy address' }));
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(TAILNET));
  } finally {
    delete (navigator as { clipboard?: unknown }).clipboard;
  }
});

it('shows nothing for this computer or on a page that holds none of its pairings', async () => {
  stageBackend();
  expect(render(ComputerConnection, { backend: HOME_BACKEND }).queryByTestId('computer-connection')).toBeNull();
  cleanup();
  await pairViewOnly();
  expect(render(ComputerConnection, { backend: 'laptop' }).queryByTestId('computer-connection')).toBeNull();
});

// Pair again and the computer picker select a computer too; only the
// strip's Connection details asks for its details.
it('opens its details only for the strip\'s request, not for a computer selected another way', async () => {
  stageBackend({ status: 'reconnecting' });
  setBindingMock('ListBackends', async () => row(LISTED));
  openSettingsOverlay('systems', 'laptop');
  const selected = render(ComputerConnection, { backend: 'laptop' });
  expect((selected.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(false);
  cleanup();
  openComputerConnectionDetails('another');
  const other = render(ComputerConnection, { backend: 'laptop' });
  expect((other.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(false);
  expect(requestedComputerConnectionDetails()).toBe('another');
});

// A repaired address takes effect when the computer reconnects: an open
// list shows it, and the address in use, without a Check now.
it('rereads an open list when the computer connects again', async () => {
  const remote = stageBackend({ status: 'reconnecting' });
  setBindingMock('ListBackends', async () => row(LISTED));
  openComputerConnectionDetails('laptop');
  const view = render(ComputerConnection, { backend: 'laptop' });
  await waitFor(() => expect(view.getAllByTestId('computer-route')).toHaveLength(3));
  const repaired = 'https://192.168.1.55:9443';
  const list = setBindingMock('ListBackends', async () => row([
    { ...LISTED[0], inUse: false },
    { endpoint: repaired, kind: 'lan', inUse: true, outcome: 'ok', checkedAtMs: Date.now() },
  ]));
  remote.setStatus('connected');
  await waitFor(() => expect(view.getAllByTestId('computer-route')).toHaveLength(2));
  const [, added] = routeRows(view);
  expect(added.getByText(repaired)).toBeInTheDocument();
  expect(added.getByTestId('computer-route-in-use')).toBeInTheDocument();
  expect(list).toHaveBeenCalledTimes(1);
});

it('dates a check that was not made today', async () => {
  stageBackend();
  const yesterday = Date.now() - 86_400_000;
  setBindingMock('ListBackends', async () => row([{ ...LISTED[0], outcome: 'ok', checkedAtMs: yesterday }]));
  openComputerConnectionDetails('laptop');
  const view = render(ComputerConnection, { backend: 'laptop' });
  await waitFor(() => expect(view.getByTestId('computer-route-outcome'))
    .toHaveTextContent(`Reachable · checked ${formatCalendarDate(yesterday)}, ${formatTimeOfDay(yesterday)}`));
});

// A refused credential is the banner's to recover: an answering address
// does not dial again into the same refusal.
it('does not reconnect a computer that refused this device', async () => {
  const remote = stageBackend({ status: 'unauthorized' });
  setBindingMock('ListBackends', async () => row(LISTED));
  setBindingMock('CheckBackendRoutes', async () => LISTED.map((route) => ({ ...route, outcome: 'ok', checkedAtMs: 1 })));
  openComputerConnectionDetails('laptop');
  const view = render(ComputerConnection, { backend: 'laptop' });
  await waitFor(() => expect(view.getAllByTestId('computer-route')).toHaveLength(3));
  await fireEvent.click(view.getByRole('button', { name: 'Check now' }));
  await waitFor(() => expect(routeRows(view)[0].getByTestId('computer-route-outcome')).toHaveTextContent('Reachable'));
  expect(remote.reconnect).not.toHaveBeenCalled();
});

// The collapsed row's Check now: the details open on the check itself.
it('opens on a check when asked to check', async () => {
  stageBackend({ status: 'reconnecting' });
  const at = Date.now();
  const checked = [{ ...LISTED[0], outcome: 'ok', checkedAtMs: at }];
  // The host records each check, so a read after it answers the same.
  setBindingMock('ListBackends', async () => row(checked));
  const check = setBindingMock('CheckBackendRoutes', async () => checked);
  const view = render(ComputerConnection, { backend: 'laptop', check: true });
  expect((view.getByTestId('computer-connection') as HTMLDetailsElement).open).toBe(true);
  expect(check).toHaveBeenCalledWith('laptop');
  await waitFor(() => expect(view.getByTestId('computer-route-outcome')).toHaveTextContent('Reachable'));
});
