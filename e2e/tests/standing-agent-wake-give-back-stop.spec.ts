// Answers and remote completions a Stop or an archive takes back
// (docs/specs/standing-agents.md, "Wake supervisor"), end to end on both
// mock providers.
//
// Coverage: a Codex answer queued while an archive waits behind a start
// going back to its request; a person's Stop giving a dropped answer back to
// its request, owed and disarmed, and a dropped remote completion back to
// its watch, which delivers it again; archiving just after a remote job
// finished, before the watcher read the finish, cancelling the job still
// running and keeping the finished one's result for the unarchive; and
// forgetting a computer naming the results it discards for archived
// threads and discarding them, and a copy of such a thread refused with the
// cause.
import { randomUUID } from 'node:crypto';
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

import { test, expect, type SeedResult } from './fixtures.js';
import {
  harnessTiming,
  launchHarness,
  type HarnessApp,
  type HarnessMockEventData,
} from '../src/harness.js';
import { startTogether } from './launch-helpers.js';
import { pairBuildBox } from './build-box-helpers.js';
import {
  advanceGate,
  awaitGate,
  awaitToolAnswer,
  awaitTurnCompleted,
  FOOTER_TOKEN_PATTERN,
  setScenario,
  threadToolsScenario,
  type ProviderName,
} from './thread-tools-helpers.js';
import {
  startBreaker,
  wakeInput,
  laterMessage,
  countInputs,
  completionRows,
  openRunsFor,
  shoot,
  type NotificationSend,
} from './standing-agent-wake-helpers.js';
import { inputWith } from './standing-agent-wake-give-back-helpers.js';

// A thread request's answer that arrives while a person's archive waits
// behind a start is written before the archive's flip, and the start's own
// flush hands it to a dispatch queued behind the archive too. The archive
// stops the session the start brought up and takes the answer back to its
// request: owed, disarmed and still readable with thread_status. Nothing of
// it reaches the agent, then or once the thread is unarchived and started.
// Codex only: Claude's start ends at the spawn and does not wait on the CLI,
// so the mock cannot hold it, and the archive never waits behind one.
test('codex: an answer queued while an archive waits behind a start goes back to its request', async ({ page }) => {
  test.setTimeout(180_000);
  const ANSWER = 'The release notes are ready: three fixes and one feature.';
  const harness = await launchHarness();
  try {
    const dataDir = harness.bootstrap.dataDir;
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [
        { name: 'wakes-archive-answer-caller', repo: {}, threads: [{ title: 'Weekly planner', provider: 'codex' }] },
        { name: 'wakes-archive-answer-target', repo: {}, threads: [{ title: 'Release notes', provider: 'claude' }] },
      ],
    });
    const callerPath = seed.projects[0].path;
    const caller = seed.projects[0].threadIds[0];
    const targetPath = seed.projects[1].path;
    const target = seed.projects[1].threadIds[0];
    await setScenario(
      harness,
      targetPath,
      threadToolsScenario({
        name: 'wakes-archive-answer-target',
        provider: 'claude',
        turns: [
          {
            steps: [
              { capture: { var: 'TOKEN', from: '${USER_INPUT}', pattern: FOOTER_TOKEN_PATTERN } },
              { gate: 'answer' },
              { call: { tool: 'thread_reply', args: { token: '${TOKEN}', text: ANSWER } } },
            ],
            text: 'Replied.',
          },
        ],
        afterTurns: 'silent',
      }),
    );
    await setScenario(
      harness,
      callerPath,
      threadToolsScenario({
        name: 'wakes-archive-answer-caller',
        provider: 'codex',
        echoUserMessage: true,
        turns: [
          {
            steps: [
              {
                call: {
                  tool: 'thread_send',
                  args: { thread_id: target, message: 'Draft the release notes.', wait_seconds: 0, notify: true },
                },
              },
            ],
            text: 'Asked for the notes.',
          },
        ],
        afterTurns: 'silent',
      }),
    );
    await harness.startSession(caller);
    const first = await harness.waitForEvent<HarnessMockEventData>(
      'harness:mock',
      (ev) => ev.report.kind === 'registered' && ev.cwd === callerPath,
    );
    await harness.send(caller, 'ask for the release notes');
    const sent = await awaitToolAnswer<{ token: string; outcome: string; notify: boolean }>(harness, {
      tool: 'thread_send',
      cwd: callerPath,
      timeoutMs: 60_000,
    });
    expect(sent.isError, sent.text).toBe(false);
    expect(sent.value!.outcome).toBe('backgrounded');
    expect(sent.value!.notify).toBe(true);
    const token = sent.value!.token;
    await awaitTurnCompleted(harness, caller);
    const responder = await awaitGate(harness, 'answer', targetPath);
    await harness.stopSession(caller);

    const db = () => new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
    const queued = () => {
      const conn = db();
      try {
        return (
          conn.prepare(`SELECT send_id FROM flush_queue_items WHERE thread_id = ? ORDER BY enqueued_at, rowid`).all(caller) as {
            send_id: string;
          }[]
        ).map((row) => row.send_id);
      } finally {
        conn.close();
      }
    };
    const request = () => {
      const conn = db();
      try {
        return conn
          .prepare(`SELECT delivered_at IS NOT NULL AS delivered, delivered_how AS how, notify FROM thread_requests WHERE token = ?`)
          .get(token) as { delivered: number; how: string; notify: number };
      } finally {
        conn.close();
      }
    };
    const archived = () => {
      const conn = db();
      try {
        return (conn.prepare(`SELECT archived FROM threads WHERE id = ?`).get(caller) as { archived: number }).archived;
      } finally {
        conn.close();
      }
    };

    // The person's start is held at the handshake, holding the thread's
    // action lock, and the person archives the thread while it is.
    await setScenario(harness, callerPath, {
      ...threadToolsScenario({
        name: 'wakes-archive-answer-held',
        provider: 'codex',
        echoUserMessage: true,
        turns: [{ text: 'Started.' }],
        afterTurns: 'silent',
      }),
      startupGate: 'held-start',
    });
    let settled = '';
    const starting = harness.startSession(caller, { timeoutMs: 60_000 }).then(() => (settled ||= 'start'));
    const held = await awaitGate(harness, 'held-start', callerPath);
    expect(held.mockId).not.toBe(first.mockId);
    const archiving = harness.rpcWithin(60_000, 'ArchiveThread', caller).then(() => (settled ||= 'archive'));

    // The answer arrives: its wake is written while the thread is still
    // unarchived, before the archive's flip.
    await advanceGate(harness, responder.mockId, 'answer');
    await expect.poll(queued, { timeout: 15_000 }).toEqual([`thread-wake:${token}`]);
    expect(request()).toEqual({ delivered: 1, how: 'queued', notify: 1 });
    expect(archived()).toBe(0);
    expect(settled, 'the held start and the archive were both still waiting when the answer was queued').toBe('');

    await advanceGate(harness, held.mockId, 'held-start');
    await Promise.all([starting, archiving]);
    expect({ queued: queued(), request: request(), archived: archived() }).toEqual({
      queued: [],
      request: { delivered: 0, how: '', notify: 0 },
      archived: 1,
    });
    expect((await harness.rpc<unknown[] | null>('GetQueueState', caller)) ?? []).toEqual([]);
    expect(countInputs(harness, callerPath, ANSWER)).toBe(0);
    // The dispatch the start's flush queued behind the archive already waits
    // on the thread's action lock, which the unarchive and the start below
    // take after it: a row it put back would be in the queue they flush, and
    // the start would deliver it before the person's message.

    // Unarchived and started, the thread gets nothing it did not ask for; the
    // agent still reads the answer with thread_status.
    await setScenario(
      harness,
      callerPath,
      threadToolsScenario({
        name: 'wakes-archive-answer-unarchived',
        provider: 'codex',
        echoUserMessage: true,
        // The mock numbers tool calls per process, so this one names its own
        // id rather than take the first process's thread_send row.
        turns: [
          {
            steps: [{ call: { tool: 'thread_status', args: { tokens: [token] }, toolUseId: 'status-after-unarchive' } }],
            text: 'Read the notes.',
          },
        ],
        afterTurns: 'silent',
      }),
    );
    await harness.rpc('UnarchiveThread', caller);
    await harness.send(caller, 'did the notes come back?');
    const status = await awaitToolAnswer<{ requests?: { token: string; answer?: string; delivered?: string }[] }>(harness, {
      tool: 'thread_status',
      cwd: callerPath,
      timeoutMs: 60_000,
    });
    expect(status.isError, status.text).toBe(false);
    expect(status.value!.requests![0].token).toBe(token);
    expect(status.value!.requests![0].answer).toContain(ANSWER);
    await awaitTurnCompleted(harness, caller);
    expect(countInputs(harness, callerPath, ANSWER)).toBe(0);
    expect(queued()).toEqual([]);

    await harness.open(page);
    await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
    await shoot(page, 'codex-archive-takes-back-a-queued-answer.png', page.getByText('Read the notes.').last());
  } finally {
    await harness.close();
  }
});

// A person's Stop drops the thread's whole queue. An answer it dropped goes
// back to its request, owed and disarmed: nothing delivers it again or
// starts the session for it, and thread_status returns it. A wake that
// reaches a running session leaves the queue as it is sent, so the answer
// is held in the queue behind a start that failed.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: a Stop gives a dropped answer back to its request`, async ({ page }) => {
    test.setTimeout(150_000);
    const ANSWER = 'The release notes are ready: two fixes and a new export.';
    const harness = await launchHarness();
    let breaker: ReturnType<typeof startBreaker> | undefined;
    try {
      await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
      const dataDir = harness.bootstrap.dataDir;
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [
          { name: 'wakes-stop-answer-caller', repo: {}, threads: [{ title: 'Weekly planner', provider }] },
          { name: 'wakes-stop-answer-target', repo: {}, threads: [{ title: 'Release notes', provider: 'claude' }] },
        ],
      });
      const callerPath = seed.projects[0].path;
      const caller = seed.projects[0].threadIds[0];
      const targetPath = seed.projects[1].path;
      const target = seed.projects[1].threadIds[0];
      await setScenario(
        harness,
        targetPath,
        threadToolsScenario({
          name: 'wakes-stop-answer-target',
          provider: 'claude',
          turns: [
            {
              steps: [
                { capture: { var: 'TOKEN', from: '${USER_INPUT}', pattern: FOOTER_TOKEN_PATTERN } },
                { gate: 'answer' },
                { call: { tool: 'thread_reply', args: { token: '${TOKEN}', text: ANSWER } } },
              ],
              text: 'Replied.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await setScenario(
        harness,
        callerPath,
        threadToolsScenario({
          name: `wakes-stop-answer-caller-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [
            {
              steps: [
                {
                  call: {
                    tool: 'thread_send',
                    args: { thread_id: target, message: 'Draft the release notes.', wait_seconds: 0, notify: true },
                  },
                },
              ],
              text: 'Asked for the notes.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await harness.send(caller, 'ask for the release notes');
      const sent = await awaitToolAnswer<{ token: string; outcome: string; notify: boolean }>(harness, {
        tool: 'thread_send',
        cwd: callerPath,
        timeoutMs: 60_000,
      });
      expect(sent.isError, sent.text).toBe(false);
      expect(sent.value!.outcome).toBe('backgrounded');
      expect(sent.value!.notify).toBe(true);
      const token = sent.value!.token;
      await awaitTurnCompleted(harness, caller);
      const responder = await awaitGate(harness, 'answer', targetPath);

      const db = () => new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
      const queued = () => {
        const conn = db();
        try {
          return (
            conn.prepare(`SELECT send_id FROM flush_queue_items WHERE thread_id = ? ORDER BY enqueued_at, rowid`).all(caller) as {
              send_id: string;
            }[]
          ).map((row) => row.send_id);
        } finally {
          conn.close();
        }
      };
      const request = () => {
        const conn = db();
        try {
          return conn
            .prepare(`SELECT delivered_at IS NOT NULL AS delivered, delivered_how AS how, notify FROM thread_requests WHERE token = ?`)
            .get(token) as { delivered: number; how: string; notify: number };
        } finally {
          conn.close();
        }
      };

      // The answer arrives while the caller's start fails: its wake is held
      // in the queue.
      await harness.stopSession(caller);
      const b = startBreaker(harness, provider, callerPath);
      breaker = b;
      await b.brk();
      await advanceGate(harness, responder.mockId, 'answer');
      await harness.waitForEvent<NotificationSend>(
        'notification:send',
        (data) => data.id === `session-start:${caller}` && !data.retract,
        60_000,
      );
      await expect.poll(queued, { timeout: 15_000 }).toEqual([`thread-wake:${token}`]);
      expect(request()).toEqual({ delivered: 1, how: 'queued', notify: 1 });

      // Mended first, so a start the Stop made would deliver the wake to the
      // agent, and the agent then reads the answer with thread_status. The
      // mock numbers tool calls per process, so this one names its own id
      // rather than take the first process's thread_send row.
      await b.mend();
      await setScenario(
        harness,
        callerPath,
        threadToolsScenario({
          name: `wakes-stop-answer-mended-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [
            {
              steps: [{ call: { tool: 'thread_status', args: { tokens: [token] }, toolUseId: 'status-after-stop' } }],
              text: 'Read the notes.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await harness.stopSession(caller);
      expect({ queued: queued(), request: request() }).toEqual({ queued: [], request: { delivered: 0, how: '', notify: 0 } });
      expect((await harness.rpc<unknown[] | null>('GetQueueState', caller)) ?? []).toEqual([]);
      expect(countInputs(harness, callerPath, ANSWER)).toBe(0);
      // The start below is the barrier: an answer the Stop left queued, or a
      // start of its own, reaches the session before the person's message.

      await harness.startSession(caller);
      await harness.send(caller, 'did the notes come back?');
      const status = await awaitToolAnswer<{ requests?: { token: string; answer?: string }[] }>(harness, {
        tool: 'thread_status',
        cwd: callerPath,
        timeoutMs: 60_000,
      });
      expect(status.isError, status.text).toBe(false);
      expect(status.value!.requests![0].token).toBe(token);
      expect(status.value!.requests![0].answer).toContain(ANSWER);
      await awaitTurnCompleted(harness, caller);
      expect(countInputs(harness, callerPath, ANSWER)).toBe(0);
      expect(queued()).toEqual([]);

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
      await shoot(page, `${provider}-stop-returns-a-dropped-answer.png`, page.getByText('Read the notes.').last());
    } finally {
      await breaker?.cleanup();
      await harness.close();
    }
  });
}

// A remote job's completion a Stop dropped goes back to its watch, and the
// watcher delivers it again and starts the session for it, as it does for a
// completion that finishes after the Stop. The completion is held in the
// queue behind a start that failed.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: a Stop gives a dropped remote completion back to its watch, which delivers it again`, async ({ page }) => {
    test.setTimeout(180_000);
    const [harness, remote] = await startTogether(launchHarness(), launchHarness());
    let breaker: ReturnType<typeof startBreaker> | undefined;
    try {
      await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
      const dataDir = harness.bootstrap.dataDir;
      const computer = await pairBuildBox(harness, remote);
      const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', { projects: [{ name: 'remote-stop-build', repo: {} }] });
      const { projectId: remoteProject, path: remotePath } = remoteSeed.projects[0];
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: 'remote-stop', repo: {}, threads: [{ title: 'Remote builder', provider }] }],
      });
      const { path: cwd, threadIds } = seed.projects[0];
      const thread = threadIds[0];
      const requestId = randomUUID();
      const release = join(remotePath, 'build.release');
      await setScenario(
        harness,
        cwd,
        threadToolsScenario({
          name: `remote-stop-${provider}`,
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
          return (db.prepare(`SELECT notification FROM remote_watches WHERE request_id = ?`).get(requestId) as { notification: string })
            .notification;
        } finally {
          db.close();
        }
      };
      const completion = `request_id: ${requestId}`;

      // The job finishes while the thread's start fails: its completion is
      // held in the queue.
      await harness.stopSession(thread);
      const b = startBreaker(harness, provider, cwd);
      breaker = b;
      await b.brk();
      await writeFile(release, '');
      await harness.waitForEvent<NotificationSend>(
        'notification:send',
        (data) => data.id === `session-start:${thread}` && !data.retract,
        60_000,
      );
      await expect.poll(queued, { timeout: 15_000 }).toEqual(['remote-completion']);
      expect(watch()).toBe('queued');

      // Mended first, so the start the watcher makes delivers the completion.
      await b.mend();
      await setScenario(
        harness,
        cwd,
        threadToolsScenario({
          name: `remote-stop-mended-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [{ text: 'Build 812 is green.' }],
          afterTurns: 'silent',
        }),
      );
      // Every delivery from the Stop on is counted, however soon it comes.
      const deliveries = harness.watchEvents('harness:mock', inputWith(cwd, completion));
      await harness.stopSession(thread);
      // Back at its watch, or already queued again by the watcher's next
      // pass; never queued with nothing left to deliver it.
      const watched = watch();
      const rows = queued();
      const inputs = countInputs(harness, cwd, completion);
      const truthful =
        (watched === 'pending' && rows.length === 0) || (watched === 'queued' && (rows.length === 1 || inputs === 1));
      expect(truthful, `after the Stop: watch ${watched}, queue ${JSON.stringify(rows)}, ${inputs} deliveries`).toBe(true);

      // The watcher delivers it again and starts the session for it, once.
      const input = await wakeInput(harness, cwd, completion, 30_000);
      expect(input.report.input).toContain('Remote job finished on Build box: nightly build');
      expect(input.report.input).toContain('build 812 finished: green');
      await awaitTurnCompleted(harness, thread);
      // Queued, the watch is out of the watcher's due list; a delivery
      // already on its way reaches the session before a later message.
      expect(queued()).toEqual([]);
      expect(watch()).toBe('queued');
      await deliveries.expectExactlyThrough(1, () => laterMessage(harness, thread, cwd), 'the completion was not delivered once');

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Remote builder', { exact: true }).click();
      await openRunsFor(page, completionRows(page).last());
      await shoot(page, `${provider}-stop-returns-a-dropped-remote-completion.png`, completionRows(page).last());
    } finally {
      await breaker?.cleanup();
      await Promise.allSettled([harness.close(), remote.close()]);
    }
  });
}

/** Harness timing whose remote-job watcher checks a running job every two minutes. */
const WATCHER_PAUSED = { env: harnessTiming({ 'remote-watch-poll': '120s' }) };

/**
 * Pairs `remote` as Build box, starts a build and a soak test on it from a
 * thread, and archives the thread just after the build finishes there,
 * before the watcher's next check reads the finish: the build's job is
 * released right after a check, and `harness` was launched with
 * WATCHER_PAUSED, so the next check is minutes away. The archive cancels
 * the soak test and keeps the build's result, read from the cancel's
 * reply, for the unarchive.
 */
async function archiveJustAfterARemoteFinish(provider: ProviderName, harness: HarnessApp, remote: HarnessApp, title: string) {
  await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
  const computer = await pairBuildBox(harness, remote);
  const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', { projects: [{ name: `remote-finish-${provider}`, repo: {} }] });
  const { projectId: remoteProject, path: remotePath } = remoteSeed.projects[0];
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: `archive-finish-${provider}`, repo: {}, threads: [{ title, provider }] }],
  });
  const { path: cwd, threadIds } = seed.projects[0];
  const thread = threadIds[0];
  const build = randomUUID();
  const soak = randomUUID();
  const job = (requestId: string, label: string, release: string, says: string) => ({
    call: {
      server: 'ao-remote-tools',
      tool: 'remote_run',
      args: {
        computer_id: computer,
        project_id: remoteProject,
        request_id: requestId,
        label,
        argv: ['sh', '-c', `while [ ! -f '${join(remotePath, release)}' ]; do sleep 0.1; done; echo '${says}'`],
        wait_seconds: 0,
      },
    },
  });
  await setScenario(
    harness,
    cwd,
    threadToolsScenario({
      name: `archive-finish-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [
        {
          steps: [job(build, 'nightly build', 'build.release', 'build 812 finished: green'), job(soak, 'soak test', 'soak.release', 'soak passed')],
          text: 'The build and the soak test run on Build box.',
        },
      ],
      afterTurns: 'silent',
    }),
  );
  await harness.send(thread, 'run the nightly build and the soak test on the build box');
  await awaitTurnCompleted(harness, thread);

  const read = <T>(root: string, sql: string, ...params: string[]) => {
    const db = new DatabaseSync(join(root, 'agent-overflow.db'), { readOnly: true });
    try {
      return db.prepare(sql).get(...params) as T;
    } finally {
      db.close();
    }
  };
  const watch = (requestId: string) =>
    read<{ notification: string; state: string; next_check: number }>(
      harness.bootstrap.dataDir,
      `SELECT notification, coalesce(json_extract(receipt,'$.state'),'') AS state, next_check FROM remote_watches WHERE request_id = ?`,
      requestId,
    );
  const destinationState = (requestId: string) =>
    read<{ state: string } | undefined>(remote.bootstrap.dataDir, `SELECT state FROM remote_jobs WHERE id = ?`, requestId)?.state;
  const queued = () => {
    const db = new DatabaseSync(join(harness.bootstrap.dataDir, 'agent-overflow.db'), { readOnly: true });
    try {
      return (db.prepare(`SELECT send_id FROM flush_queue_items WHERE thread_id = ?`).all(thread) as { send_id: string }[]).map(
        (row) => row.send_id.split(':')[0],
      );
    } finally {
      db.close();
    }
  };
  expect(watch(build).notification).toBe('pending');
  expect(watch(soak).notification).toBe('pending');

  // Released just after a check, the build finishes there and the archive
  // lands while this computer still reads it as running.
  const checked = watch(build).next_check;
  await expect.poll(() => watch(build).next_check, { timeout: 15_000, intervals: [50] }).not.toBe(checked);
  await writeFile(join(remotePath, 'build.release'), '');
  await expect.poll(() => destinationState(build), { timeout: 30_000, intervals: [50] }).toBe('succeeded');
  const observed = watch(build);
  expect(observed, 'the archive lands before the watcher reads the finish').toMatchObject({ notification: 'pending', state: 'running' });
  await harness.rpc('ArchiveThread', thread);

  expect(watch(build)).toMatchObject({ notification: 'pending', state: 'succeeded' });
  expect(watch(soak).notification).toBe('dismissed');
  await expect.poll(() => destinationState(soak), { timeout: 15_000 }).toBe('canceled');

  // The result stays pending for the unarchive, and nothing is queued. The
  // watcher's due query skipping an archived thread's watches is
  // internal/store's TestWithdrawnRemoteCompletionIsOwedAgainOnceItsThreadIsUnarchived.
  expect(watch(build).notification).toBe('pending');
  expect(queued()).toEqual([]);
  expect(countInputs(harness, cwd, `request_id: ${build}`)).toBe(0);
  return { computer, thread, cwd, build, soak, watch, queued };
}

// A job that finished before the watcher read it is a result the thread
// keeps: archiving cancels only the job still running, and the finished
// one's completion arrives once after the unarchive.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: archiving just after a remote job finishes keeps its result for the unarchive`, async ({ page }) => {
    test.setTimeout(180_000);
    const [harness, remote] = await startTogether(launchHarness(WATCHER_PAUSED), launchHarness());
    try {
      const { thread, cwd, build, soak, watch, queued } = await archiveJustAfterARemoteFinish(provider, harness, remote, 'Nightly checks');
      await setScenario(
        harness,
        cwd,
        threadToolsScenario({
          name: `archive-finish-mended-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [{ text: 'Build 812 is green.' }],
          afterTurns: 'silent',
        }),
      );
      // Every delivery from the unarchive on is counted, however soon it comes.
      const deliveries = harness.watchEvents(
        'harness:mock',
        (ev: HarnessMockEventData) => inputWith(cwd, `request_id: ${build}`)(ev) || inputWith(cwd, `request_id: ${soak}`)(ev),
      );
      await harness.rpc('UnarchiveThread', thread);
      const input = await wakeInput(harness, cwd, `request_id: ${build}`);
      expect(input.report.input).toContain('Remote job finished on Build box: nightly build');
      expect(input.report.input).toContain('build 812 finished: green');
      await awaitTurnCompleted(harness, thread);
      expect(countInputs(harness, cwd, `request_id: ${soak}`)).toBe(0);
      expect(queued()).toEqual([]);
      expect(watch(build).notification).toBe('queued');
      await deliveries.expectExactlyThrough(1, () => laterMessage(harness, thread, cwd), 'the finished job did not reach the thread once');

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Nightly checks', { exact: true }).click();
      await openRunsFor(page, completionRows(page).last());
      await shoot(page, `${provider}-archive-keeps-finished-remote-job.png`, completionRows(page).last());
    } finally {
      await Promise.allSettled([harness.close(), remote.close()]);
    }
  });
}

// A finished job's result held for an archived thread does not block
// forgetting its computer, which says what it discards and then discards
// it. Copying the thread is refused with the cause.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: forgetting a computer discards the result held for an archived thread, and copy names it`, async ({ page }) => {
    test.setTimeout(180_000);
    const [harness, remote] = await startTogether(launchHarness(WATCHER_PAUSED), launchHarness());
    try {
      const { computer, thread, cwd, build, watch, queued } = await archiveJustAfterARemoteFinish(provider, harness, remote, 'Release notes');

      const copy = await harness
        .rpc<{ operationId: string }>('BeginThreadTransfer', thread, randomUUID(), computer, 'copy', false)
        .then((intent) => `admitted ${intent.operationId}`, (error: Error) => error.message);
      expect(copy).toContain('"Release notes" is archived and holds a finished remote job; unarchive it to receive the result first.');

      await harness.open(page);
      await page.getByRole('button', { name: 'Settings', exact: true }).click();
      await page.getByRole('tab', { name: 'Computers', exact: true }).click();
      const row = page.getByTestId('attached-system').filter({ hasText: 'Build box' });
      // Remove is under the expanded row's More options.
      await row.getByTestId('computer-row-toggle').click();
      await row.getByText('More options', { exact: true }).click();
      await row.getByRole('button', { name: 'Remove', exact: true }).click();
      await row.getByRole('button', { name: 'Confirm remove', exact: true }).click();
      const toast = page
        .getByTestId('toast')
        .filter({ hasText: '1 finished job held for an archived conversation will be discarded. Confirm to forget the computer anyway.' });
      await expect(toast).toBeVisible();
      const forget = row.getByRole('button', { name: 'Forget anyway', exact: true });
      await expect(forget).toBeVisible();
      expect(await harness.rpc<Array<{ id: string }>>('ListBackends')).toEqual([expect.objectContaining({ id: computer })]);
      expect(watch(build).notification).toBe('pending');
      await shoot(page, `${provider}-forget-names-held-remote-result.png`, toast, forget);

      await forget.click();
      await expect(page.getByTestId('attached-system')).toHaveCount(0);
      expect(await harness.rpc<Array<{ id: string }>>('ListBackends')).toHaveLength(0);
      expect(watch(build).notification).toBe('dismissed');

      // Dismissed, the result is out of the watcher's due list
      // (remoteWatchCheckable), so the unarchive's nudge finds nothing.
      await harness.rpc('UnarchiveThread', thread);
      expect(watch(build).notification).toBe('dismissed');
      expect(countInputs(harness, cwd, `request_id: ${build}`)).toBe(0);
      expect(queued()).toEqual([]);
    } finally {
      await Promise.allSettled([harness.close(), remote.close()]);
    }
  });
}
