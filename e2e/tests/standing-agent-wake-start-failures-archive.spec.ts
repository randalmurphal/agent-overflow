// Archiving or stopping a thread whose session will not start
// (docs/specs/standing-agents.md, "Wake supervisor"), end to end on both
// mock providers.
//
// Coverage: archiving a thread whose start failed withdrawing its held wake
// and send, and returning a finished remote job's held completion to its
// watch for delivery after the unarchive; and a Stop on a held remote
// completion's incoming row dismissing it for good.
import { randomUUID } from 'node:crypto';
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

import { test, expect, type SeedResult } from './fixtures.js';
import { harnessTiming, launchHarness, type HarnessMockEventData } from '../src/harness.js';
import { startTogether } from './launch-helpers.js';
import { pairBuildBox } from './build-box-helpers.js';
import { agentsBody, openAgents } from './agents-tray-helpers.js';
import {
  awaitToolAnswer,
  awaitTurnCompleted,
  setScenario,
  threadToolsScenario,
  type ProviderName,
} from './thread-tools-helpers.js';
import {
  runHere,
  SAY_SCRIPT,
  sayControls,
  startBreaker,
  wakeInput,
  laterMessage,
  countInputs,
  threadSend,
  completionRows,
  openRunsFor,
  shoot,
  dbWakes,
  type NotificationSend,
} from './standing-agent-wake-helpers.js';

// Archiving a thread takes back what the app queued for it whether or not a
// session is live: a wake and an outside send held behind a failed start do
// not reach the agent when the person unarchives the thread and starts it.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: archiving a thread whose start failed withdraws its held wake and send`, async ({ page }) => {
    test.setTimeout(150_000);
    const harness = await launchHarness();
    let breaker: ReturnType<typeof startBreaker> | undefined;
    try {
      await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
      const dataDir = harness.bootstrap.dataDir;
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: `wakes-archive-held-${provider}`, repo: {}, threads: [{ title: 'Shelved starter', provider }] }],
      });
      const { path: project, threadIds } = seed.projects[0];
      const thread = threadIds[0];
      await harness.rpc('UpdateSettings', { assistantsEnabled: true });
      const { home } = await harness.rpc<{ home: string }>('HarnessMakeAssistant', thread);
      await writeFile(join(project, 'say.sh'), SAY_SCRIPT);
      const { say } = sayControls(project);
      const b = startBreaker(harness, provider, home);
      breaker = b;
      await setScenario(
        harness,
        home,
        threadToolsScenario({
          name: `wakes-archive-held-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [
            {
              steps: [
                {
                  call: {
                    tool: 'thread_watch',
                    args: { label: 'tick', command: runHere('say.sh'), every_seconds: 1, cwd: project },
                  },
                },
              ],
              text: 'Watching tick.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await harness.send(thread, 'watch tick');
      const ack = await awaitToolAnswer(harness, { tool: 'thread_watch', cwd: home, timeoutMs: 60_000 });
      expect(ack.isError, ack.text).toBe(false);
      await awaitTurnCompleted(harness, thread);

      const startFailure = (retract: boolean) => (data: NotificationSend) =>
        data.id === `session-start:${thread}` && Boolean(data.retract) === retract;
      const queued = () => {
        const db = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
        try {
          return (
            db.prepare(`SELECT send_id FROM flush_queue_items WHERE thread_id = ? ORDER BY enqueued_at, rowid`).all(thread) as {
              send_id: string;
            }[]
          ).map((row) => row.send_id.split(':')[0]);
        } finally {
          db.close();
        }
      };
      const notice =
        'A message sent with agent-overflow thread send was not delivered: the thread was archived before the agent took it in. The script that sent it can send it again.';
      const notices = () => {
        const db = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
        try {
          return (
            db
              .prepare(`SELECT COUNT(*) AS n FROM items WHERE thread_id = ? AND kind = 'notification' AND summary = ?`)
              .get(thread, notice) as { n: number }
          ).n;
        } finally {
          db.close();
        }
      };

      // A wake and an outside send held behind a failed start.
      await harness.stopSession(thread);
      await b.brk();
      await say('report 1');
      await harness.waitForEvent<NotificationSend>('notification:send', startFailure(false), 60_000);
      const sent = await threadSend(dataDir, [thread, 'deploy 13 is done']);
      expect(sent.stderr).toBe('');
      expect(sent.code).toBe(0);
      await expect.poll(queued, { timeout: 15_000 }).toEqual(['agent-wake', 'agent-send']);

      // Archived while stopped: both come back out of the queue, the watch
      // is cancelled and the send leaves its notice.
      await harness.rpc('ArchiveThread', thread);
      await expect.poll(queued, { timeout: 15_000 }).toEqual([]);
      await expect.poll(notices, { timeout: 15_000 }).toBe(1);
      expect(dbWakes(dataDir, thread)).toEqual([
        { kind: 'watch', label: 'tick', state: 'cancelled', last_outcome: 'cancelled: the thread was archived' },
      ]);

      // Unarchived and mended, the person's start delivers neither.
      await harness.rpc('UnarchiveThread', thread);
      await b.mend();
      await setScenario(
        harness,
        home,
        threadToolsScenario({
          name: `wakes-archive-held-mended-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [{ text: 'Nothing waiting.' }],
          afterTurns: 'silent',
        }),
      );
      const withdrawn = harness.waitForEvent<NotificationSend>('notification:send', startFailure(true), 60_000);
      await harness.startSession(thread);
      await withdrawn;
      await harness.send(thread, 'anything waiting?');
      await wakeInput(harness, home, 'anything waiting?');
      await awaitTurnCompleted(harness, thread);
      expect(countInputs(harness, home, 'Watch "tick" reported.')).toBe(0);
      expect(countInputs(harness, home, 'deploy 13 is done')).toBe(0);
      expect(queued()).toEqual([]);
      expect(notices()).toBe(1);

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Shelved starter', { exact: true }).click();
      await shoot(page, `${provider}-archive-withdraws-held-wake-and-send.png`, page.getByText(notice));
    } finally {
      await breaker?.cleanup();
      await harness.close();
    }
  });
}

// A finished remote job's completion held behind a failed start is the
// thread's result, not the app's chatter: archiving takes it back out of the
// queue and returns it to the job's watch, nothing delivers it while the
// thread is archived, and it arrives once after the thread is unarchived.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: archiving a thread whose start failed keeps its held remote completion for the unarchive`, async ({
    page,
  }) => {
    test.setTimeout(180_000);
    const [harness, remote] = await startTogether(launchHarness(), launchHarness());
    let breaker: ReturnType<typeof startBreaker> | undefined;
    try {
      await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
      const dataDir = harness.bootstrap.dataDir;
      const computer = await pairBuildBox(harness, remote);
      const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: `remote-build-${provider}`, repo: {} }],
      });
      const { projectId: remoteProject, path: remotePath } = remoteSeed.projects[0];
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: `remote-held-${provider}`, repo: {}, threads: [{ title: 'Remote builder', provider }] }],
      });
      const { path: cwd, threadIds } = seed.projects[0];
      const thread = threadIds[0];
      const b = startBreaker(harness, provider, cwd);
      breaker = b;
      const requestId = randomUUID();
      const release = join(remotePath, 'build.release');
      await setScenario(
        harness,
        cwd,
        threadToolsScenario({
          name: `remote-held-${provider}`,
          provider,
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
                      project_id: remoteProject,
                      request_id: requestId,
                      label: 'nightly build',
                      argv: ['sh', '-c', `while [ ! -f '${release}' ]; do sleep 0.1; done; echo 'build 812 finished: green'`],
                      wait_seconds: 0,
                    },
                  },
                },
              ],
              text: 'The build runs on Build box.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await harness.send(thread, 'run the nightly build on the build box');
      const started = await harness.awaitMcpResult({ server: 'ao-remote-tools', tool: 'remote_run', cwd, timeoutMs: 60_000 });
      expect(started.report.isError, started.report.result).toBeFalsy();
      expect(started.report.result).toContain('"backgrounded":true');
      await awaitTurnCompleted(harness, thread);

      const startFailure = (retract: boolean) => (data: NotificationSend) =>
        data.id === `session-start:${thread}` && Boolean(data.retract) === retract;
      const queued = () => {
        const db = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
        try {
          return (
            db.prepare(`SELECT send_id FROM flush_queue_items WHERE thread_id = ? ORDER BY enqueued_at, rowid`).all(thread) as {
              send_id: string;
            }[]
          ).map((row) => row.send_id.split(':')[0]);
        } finally {
          db.close();
        }
      };
      const watch = () => {
        const db = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
        try {
          return (
            db.prepare(`SELECT notification FROM remote_watches WHERE request_id = ?`).get(requestId) as {
              notification: string;
            }
          ).notification;
        } finally {
          db.close();
        }
      };
      const completion = `request_id: ${requestId}`;

      // The job finishes while the thread's start fails: its completion is
      // held in the queue.
      await harness.stopSession(thread);
      await b.brk();
      await writeFile(release, '');
      await harness.waitForEvent<NotificationSend>('notification:send', startFailure(false), 60_000);
      await expect.poll(queued, { timeout: 15_000 }).toEqual(['remote-completion']);
      expect(watch()).toBe('queued');

      // Archived: the completion goes back to its watch, which waits for
      // the unarchive. The watcher's due query skipping an archived
      // thread's watches is internal/store's
      // TestWithdrawnRemoteCompletionIsOwedAgainOnceItsThreadIsUnarchived.
      await harness.rpc('ArchiveThread', thread);
      await expect.poll(queued, { timeout: 15_000 }).toEqual([]);
      expect(watch()).toBe('pending');
      expect(countInputs(harness, cwd, completion)).toBe(0);

      // Unarchived and mended, the watcher delivers it, once.
      await setScenario(
        harness,
        cwd,
        threadToolsScenario({
          name: `remote-held-mended-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [{ text: 'Build 812 is green.' }],
          afterTurns: 'silent',
        }),
      );
      await b.mend();
      await harness.rpc('UnarchiveThread', thread);
      const input = await wakeInput(harness, cwd, completion);
      expect(input.report.input).toContain('Remote job finished on Build box: nightly build');
      expect(input.report.input).toContain('build 812 finished: green');
      await awaitTurnCompleted(harness, thread);
      expect(countInputs(harness, cwd, completion)).toBe(1);
      expect(queued()).toEqual([]);
      expect(watch()).toBe('queued');

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Remote builder', { exact: true }).click();
      await openRunsFor(page, completionRows(page).last());
      await shoot(
        page,
        `${provider}-archive-keeps-held-remote-completion.png`,
        completionRows(page).last(),
      );
    } finally {
      await breaker?.cleanup();
      await Promise.allSettled([harness.close(), remote.close()]);
    }
  });

  test(`${provider}: a Stop on a held remote completion's incoming row dismisses it for good`, async ({ page }) => {
    test.setTimeout(180_000);
    // The watcher's pass over its due list is part of the barrier below, so
    // its cadence is the spec's.
    const WATCH_POLL_MS = 1_000;
    const [harness, remote] = await startTogether(
      launchHarness({ env: harnessTiming({ 'remote-watch-poll': `${WATCH_POLL_MS}ms` }) }),
      launchHarness(),
    );
    let breaker: ReturnType<typeof startBreaker> | undefined;
    try {
      await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
      const dataDir = harness.bootstrap.dataDir;
      const computer = await pairBuildBox(harness, remote);
      const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: `remote-build-${provider}`, repo: {} }],
      });
      const { projectId: remoteProject, path: remotePath } = remoteSeed.projects[0];
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: `remote-stopped-${provider}`, repo: {}, threads: [{ title: 'Remote builder', provider }] }],
      });
      const { path: cwd, threadIds } = seed.projects[0];
      const thread = threadIds[0];
      const b = startBreaker(harness, provider, cwd);
      breaker = b;
      const requestId = randomUUID();
      // A job that runs for the whole test: the watcher observes it on every
      // pass, which is how the barrier below sees a pass happen.
      const controlId = randomUUID();
      const release = join(remotePath, 'build.release');
      const remoteRun = (id: string, label: string, argv: string[]) => ({
        call: {
          server: 'ao-remote-tools',
          tool: 'remote_run',
          args: { computer_id: computer, project_id: remoteProject, request_id: id, label, argv, wait_seconds: 0 },
        },
      });
      await setScenario(
        harness,
        cwd,
        threadToolsScenario({
          name: `remote-stopped-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [
            {
              steps: [
                remoteRun(requestId, 'nightly build', ['sh', '-c', `while [ ! -f '${release}' ]; do sleep 0.1; done; echo 'build 812 finished: green'`]),
                remoteRun(controlId, 'soak test', ['sh', '-c', `while [ ! -f '${join(remotePath, 'soak.release')}' ]; do sleep 0.1; done`]),
              ],
              text: 'The build runs on Build box.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await harness.send(thread, 'run the nightly build on the build box');
      const started = await harness.awaitMcpResult({ server: 'ao-remote-tools', tool: 'remote_run', cwd, timeoutMs: 60_000 });
      expect(started.report.isError, started.report.result).toBeFalsy();
      await awaitTurnCompleted(harness, thread);

      const startFailure = (data: NotificationSend) => data.id === `session-start:${thread}` && !data.retract;
      const db = <T,>(read: (conn: DatabaseSync) => T): T => {
        const conn = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
        try {
          return read(conn);
        } finally {
          conn.close();
        }
      };
      const queued = () => db((conn) => (conn.prepare(`SELECT send_id FROM flush_queue_items WHERE thread_id = ?`).all(thread) as {
        send_id: string;
      }[]).map((row) => row.send_id.split(':')[0]));
      const watch = () => db((conn) => conn.prepare(`SELECT notification, wake_issue FROM remote_watches WHERE request_id = ?`).get(requestId) as {
        notification: string;
        wake_issue: string;
      });
      const completion = `request_id: ${requestId}`;

      // The job finishes while the thread's start fails: its completion is
      // held in the queue, an incoming row in the Agents tray.
      await harness.stopSession(thread);
      await b.brk();
      await writeFile(release, '');
      await harness.waitForEvent<NotificationSend>('notification:send', startFailure, 60_000);
      await expect.poll(queued, { timeout: 15_000 }).toEqual(['remote-completion']);
      await harness.open(page);
      await openAgents(page, 'Remote builder');
      const incoming = agentsBody(page).getByTestId('agent-incoming-row');
      await expect(incoming).toHaveCount(1);
      await expect(incoming).toHaveAttribute('data-kind', 'wake');

      // Stopped, it is dismissed on its watch, not handed back: nothing is
      // queued.
      await incoming.getByTestId('agent-incoming-row-stop').click();
      await expect(page.getByTestId('toast').filter({ hasText: /Withdrew .* before this thread's agent read it\./ })).toBeVisible({ timeout: 30_000 });
      await expect(incoming).toHaveCount(0);
      expect(queued()).toEqual([]);
      expect(watch()).toEqual({ notification: 'dismissed', wake_issue: 'The user withdrew it from the queue before the agent read it.' });

      // A mended start still never receives it, and remote_jobs keeps the
      // result. The barrier is a watcher pass that read its due list once
      // the dismissed watch's next check had come, then the person's
      // message: a completion that pass queued reaches the session before
      // it. The running soak test is observed on every pass, each booking
      // its next check WATCH_POLL_MS after the observation, so a booking
      // that far past the due moment is a pass after it, and the change
      // after that is a pass that began after it.
      const nextCheck = (id: string) =>
        db((conn) => (conn.prepare(`SELECT next_check FROM remote_watches WHERE request_id = ?`).get(id) as { next_check: number }).next_check);
      const due = nextCheck(requestId);
      await b.mend();
      await setScenario(harness, cwd, threadToolsScenario({
        name: `remote-stopped-mended-${provider}`, provider, echoUserMessage: true, turns: [{ text: 'Nothing to read.' }], afterTurns: 'silent',
      }));
      const delivered = harness.watchEvents<HarnessMockEventData>(
        'harness:mock',
        (ev) => ev.report.kind === 'user_input' && ev.cwd === cwd && (ev.report.input ?? '').includes(completion),
      );
      await delivered.expectNoneThrough(async () => {
        await harness.startSession(thread);
        await expect.poll(() => nextCheck(controlId), { timeout: 30_000 }).toBeGreaterThanOrEqual(due + WATCH_POLL_MS);
        const after = nextCheck(controlId);
        await expect.poll(() => nextCheck(controlId), { timeout: 30_000 }).not.toBe(after);
        await laterMessage(harness, thread, cwd, 'anything new from the build box?');
      }, 'the dismissed completion reached the mended session');
      expect(queued()).toEqual([]);
      await expect(incoming).toHaveCount(0);
      const jobs = await harness.rpc<{ requestId: string; notification: string; receipt: { state: string } }[]>('ListThreadRemoteCommands', thread);
      const job = jobs.find((j) => j.requestId === requestId);
      expect(job?.notification).toBe('dismissed');
      expect(job?.receipt.state).not.toBe('running');
    } finally {
      await breaker?.cleanup();
      await Promise.allSettled([harness.close(), remote.close()]);
    }
  });
}
