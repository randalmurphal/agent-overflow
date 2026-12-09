// Real setup RPCs, console process and remote pairing, with only the SSH
// transport replaced. AO_E2E_SSH_CONFIG opts into an isolated real sshd fixture
// defining gpu-test, its identity file and pinned known_hosts. Never use a real
// user's config; the default gate needs no daemon or SSH credentials. The
// host is picked from the aliases in the home harness's own ~/.ssh/config.
import { test, expect } from './base-test.js';
import { mkdir, mkdtemp, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, delimiter, isAbsolute } from 'node:path';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { productBinary, writeProductScript } from '../src/product-process.js';

test('connects a headless computer through the desktop SSH setup dialog', async ({ page }) => {
  test.setTimeout(90_000);
  test.skip(process.platform === 'win32', 'The native Windows launcher runs its SSH client in WSL.');
  const fixture = await mkdtemp(join(tmpdir(), 'ao-ssh-console-'));
  let remote: HarnessApp | undefined;
  let home: HarnessApp | undefined;
  try {
    remote = await launchHarness();
    await remote.rpc('HarnessSeed', { projects: [{ name: 'GPU project', repo: { commits: [{ files: { 'README.md': 'GPU project' } }] } }] });
    const sshConfig = process.env.AO_E2E_SSH_CONFIG;
    if (sshConfig && !isAbsolute(sshConfig)) throw new Error('The isolated SSH fixture needs an absolute config path');
    // The remote command in both modes. Real SSH also exercises the closed
    // command set and shell quoting: the path has spaces and still pins the
    // CLI to the owned host.
    // The stand-in ssh hands the remote command to a shell the way sshd
    // does, so the real probe, pairing and quoting run. Its remote HOME is
    // the fixture's, and its PATH names the remote executable as
    // `agent-overflow`, the default setup looks for.
    const remoteBin = join(fixture, 'remote bin');
    const remoteHome = join(fixture, 'remote home');
    await mkdir(remoteBin);
    await mkdir(remoteHome);
    const remoteExecutable = join(sshConfig ? fixture : remoteBin, sshConfig ? 'remote agent overflow' : 'agent-overflow');
    await writeProductScript(remoteExecutable, productBinary('agent-overflow'), ['--config-root', remote.bootstrap.dataDir], {
      memoryLimitBytes: 512 * 1024 * 1024,
    });
    const script = `#!${process.execPath}
const { spawn } = require('node:child_process');
const args = process.argv.slice(2);
for (const option of ['StrictHostKeyChecking=yes', 'BatchMode=yes', 'ForwardAgent=no', 'ClearAllForwardings=yes', 'ControlMaster=no', 'ControlPath=none']) {
  if (!args.includes(option)) process.exit(9);
}
if (args.at(-3) !== '--' || args.at(-2) !== 'gpu-test' || !args.at(-1).startsWith('sh -c ')) process.exit(10);
const child = ${sshConfig
  ? `spawn('/usr/bin/ssh', ['-F', ${JSON.stringify(sshConfig)}, ...args], { stdio: 'inherit' })`
  : `spawn('/bin/sh', ['-c', args.at(-1)], { stdio: 'inherit', env: { PATH: ${JSON.stringify(remoteBin)} + ':/usr/bin:/bin', HOME: ${JSON.stringify(remoteHome)}, USER: 'ao-e2e' } })`};
child.on('error', () => process.exit(11));
child.on('exit', (code) => process.exit(code ?? 1));
`;
    await writeFile(join(fixture, 'ssh'), script, { mode: 0o700 });
    home = await launchHarness({ env: { PATH: fixture + delimiter + process.env.PATH } });
    // The harness home, never the developer's, is where the dialog reads
    // aliases; wildcards and other keywords are not offered.
    const sshDir = join(home.bootstrap.dataRoot, 'home', '.ssh');
    await mkdir(sshDir, { recursive: true });
    await writeFile(join(sshDir, 'config'), 'Host gpu-test other-box *.wild\n  HostName 192.0.2.9\n  User nobody\n', { mode: 0o600 });
    await home.open(page);
    await page.getByRole('button', { name: 'Settings', exact: true }).click();
    await page.getByRole('tab', { name: 'Computers', exact: true }).click();
    await page.getByRole('button', { name: 'Add computer', exact: true }).click();
    await page.getByTestId('add-device-sheet').getByRole('button', { name: /^Server over SSH/ }).click();
    const dialog = page.getByRole('dialog', { name: 'Connect over SSH', exact: true });
    const aliases = dialog.getByRole('group', { name: 'From your SSH config', exact: true });
    await expect(aliases.getByRole('button')).toHaveText(['gpu-test', 'other-box']);
    // A pick fills the field and leaves checking to Continue.
    await aliases.getByRole('button', { name: 'gpu-test', exact: true }).click();
    const field = dialog.getByLabel('SSH host', { exact: true });
    await expect(field).toHaveValue('gpu-test');
    await expect(field).toBeFocused();
    await expect(dialog.getByRole('status')).toHaveCount(0);
    await expect(dialog.getByTestId('ssh-review')).toHaveCount(0);
    if (sshConfig) {
      await dialog.locator('summary', { hasText: 'Advanced' }).click();
      await dialog.getByLabel('Remote executable', { exact: true }).fill(remoteExecutable);
    }
    await dialog.getByRole('button', { name: 'Continue', exact: true }).click();
    // The probe ran the real CLI there: it is installed and its backend
    // answers, on loopback only, so setup asks how this computer reaches it.
    const review = dialog.getByTestId('ssh-review');
    await expect(review).toContainText('Installed at');
    await expect(review).toContainText('Only from itself');
    const connect = dialog.getByRole('button', { name: 'Set up and connect', exact: true });
    await expect(connect).toBeDisabled();
    await dialog.getByLabel(/Pair over its local network/).check();
    await connect.click();
    // The invitation names the computer's pinned certificate, so setup
    // compares the numbers itself and finishes without asking.
    await expect(dialog).toContainText('Connected to gpu-test');
    await expect(dialog.getByTestId('ssh-unverified')).toHaveCount(0);
    await dialog.getByRole('button', { name: 'Done', exact: true }).click();
    await expect(page.getByTestId('attached-system')).toContainText('Connected');
    await page.getByRole('button', { name: 'Close Settings', exact: true }).click();
    await expect(page.getByText('GPU project', { exact: true })).toBeVisible();
    expect(await remote.rpc('ListProjects')).toBeTruthy();
  } finally {
    await home?.close();
    await remote?.close();
    await rm(fixture, { recursive: true, force: true });
  }
});
