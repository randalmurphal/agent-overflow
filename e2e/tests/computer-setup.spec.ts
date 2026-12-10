// Setting up a newly paired computer from this one, on two independently
// booted computers with the production frontend and mocked providers.
//
// The pairing is this window's, so it offers setup. The dialog copies a
// reviewed preference, clones a project by its verified forge identity and
// signs a provider in, all on the destination, while the window's selected
// computer moves to this one between steps. Each result is read back from
// the computer that should hold it, and the other one is checked unchanged.
import { execFileSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import * as path from 'node:path';
import type { Page } from '@playwright/test';
import { expect, test } from './base-test.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { connectedAfterConfirm, headlessPairing } from './headless-pairing-helpers.js';
import { startTogether } from './launch-helpers.js';
import { forgeOrigin, publishBranch, seedForge, type ForgeRepo } from './forge-helpers.js';
import { completeCodexSignIn } from './provider-account-helpers.js';
import { instrument } from './offhost-helpers.js';

interface Seed { projects: Array<{ projectId: string; path: string; threadIds: string[] }> }
interface ProjectRow { project: { id: string; name: string; path: string; repositoryID?: string } }
interface Account { provider: string }

const REPO: ForgeRepo = { id: 4242, forge: 'github', project: 'acme/widgets' };
const REPOSITORY_ID = 'github:github.com:4242';

function git(harness: HarnessApp, cwd: string, ...args: string[]): string {
  const env = { ...process.env, HOME: path.join(harness.bootstrap.dataRoot, 'home'), GIT_CONFIG_NOSYSTEM: '1' };
  return execFileSync('git', args, { cwd, env, encoding: 'utf8' }).trim();
}

/** Moves the window's selected computer by opening a conversation it holds, under the open Settings. */
async function selectThread(page: Page, title: string): Promise<void> {
  await page.getByTestId('thread-row').filter({ hasText: title }).first().dispatchEvent('click');
}

test('sets up a paired computer from this one, on the computer it chose', async ({ page }) => {
  test.setTimeout(120_000);
  let home: HarnessApp | undefined;
  let remote: HarnessApp | undefined;
  let pairing: Awaited<ReturnType<typeof headlessPairing>> | undefined;
  const surfaced = await instrument(page);
  try {
    [home, remote] = await startTogether(launchHarness(), launchHarness());
    const homeSeed = await home.rpc<Seed>('HarnessSeed', { projects: [{ name: 'widgets', repo: { commits: [{ files: { 'README.md': 'widgets' } }] }, threads: [{ title: 'Mac conversation', turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Done' }] }] }] }] });
    await remote.rpc<Seed>('HarnessSeed', { projects: [{ name: 'GPU checkout', repo: { commits: [{ files: { 'README.md': 'GPU' } }] }, threads: [{ title: 'GPU conversation', turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Done' }] }] }] }] });

    // The source project verifies as REPO on this computer; the destination
    // knows the same repository by the same ID through its own forge.
    const source = homeSeed.projects[0];
    git(home, source.path, 'branch', 'published');
    await publishBranch(home, source.path, REPO, 'published');
    const verified = await home.rpc<{ repositoryID?: string }>('RefreshProjectIdentity', source.projectId);
    expect(verified.repositoryID).toBe(REPOSITORY_ID);
    await seedForge(remote, [REPO]);
    const destinationOrigin = await forgeOrigin(remote, REPO.project);
    git(home, source.path, 'push', '--quiet', destinationOrigin.path, 'HEAD:refs/heads/main');
    // The folder does not exist yet: the clone creates it inside an existing one.
    const parent = path.join(remote.bootstrap.dataRoot, 'repos');

    // A preference that differs between the two computers.
    await home.rpc('UpdateSettings', { accountAutoSwitchThreshold: 70 });
    await remote.rpc('UpdateSettings', { accountAutoSwitchThreshold: 95 });

    await home.open(page);
    await page.getByRole('button', { name: 'Settings', exact: true }).click();
    await page.getByRole('tab', { name: 'Computers', exact: true }).click();
    pairing = await headlessPairing(remote);
    await page.getByRole('textbox', { name: /^(Computer address or pairing link|Pairing link)$/ }).fill(pairing.invite.url);
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    const verification = page.getByLabel('Verification number');
    await expect(verification).toBeVisible();
    await pairing.confirm((await verification.textContent())!.trim());
    await connectedAfterConfirm({ home, remote }, (wait) => expect(page.getByTestId('attached-system')).toContainText('Connected', wait));
    const [{ id: remoteId }] = await home.rpc<Array<{ id: string }>>('ListBackends');

    // This window paired it, so it offers setup once.
    const offer = page.getByTestId('computer-setup-offer');
    await expect(offer).toBeVisible();
    await offer.getByRole('button', { name: 'Set up', exact: true }).click();
    const dialog = page.getByTestId('computer-setup');
    await expect(dialog).toHaveAttribute('data-destination', remoteId);
    await expect(offer).toHaveCount(0);

    // Preferences: compare with the destination selected, copy with this
    // computer selected.
    await selectThread(page, 'GPU conversation');
    await dialog.getByRole('button', { name: 'Compare', exact: true }).click();
    const change = dialog.getByTestId('setup-preference-change').filter({ hasText: 'Account auto-switch 5-hour threshold' });
    await expect(change).toContainText('95');
    await expect(change).toContainText('70');
    await selectThread(page, 'Mac conversation');
    await dialog.getByRole('button', { name: /^Copy \d+ preferences?$/ }).click();
    await expect(dialog.getByText(/^Copied \d+ preferences? to /)).toBeVisible();
    expect((await remote.rpc<{ accountAutoSwitchThreshold: number }>('GetSettings')).accountAutoSwitchThreshold).toBe(70);
    expect((await home.rpc<{ accountAutoSwitchThreshold: number }>('GetSettings')).accountAutoSwitchThreshold).toBe(70);
    await home.rpc('UpdateSettings', { accountAutoSwitchThreshold: 80 });

    // Projects: the destination clones by identity into the folder chosen there.
    const project = dialog.getByTestId('setup-project').filter({ hasText: 'widgets' });
    await expect(project).toHaveAttribute('data-state', 'ready');
    await dialog.getByRole('button', { name: 'Change…' }).click();
    // The first listing replaces the path text with its canonical form, so
    // type only once it has landed (the folder button enables with it).
    await expect(dialog.getByRole('button', { name: 'Use this folder' })).toBeEnabled();
    const pathInput = dialog.getByRole('textbox', { name: 'Path' });
    await pathInput.fill(remote.bootstrap.dataRoot);
    await pathInput.press('Enter');
    await dialog.getByLabel('New folder inside it (optional)').fill('repos');
    await dialog.getByRole('button', { name: 'Use this folder' }).click();
    await expect(dialog.getByTestId('setup-clone-parent')).toHaveText(parent);
    await expect(dialog.getByTestId('setup-clone-parent-new')).toBeVisible();
    await dialog.getByRole('checkbox', { name: 'widgets' }).check();
    await selectThread(page, 'GPU conversation');
    await selectThread(page, 'Mac conversation');
    await dialog.getByRole('button', { name: 'Clone 1 project' }).click();
    await expect(dialog.getByTestId('setup-clone-result')).toHaveAttribute('data-status', 'cloned', { timeout: 60_000 });
    await expect(dialog.getByTestId('setup-clone-result')).toContainText(path.join(parent, 'widgets'));
    const cloned = path.join(parent, 'widgets');
    expect(existsSync(path.join(cloned, 'README.md'))).toBe(true);
    const remoteProjects = await remote.rpc<ProjectRow[]>('ListProjects');
    expect(remoteProjects.find((row) => row.project.path === cloned)?.project.repositoryID).toBe(REPOSITORY_ID);
    const homeProjects = await home.rpc<ProjectRow[]>('ListProjects');
    expect(homeProjects.filter((row) => row.project.repositoryID === REPOSITORY_ID)).toHaveLength(1);
    await expect(project).toHaveAttribute('data-state', 'registered');
    // Running it again adds nothing: the destination already has it.
    await expect(dialog.getByRole('button', { name: /^Clone \d+ projects?$/ })).toHaveCount(0);

    // Sign-in: Codex signs in on the destination, with this computer selected.
    await dialog.getByRole('button', { name: 'Codex', exact: true }).click();
    await selectThread(page, 'Mac conversation');
    await completeCodexSignIn(remote, page);
    await expect.poll(async () => (await remote!.rpc<Account[]>('ListProviderAccounts')).filter((a) => a.provider === 'codex').length).toBeGreaterThan(0);
    expect((await home.rpc<Account[]>('ListProviderAccounts')).filter((a) => a.provider === 'codex')).toHaveLength(0);

    // The step can run again later from the computer's row.
    await page.getByRole('dialog', { name: /^Set up / }).getByRole('button', { name: 'Done', exact: true }).click();
    await expect(dialog).toHaveCount(0);
    await page.getByTestId('attached-system').getByTestId('computer-row-toggle').click();
    await page.getByTestId('attached-system').getByRole('button', { name: 'Set up…' }).click();
    await expect(page.getByTestId('computer-setup')).toHaveAttribute('data-destination', remoteId);
    expect(surfaced.errorToasts).toEqual([]);
  } finally {
    pairing?.close();
    await Promise.allSettled([home?.close(), remote?.close()]);
  }
});
