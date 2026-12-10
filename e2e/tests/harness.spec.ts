// Smoke suite for the agent test harness: proves the pieces an agent
// chains during a debugging session — boot, seed, live mock turns,
// frame-accurate stepping — against the real backend and real SPA.
//
// Sidebar visibility note: App.ListThreads deliberately hides "draft"
// threads (created but no items yet). A seeded thread without turns
// only appears in the sidebar after its first message lands, so live
// tests send first, then open the thread in the UI.
import { randomUUID } from 'node:crypto';
import { readdir } from 'node:fs/promises';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import type { Page } from '@playwright/test';
import { test, expect, type HarnessMockEvent, type SeedResult } from './fixtures.js';
import { setScenario, threadToolsScenario } from './thread-tools-helpers.js';

test('boots headless, serves the real SPA, answers harness RPCs', async ({ harness, page }) => {
  const info = await harness.rpc<{
    version: string;
    dbPath: string;
    mockProvider: string;
    mockForge: string;
  }>('HarnessInfo');
  expect(info.dbPath).toContain(harness.bootstrap.dataDir);
  expect(info.mockProvider).toBe(harness.bootstrap.mockProvider);
  expect(info.mockForge).not.toBe('');
  expect(info.mockForge).toBe(harness.bootstrap.mockForge);

  await harness.open(page);
  await expect(page).toHaveTitle('Agent Overflow');
  await expect(page.getByText('No projects yet')).toBeVisible();
});

test('seeded projects and history render in the UI', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'seeded-app',
        repo: { commits: [{ message: 'init', files: { 'README.md': '# Seeded\n' } }] },
        threads: [
          {
            title: 'Sorting question',
            turns: [
              {
                userText: 'How do I sort an array in JS?',
                items: [
                  { kind: 'assistant_text', summary: 'Use Array.prototype.sort with a comparator.' },
                ],
              },
            ],
          },
        ],
      },
    ],
  });
  expect(seed.projects[0].threadIds).toHaveLength(1);

  await harness.open(page);
  await page.getByText('Sorting question').click();
  await expect(page.getByText('How do I sort an array in JS?')).toBeVisible();
  await expect(page.getByText('Use Array.prototype.sort with a comparator.')).toBeVisible();
});

test('a live mock turn runs the full pipeline and renders', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'live-app', repo: {}, threads: [{ title: 'Live turn' }] }],
  });
  const threadId = seed.projects[0].threadIds[0];

  await harness.startSession(threadId);
  await harness.waitForEvent<HarnessMockEvent>(
    'harness:mock',
    (ev) => ev.report.kind === 'registered',
  );
  await harness.send(threadId, 'Say hello');

  // Deterministic wait on the wire, then semantic assertions in the DOM.
  await harness.waitForEvent('provider:turn_completed');
  await harness.open(page);
  await page.getByText('Live turn').click();
  await expect(page.getByText('Say hello')).toBeVisible();
  await expect(
    page.getByText('Hello! This reply is streaming from the mock provider (turn 1).'),
  ).toBeVisible();

  // Second turn: waitForEvent consumes matches, so this wait observes
  // the SECOND turn_completed — not the first one replayed from the
  // event log.
  await harness.send(threadId, 'Say hello again');
  await harness.waitForEvent('provider:turn_completed');
  await expect(
    page.getByText('Hello! This reply is streaming from the mock provider (turn 2).'),
  ).toBeVisible();
});

test('step-gated scenario advances frame by frame via HarnessMockCommand', async ({
  harness,
  page,
}) => {
  await harness.rpc('HarnessSetScenario', { name: 'step-gated' });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'gated-app', repo: {}, threads: [{ title: 'Gated turn' }] }],
  });
  const threadId = seed.projects[0].threadIds[0];

  await harness.startSession(threadId);
  const registered = await harness.waitForEvent<HarnessMockEvent>(
    'harness:mock',
    (ev) => ev.report.kind === 'registered',
  );
  expect(registered.scenario).toBe('step-gated');
  await harness.send(threadId, 'stream carefully');

  // The scenario parks at its first gate; the user message has landed,
  // so the thread is sidebar-visible while zero frames have streamed.
  await harness.waitForEvent<HarnessMockEvent>(
    'harness:mock',
    (ev) => ev.report.kind === 'waiting_signal' && ev.report.detail === 'block-start',
  );
  await harness.open(page);
  await page.getByText('Gated turn').click();
  await expect(page.getByText('stream carefully')).toBeVisible();
  await expect(page.getByText('First chunk.')).not.toBeVisible();

  const advance = (name: string) =>
    harness.rpc('HarnessMockCommand', registered.mockId, { type: 'advance', name });

  await advance('block-start');
  await harness.waitForEvent<HarnessMockEvent>(
    'harness:mock',
    (ev) => ev.report.kind === 'waiting_signal' && ev.report.detail === 'first-delta',
  );
  await advance('first-delta');
  await expect(page.getByText('First chunk.')).toBeVisible();
  await expect(page.getByText('Second chunk.')).not.toBeVisible();

  await advance('second-delta');
  await advance('finish');
  await harness.waitForEvent('provider:turn_completed');
  await expect(page.getByText('First chunk. Second chunk.')).toBeVisible();
});

test('reset returns the harness to a blank slate', async ({ harness, page }) => {
  const seedThrowaway = () =>
    harness.rpc<SeedResult>('HarnessSeed', {
      projects: [
        {
          name: 'throwaway',
          repo: {},
          threads: [
            {
              title: 'Doomed thread',
              turns: [{ userText: 'remember me', items: [] }],
            },
          ],
        },
      ],
    });
  await seedThrowaway();
  await harness.rpc('HarnessSetScenario', { name: 'step-gated' });
  await harness.open(page);
  await expect(page.getByText('Doomed thread')).toBeVisible();

  await harness.reset();
  await page.reload();
  await expect(page.getByText('No projects yet')).toBeVisible();
  await expect(page.getByText('Doomed thread')).not.toBeVisible();

  // Reset covers harness-owned state too: scenario rules are gone, and
  // the generated workspace was removed so the same project name seeds
  // cleanly again.
  const scenarios = await harness.rpc<{ rules: unknown[] }>('HarnessListScenarios');
  expect(scenarios.rules).toHaveLength(0);
  await seedThrowaway();
  await page.reload();
  await expect(page.getByText('Doomed thread')).toBeVisible();
});

// A command another computer ran here belongs to no project or thread, so
// the delete cascade keeps it; the reset forgets its receipt and its log,
// or the next test on a reused backend finds the previous test's job.
test('reset forgets the remote jobs another computer ran here', async ({ pairedHarness }) => {
  const { home, remote, computer } = pairedHarness;
  const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', { projects: [{ name: 'reset-remote-build', repo: {} }] });
  const seed = await home.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'reset-remote-caller', repo: {}, threads: [{ title: 'Builder', provider: 'claude' }] }],
  });
  const { path: cwd, threadIds } = seed.projects[0];
  await setScenario(
    home,
    cwd,
    threadToolsScenario({
      name: 'reset-remote-job',
      provider: 'claude',
      echoUserMessage: true,
      turns: [
        {
          steps: [
            {
              call: {
                server: 'ao-remote-tools',
                tool: 'remote_run',
                args: {
                  computer_id: computer,
                  project_id: remoteSeed.projects[0].projectId,
                  request_id: randomUUID(),
                  label: 'build',
                  argv: ['sh', '-c', 'echo built'],
                  wait_seconds: 0,
                },
              },
            },
          ],
          text: 'Started.',
        },
      ],
      afterTurns: 'silent',
    }),
  );
  await home.send(threadIds[0], 'run the build there');
  const started = await home.awaitMcpResult({ server: 'ao-remote-tools', tool: 'remote_run', cwd, timeoutMs: 60_000 });
  expect(started.report.isError, started.report.result).toBeFalsy();
  const receipts = () => {
    const conn = new DatabaseSync(join(remote.bootstrap.dataDir, 'agent-overflow.db'), { readOnly: true });
    try {
      return conn.prepare('SELECT state FROM remote_jobs').all().map((row) => row.state);
    } finally {
      conn.close();
    }
  };
  await expect.poll(receipts).toEqual(['succeeded']);
  const logs = join(remote.bootstrap.dataDir, 'remote-jobs');
  expect(await readdir(logs)).not.toEqual([]);

  await remote.reset();
  expect(receipts(), 'remote job receipts after the reset').toEqual([]);
  expect(await readdir(logs), 'remote job logs after the reset').toEqual([]);
});

test('a session-scoped scenario rule binds only after the session resumes', async ({
  harness,
}) => {
  // sessionRef is matched against the mock's registration ResumeRef, which
  // is argv-derived: it is EMPTY on a session's first spawn, because there
  // is nothing to resume yet. Proving that boundary needs a real restart —
  // no backend unit test can produce it — so this test does the whole
  // sequence: first spawn, read the provider session id off the thread,
  // install the session-scoped rule, restart, and watch the second spawn
  // pick it up.
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: 'session-scoped', repo: {}, threads: [{ title: 'Scoped thread' }] }],
  });
  const threadId = seed.projects[0].threadIds[0];

  // A catch-all rule, so the first spawn has something specific to match
  // and "the session rule won" cannot be confused with "the default ran".
  await harness.rpc('HarnessSetScenario', { name: 'thinking-then-text' });

  await harness.startSession(threadId);
  const firstSpawn = await harness.waitForEvent<HarnessMockEvent>(
    'harness:mock',
    (ev) => ev.report.kind === 'registered',
  );
  expect(firstSpawn.scenario).toBe('thinking-then-text');

  // The session id only exists once a turn has run against the provider.
  await harness.send(threadId, 'first turn');
  await harness.waitForEvent('provider:turn_completed');
  const thread = await harness.rpc<{ sessionRef: string }>('GetThread', threadId);
  expect(thread.sessionRef).not.toBe('');

  // Same provider, same workspace, narrower selector: this must beat the
  // catch-all on the resumed spawn.
  await harness.rpc('HarnessSetScenario', {
    name: 'streaming-text',
    sessionRef: thread.sessionRef,
  });

  await harness.stopSession(threadId);
  await harness.startSession(threadId);
  const resumedSpawn = await harness.waitForEvent<HarnessMockEvent>(
    'harness:mock',
    (ev) => ev.report.kind === 'registered',
  );
  expect(resumedSpawn.mockId).not.toBe(firstSpawn.mockId);
  expect(resumedSpawn.scenario).toBe('streaming-text');
});

test.describe('a spec that provokes page errors on purpose', () => {
  test.use({ expectPageErrors: true });

  test('reads every error its pages threw, across navigations and contexts', async ({
    browser,
    context,
    harness,
    page,
    pageErrors,
  }) => {
    const throwFrom = (target: Page, message: string) =>
      target.evaluate((text) => {
        setTimeout(() => {
          throw new Error(text);
        });
      }, message);

    await harness.open(page);
    await expect(page.getByText('No projects yet')).toBeVisible();
    await throwFrom(page, 'collector probe before reload');
    await expect.poll(() => pageErrors.length).toBe(1);

    await page.reload();
    await expect(page.getByText('No projects yet')).toBeVisible();
    await throwFrom(page, 'collector probe after reload');
    await expect.poll(() => pageErrors.length).toBe(2);

    const second = await context.newPage();
    await throwFrom(second, 'collector probe from a second page');
    await expect.poll(() => pageErrors.length).toBe(3);

    const own = await browser.newContext();
    try {
      await throwFrom(await own.newPage(), 'collector probe from a spec-created context');
      await expect.poll(() => pageErrors.length).toBe(4);
    } finally {
      await own.close();
    }

    const standalone = await browser.newPage();
    try {
      await throwFrom(standalone, 'collector probe from browser.newPage');
      await expect.poll(() => pageErrors.length).toBe(5);
    } finally {
      await standalone.close();
    }
    expect(pageErrors[0]).toContain('collector probe before reload');
    expect(pageErrors[1]).toContain('collector probe after reload');
    expect(pageErrors[2]).toContain('collector probe from a second page');
    expect(pageErrors[3]).toContain('collector probe from a spec-created context');
    expect(pageErrors[4]).toContain('collector probe from browser.newPage');
  });
});
