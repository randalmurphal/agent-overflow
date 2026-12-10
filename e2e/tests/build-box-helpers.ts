// A second computer paired as an agent computer, for specs whose agents run
// remote jobs.
import type { HarnessApp } from '../src/harness.js';
import { expect } from './base-test.js';

const HOME_NAME = 'Agent computer';
const REMOTE_NAME = 'Other computer';
export const BUILD_BOX = 'Build box';

/** Two backends where `remote` is `home`'s agent computer Build box, `computer` on `home`. */
export interface BuildBoxPair {
  home: HarnessApp;
  remote: HarnessApp;
  computer: string;
}

/**
 * Pairs `remote` with `harness` as Build box, which agents may use, and
 * returns its computer id. Both computers are named so no capture shows the
 * host's own name.
 */
export async function pairBuildBox(harness: HarnessApp, remote: HarnessApp): Promise<string> {
  await harness.rpc('SetDeviceName', HOME_NAME);
  await remote.rpc('SetDeviceName', REMOTE_NAME);
  const invite = await remote.rpc<{ url: string; linkId: string }>('MintDevicePairing', 'desktop', 'full');
  const attachment = await harness.rpc<{ id: string }>('AddBackend', invite.url);
  await remote.rpc('ConfirmDevicePairing', invite.linkId);
  const computer = attachment.id;
  await harness.rpc('RenameBackend', computer, BUILD_BOX);
  await expect
    .poll(async () => {
      try {
        await harness.rpc('SetAgentComputerEnabled', computer, true);
        return 'enabled';
      } catch (error) {
        return String(error);
      }
    }, { timeout: 30_000 })
    .toBe('enabled');
  return computer;
}

/**
 * Fails unless `pair` is still as pairBuildBox left it: both names, Build
 * box the one enabled agent computer on `home` and `remote` paired to no
 * computer, `home` the one unrevoked device paired with `remote` and no
 * device paired with `home`, and `remote` answering `home`'s authenticated
 * agent probe. HarnessReset keeps pairings and device names, so a reused
 * pair checks them after every test.
 */
export async function expectBuildBoxPaired({ home, remote, computer }: BuildBoxPair): Promise<void> {
  expect(await home.rpc<string>('GetDeviceName'), 'home device name').toBe(HOME_NAME);
  expect(await remote.rpc<string>('GetDeviceName'), 'remote device name').toBe(REMOTE_NAME);
  const computers = await home.rpc<Array<{ id: string; name: string; enabled: boolean }>>('ListAgentComputers');
  expect(
    computers.map(({ id, name, enabled }) => ({ id, name, enabled })),
    'home pairs Build box alone, as an enabled agent computer',
  ).toEqual([{ id: computer, name: BUILD_BOX, enabled: true }]);
  expect(await remote.rpc<unknown[]>('ListBackends'), 'remote is paired to no computer').toEqual([]);
  const devices = await pairedDevices(remote);
  expect(devices.map((device) => device.revokedAtMs ?? 0), 'remote pairs home alone, unrevoked').toEqual([0]);
  expect(await pairedDevices(home), 'no device is paired with home').toEqual([]);
  // The call pairBuildBox ends on: it probes the remote over the pairing's
  // credential and leaves the enabled flag as it is.
  await home.rpc('SetAgentComputerEnabled', computer, true);
}

/** The devices paired with `app`, its own screen left out. */
async function pairedDevices(app: HarnessApp): Promise<Array<{ label: string; revokedAtMs?: number }>> {
  const overview = await app.rpc<{ devices: Array<{ label: string; channel?: string; revokedAtMs?: number }> }>(
    'GetAccessOverview',
  );
  return overview.devices.filter((device) => device.channel !== 'local');
}
