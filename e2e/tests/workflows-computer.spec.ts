// A workflow element placed on another computer, on two independently booted
// computers paired as one person's, with mock providers and a fake forge.
//
// Both computers hold a checkout verified as the same forge repository. The
// run's computer makes a commit no other checkout has; the element runs on
// the paired computer at exactly that commit, through that computer's own
// project profile, and the commit it makes comes back and is adopted into
// the run's worktree. Also: the run's computer crashing while the element
// runs there (the restarted run reconciles with the dispatch, so the work
// runs once), and a paired computer too old to run elements (the run parks
// naming it, nothing sent).
import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, writeFileSync } from 'node:fs';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import * as path from 'node:path';
import { expect, test } from './base-test.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { pairOwnDevice } from './headless-pairing-helpers.js';
import { startTogether } from './launch-helpers.js';
import { publishBranch, type ForgeRepo } from './forge-helpers.js';
import { seedWorkflowProject, start, type WorkflowDetail } from './workflows-helpers.js';

const REPO: ForgeRepo = { id: 5151, forge: 'github', project: 'acme/placed' };
const REPOSITORY_ID = 'github:github.com:5151';

interface RunMapView {
  runs: Array<{
    skeleton: Array<{ id: string; computer?: string; computerName?: string }>;
    phases: Array<{ phaseId: string; computer?: string; computerName?: string; remoteThreadId?: string }>;
  }>;
}

function git(harness: HarnessApp, cwd: string, ...args: string[]): string {
  const env = { ...process.env, HOME: path.join(harness.bootstrap.dataRoot, 'home'), GIT_CONFIG_NOSYSTEM: '1' };
  return execFileSync('git', args, { cwd, env, encoding: 'utf8' }).trim();
}

function placedWorkflow(computer: string): string {
  return `id: remote-flow
name: Remote flow
phases:
  - id: prepare
    driver: tool
    check: prepare
    access: write
    gate:
      routes:
        - to: build
  - id: build
    driver: tool
    check: build
    access: write
    computer: ${computer}
    gate:
      routes:
        - when:
            eq:
              ref: build.passed
              value: true
          to: done
        - to: failed
cleanup: manual
`;
}

/** A project on `harness` verified as REPO, with `profile` as its workflow profile. */
async function verifiedProject(harness: HarnessApp, name: string, workflows: Array<{ name: string; yaml: string }>, profile: string) {
  const project = await seedWorkflowProject(harness, name, workflows, [], profile, { 'README.md': `${name}\n` });
  git(harness, project.path, 'branch', 'published');
  await publishBranch(harness, project.path, REPO, 'published');
  const verified = await harness.rpc<{ repositoryID?: string }>('RefreshProjectIdentity', project.projectId);
  expect(verified.repositoryID).toBe(REPOSITORY_ID);
  return project;
}

/** The destination's check: it proves it runs at the sender's commit, records each run, and commits. */
function destinationProfile(marks: string, hold = false): string {
  const wait = hold ? `while [ ! -f ${marks}/release ]; do sleep 0.05; done; ` : '';
  const script = `set -e; test -f unpublished.txt; echo run >> ${marks}/runs; ${wait}`
    + 'echo built > remote.txt; git add remote.txt; '
    + 'git -c user.name=Remote -c user.email=remote@example.invalid commit -q -m built-remotely';
  return `checks:\n  build: ["sh", "-c", ${JSON.stringify(script)}]\n`;
}

// The run's computer commits the input in the run's worktree, a commit no
// other checkout has. Run here, the placed check fails: a passing run is one
// that ran there.
const SENDER_PROFILE = 'checks:\n'
  + '  prepare: ["sh", "-c", "echo here > unpublished.txt && git add unpublished.txt && '
  + 'git -c user.name=Sender -c user.email=sender@example.invalid commit -q -m unpublished"]\n'
  + '  build: ["sh", "-c", "exit 3"]\n';

async function waitForItem(harness: HarnessApp, itemId: string, state: string, reason = ''): Promise<WorkflowDetail> {
  let detail: WorkflowDetail | undefined;
  await expect.poll(async () => {
    detail = await harness.rpc<WorkflowDetail>('WorkflowGetItem', itemId);
    const reached = `${detail.item.state}/${detail.item.reason ?? ''}`;
    // A run that settled elsewhere says why: the last attempt's cause and envelope.
    if (reached !== `${state}/${reason}` && detail.item.state !== 'running') {
      const last = detail.phases.at(-1);
      return `${reached} ${last?.cause ?? ''} ${JSON.stringify(last?.outputEnvelope ?? null)}`;
    }
    return reached;
  }, { timeout: 60_000 }).toBe(`${state}/${reason}`);
  return detail!;
}

test('runs a placed element at the sender’s unpublished commit and adopts its commit', async ({ page }) => {
  test.setTimeout(180_000);
  let home: HarnessApp | undefined;
  let remote: HarnessApp | undefined;
  const marks = await mkdtemp(path.join(tmpdir(), 'ao-placed-'));
  try {
    [home, remote] = await startTogether(launchHarness(), launchHarness());
    const remoteId = await pairOwnDevice(home, remote, 'GPU box');
    await verifiedProject(remote, 'placed-destination', [], destinationProfile(marks));
    const source = await verifiedProject(home, 'placed-source', [{ name: 'remote-flow', yaml: placedWorkflow(remoteId) }], SENDER_PROFILE);

    const item = await start(home, source.projectId, 'remote-flow');
    const done = await waitForItem(home, item.id, 'done');
    const worktree = done.item.worktreePath!;
    // The placed check built on the input: the run-made commit no remote has.
    expect(git(home, worktree, 'log', '-1', '--format=%s', 'HEAD^')).toBe('unpublished');
    expect(git(home, worktree, 'branch', '-r', '--contains', 'HEAD^')).toBe('');
    expect(readFileSync(path.join(worktree, 'remote.txt'), 'utf8')).toBe('built\n');
    expect(readFileSync(path.join(marks, 'runs'), 'utf8')).toBe('run\n');

    // The map names where the phase ran, by the name the sender knows.
    const map = await home.rpc<RunMapView>('WorkflowGetRunMap', item.id);
    expect(map.runs[0].skeleton.find((phase) => phase.id === 'build')).toMatchObject({ computer: remoteId, computerName: 'GPU box' });
    expect(map.runs[0].phases.find((phase) => phase.phaseId === 'build')).toMatchObject({ computer: remoteId, computerName: 'GPU box' });
    expect(map.runs[0].phases.find((phase) => phase.phaseId === 'prepare')?.computer).toBeUndefined();

    await home.open(page);
    await page.getByTestId('sidebar-tool-workflows').click();
    await page.getByTestId('workflow-run-row').filter({ hasText: 'Run remote-flow' }).click();
    await expect(page.getByTestId('workflow-run-map')).toBeVisible();
    // A finished run's wave is folded; opening it draws its nodes.
    await page.getByTestId('workflow-map-summary').first().click();
    await expect(page.locator('[data-testid="workflow-map-node"][data-phase-id="build"]')
      .getByTestId('workflow-map-node-computer')).toHaveText('on GPU box');
  } finally {
    await home?.close();
    await remote?.close();
    await rm(marks, { recursive: true, force: true });
  }
});

test('a crash of the run’s computer reconciles with the dispatch instead of sending the work again', async () => {
  test.setTimeout(240_000);
  let home: HarnessApp | undefined;
  let remote: HarnessApp | undefined;
  const marks = await mkdtemp(path.join(tmpdir(), 'ao-placed-crash-'));
  const dataDir = await mkdtemp(path.join(tmpdir(), 'ao-placed-home-'));
  try {
    [home, remote] = await startTogether(launchHarness({ dataDir }), launchHarness());
    const remoteId = await pairOwnDevice(home, remote, 'GPU box');
    await verifiedProject(remote, 'crash-destination', [], destinationProfile(marks, true));
    const source = await verifiedProject(home, 'crash-source', [{ name: 'remote-flow', yaml: placedWorkflow(remoteId) }], SENDER_PROFILE);

    const item = await start(home, source.projectId, 'remote-flow');
    // The element is running there, held.
    await expect.poll(() => existsSync(path.join(marks, 'runs')), { timeout: 60_000 }).toBe(true);
    expect(await home.crash()).toBe(true);
    home = await launchHarness({ dataDir });
    // The restart parks the run it could not keep driving.
    await waitForItem(home, item.id, 'needs-human', 'interrupted');
    writeFileSync(path.join(marks, 'release'), '');
    await home.rpc('WorkflowResumeItem', item.id, '', false);
    const done = await waitForItem(home, item.id, 'done');
    expect(readFileSync(path.join(done.item.worktreePath!, 'remote.txt'), 'utf8')).toBe('built\n');
    // The work ran there once: the resume continued the same dispatch.
    expect(readFileSync(path.join(marks, 'runs'), 'utf8')).toBe('run\n');
  } finally {
    await home?.close();
    await remote?.close();
    await rm(marks, { recursive: true, force: true });
    await rm(dataDir, { recursive: true, force: true });
  }
});

test('a paired computer too old to run elements parks the run naming it, with nothing sent', async () => {
  test.setTimeout(120_000);
  let home: HarnessApp | undefined;
  let older: HarnessApp | undefined;
  try {
    [home, older] = await startTogether(launchHarness(), launchHarness({ env: { AO_HARNESS_OLDER_COMPUTER: '1' } }));
    const olderId = await pairOwnDevice(home, older, 'Old box');
    const source = await verifiedProject(home, 'older-source', [{ name: 'remote-flow', yaml: placedWorkflow(olderId) }], SENDER_PROFILE);
    const item = await start(home, source.projectId, 'remote-flow');
    const parked = await waitForItem(home, item.id, 'needs-human', 'computer-unavailable');
    const cause = parked.phases.at(-1)?.cause ?? '';
    expect(cause).toContain('Old box');
    expect(cause).toContain('update Agent Overflow on Old box');
  } finally {
    await home?.close();
    await older?.close();
  }
});
