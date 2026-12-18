// Answers and remote completions given back to their owners at boot
// (docs/specs/standing-agents.md, "Wake supervisor"), end to end on both
// mock providers.
//
// Coverage: an answer and a remote completion queued at quit, or handed to
// the provider when the app crashed, going back to their request and watch
// at the next boot. Given back when a session ends:
// standing-agent-wake-give-back-session-end.spec.ts; by a Stop or an
// archive: standing-agent-wake-give-back-stop.spec.ts.
import { randomUUID } from 'node:crypto';
import { mkdtemp, rename, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

import { test, expect, type SeedResult } from './fixtures.js';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { startTogether } from './launch-helpers.js';
import { pairBuildBox } from './build-box-helpers.js';
import {
  aoMessageOpening,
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
  countInputs,
  completionRows,
  openRunsFor,
  shoot,
  type NotificationSend,
} from './standing-agent-wake-helpers.js';
import { giveBackCaller, inputWith } from './standing-agent-wake-give-back-helpers.js';

// Moves a workspace away so no session can start in it, on either
// provider: a start refuses a workspace that is gone. A relaunch loses the
// mock's scenario rules, so a spec keeps its caller away until it has set
// them again; otherwise a start at boot runs the default script, which never
// echoes, before the client is connected to see its input.
function workspaceAway(cwd: string) {
  const away = `${cwd}.away`;
  let moved = false;
  return {
    move: async () => {
      await rename(cwd, away);
      moved = true;
    },
    restore: async () => {
      if (!moved) return;
      await rename(away, cwd);
      moved = false;
    },
  };
}

// A thread request's answer and a remote job's completion still queued when
// the app quits are not the person's words: the next boot gives them back to
// their owners instead of the composer. The request is owed and disarmed, and
// thread_status returns the answer without delivering it; the watch is pending again, and the
// watcher queues the completion again for the next start, which delivers it
// once. Both are held in the durable queue behind a start that failed, which
// leaves them there for the crash on both providers.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: an answer and a remote completion queued at quit go back to their owners at boot`, async ({ page }) => {
    test.setTimeout(240_000);
    const ANSWER = 'The release notes are ready: four fixes and a faster export.';
    const root = await mkdtemp(join(tmpdir(), `ao-give-back-boot-${provider}-`));
    let harness: HarnessApp | undefined;
    let remote: HarnessApp | undefined;
    let breaker: ReturnType<typeof startBreaker> | undefined;
    let away: ReturnType<typeof workspaceAway> | undefined;
    try {
      [harness, remote] = await startTogether(launchHarness({ dataDir: root }), launchHarness());
      await harness.rpc('UpdateSettings', { notifyQuietWhen: 'never' });
      const dataDir = harness.bootstrap.dataDir;
      const computer = await pairBuildBox(harness, remote);
      const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', {
        projects: [{ name: `give-back-boot-build-${provider}`, repo: {} }],
      });
      const { projectId: remoteProject, path: remotePath } = remoteSeed.projects[0];
      const seed = await harness.rpc<SeedResult>('HarnessSeed', {
        projects: [
          { name: `give-back-boot-caller-${provider}`, repo: {}, threads: [{ title: 'Weekly planner', provider }] },
          { name: `give-back-boot-target-${provider}`, repo: {}, threads: [{ title: 'Release notes', provider: 'claude' }] },
        ],
      });
      const callerPath = seed.projects[0].path;
      const caller = seed.projects[0].threadIds[0];
      const targetPath = seed.projects[1].path;
      const target = seed.projects[1].threadIds[0];
      const requestId = randomUUID();
      const release = join(remotePath, 'build.release');
      await setScenario(
        harness,
        targetPath,
        threadToolsScenario({
          name: `give-back-boot-target-${provider}`,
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
          name: `give-back-boot-caller-${provider}`,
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
              text: 'Asked for the notes, and the build runs on Build box.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      await harness.send(caller, 'ask for the release notes and run the nightly build');
      const sent = await awaitToolAnswer<{ token: string; outcome: string; notify: boolean }>(harness, {
        tool: 'thread_send',
        cwd: callerPath,
        timeoutMs: 60_000,
      });
      expect(sent.isError, sent.text).toBe(false);
      expect(sent.value!.outcome).toBe('backgrounded');
      const token = sent.value!.token;
      const started = await harness.awaitMcpResult({
        server: 'ao-remote-tools',
        tool: 'remote_run',
        cwd: callerPath,
        timeoutMs: 60_000,
      });
      expect(started.report.isError, started.report.result).toBeFalsy();
      expect(started.report.result).toContain('"backgrounded":true');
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
          ).map((row) => row.send_id.split(':')[0]);
        } finally {
          conn.close();
        }
      };
      const owners = () => {
        const conn = db();
        try {
          const request = conn
            .prepare(`SELECT delivered_at IS NOT NULL AS delivered, delivered_how AS how, notify FROM thread_requests WHERE token = ?`)
            .get(token) as { delivered: number; how: string; notify: number };
          const watch = (
            conn.prepare(`SELECT notification FROM remote_watches WHERE request_id = ?`).get(requestId) as { notification: string }
          ).notification;
          return { request, watch };
        } finally {
          conn.close();
        }
      };
      const composer = () => {
        const conn = db();
        try {
          const draft = conn.prepare(`SELECT content FROM thread_drafts WHERE thread_id = ?`).get(caller) as
            | { content: string }
            | undefined;
          const bubbles = (
            conn
              .prepare(
                `SELECT COUNT(*) AS n FROM items WHERE thread_id = ? AND kind = 'user_text' AND summary LIKE ?`,
              )
              .get(caller, `%${ANSWER}%`) as { n: number }
          ).n;
          return { draft: draft?.content ?? '', bubbles };
        } finally {
          conn.close();
        }
      };
      const completion = `request_id: ${requestId}`;

      // The answer arrives and the job finishes while the caller's start
      // fails: both are held in the durable queue, and the app crashes.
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
      await expect.poll(queued, { timeout: 15_000 }).toEqual(['thread-wake']);
      await writeFile(release, '');
      await expect.poll(queued, { timeout: 30_000 }).toEqual(['thread-wake', 'remote-completion']);
      expect(owners()).toEqual({ request: { delivered: 1, how: 'queued', notify: 1 }, watch: 'queued' });
      expect(await harness.crash()).toBe(true);
      harness = undefined;
      await b.mend();
      away = workspaceAway(callerPath);
      await away.move();

      // The boot sweep gives both back. The scenario rules went with the
      // crashed process, so the caller stays away until its own is set
      // again.
      harness = await launchHarness({ dataDir: root });
      await setScenario(
        harness,
        callerPath,
        threadToolsScenario({
          name: `give-back-boot-relaunched-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [{ text: 'Build 812 is green.' }],
          afterTurns: 'silent',
        }),
      );
      // The request is owed and disarmed, and the watch, given its
      // completion back, has queued it again behind a start that fails.
      await expect.poll(queued, { timeout: 60_000 }).toEqual(['remote-completion']);
      expect(owners()).toEqual({ request: { delivered: 0, how: '', notify: 0 }, watch: 'queued' });
      expect(composer()).toEqual({ draft: '', bubbles: 0 });

      // The next start delivers the completion once; the answer never
      // reaches the agent as a message.
      await away.restore();
      const relaunched = harness;
      const deliveries = () => countInputs(relaunched, callerPath, completion);
      await harness.startSession(caller);
      const input = await wakeInput(harness, callerPath, completion, 60_000);
      expect(input.report.input).toContain(`${aoMessageOpening('the remote job "nightly build" on "Build box"')}Remote job finished on Build box: nightly build`);
      expect(input.report.input).toContain('build 812 finished: green');
      const again = harness.watchEvents('harness:mock', inputWith(callerPath, completion));
      await awaitTurnCompleted(harness, caller);
      expect(deliveries()).toBe(1);
      expect(countInputs(harness, callerPath, ANSWER)).toBe(0);
      expect(queued()).toEqual([]);
      expect(owners()).toEqual({ request: { delivered: 0, how: '', notify: 0 }, watch: 'queued' });
      expect(composer().draft).toBe('');

      // The agent reads the answer with thread_status. The mock numbers
      // tool calls per process, so this one names its own id.
      await setScenario(
        harness,
        callerPath,
        threadToolsScenario({
          name: `give-back-boot-status-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [
            {
              steps: [{ call: { tool: 'thread_status', args: { tokens: [token] }, toolUseId: 'status-after-boot' } }],
              text: 'Read the notes.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      // The thread_status turn is the barrier: a second delivery queued
      // for the thread reaches its session before that turn's message.
      await again.expectNoneThrough(async () => {
        await harness!.stopSession(caller);
        await harness!.startSession(caller);
        await harness!.send(caller, 'did the notes come back?');
        const status = await awaitToolAnswer<{ requests?: { token: string; answer?: string }[] }>(harness!, {
          tool: 'thread_status',
          cwd: callerPath,
          timeoutMs: 60_000,
        });
        expect(status.isError, status.text).toBe(false);
        expect(status.value!.requests![0].token).toBe(token);
        expect(status.value!.requests![0].answer).toContain(ANSWER);
        await awaitTurnCompleted(harness!, caller);
      }, 'the completion was delivered again');
      expect(countInputs(harness, callerPath, ANSWER)).toBe(0);
      // Reading the answer delivers nothing: it stays owed and disarmed.
      expect(owners().request).toEqual({ delivered: 0, how: '', notify: 0 });

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
      await openRunsFor(page, completionRows(page).last());
      await shoot(
        page,
        `${provider}-boot-returns-a-completion-to-its-watch.png`,
        completionRows(page).last(),
      );
      await shoot(page, `${provider}-boot-returns-an-answer-to-its-request.png`, page.getByText('Read the notes.').last());
    } finally {
      await breaker?.cleanup();
      await away?.restore().catch(() => undefined);
      await Promise.allSettled([harness?.close(), remote?.close()]);
      await rm(root, { recursive: true, force: true });
    }
  });
}

// An answer and a completion the app handed a provider that had not
// confirmed them when it crashed have no queue row left, so only their
// owners' delivery marks say they may not have arrived: queued, and never
// confirmed by an echo. The boot sweep gives back every such owner, as it
// gives back a queued row. Each kind is handed to a session that holds, and
// the app crashes; Codex echoes a message steered into a running turn at
// once, so each needs its own session.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: an answer and a completion handed to the provider when the app crashed go back to their owners at boot`, async ({
    page,
  }) => {
    test.setTimeout(300_000);
    const ANSWER = 'The release notes are ready: seven fixes.';
    const root = await mkdtemp(join(tmpdir(), `ao-give-back-crash-${provider}-`));
    let harness: HarnessApp | undefined;
    let remote: HarnessApp | undefined;
    let away: ReturnType<typeof workspaceAway> | undefined;
    try {
      [harness, remote] = await startTogether(launchHarness({ dataDir: root }), launchHarness());
      const computer = await pairBuildBox(harness, remote);
      const g = await giveBackCaller(() => harness!, remote, computer, provider, 'give-back-crash', ANSWER);
      away = workspaceAway(g.callerPath);
      // The scenario rules go with the crashed process, so the caller stays
      // away until its own is set again; the caller restores it.
      const relaunch = async () => {
        expect(await harness!.crash()).toBe(true);
        harness = undefined;
        await away!.move();
        harness = await launchHarness({ dataDir: root });
        await g.healthy(`give-back-crash-relaunched-${provider}`);
        return harness;
      };

      // ---- The answer.
      await g.holdNextSession(`give-back-crash-answer-held-${provider}`);
      await advanceGate(harness, g.responder.mockId, 'answer');
      await g.heldMock(await wakeInput(harness, g.callerPath, ANSWER, 60_000));
      await expect.poll(() => g.state()).toMatchObject({ request: { delivered: 1, how: 'queued', notify: 1 }, rows: 1, written: 1 });
      expect(g.marks().answer).toBe(0);
      let app = await relaunch();
      expect(g.state()).toMatchObject({ request: { delivered: 0, how: '', notify: 0 }, draft: '', rows: 0 });
      await away.restore();

      // ---- The completion.
      await g.holdNextSession(`give-back-crash-completion-held-${provider}`);
      await writeFile(g.release, '');
      await g.heldMock(await wakeInput(app, g.callerPath, g.completion, 60_000));
      await expect.poll(() => g.state()).toMatchObject({ watch: 'queued', rows: 1, written: 1 });
      expect(g.marks().completion).toBe(0);
      app = await relaunch();
      const relaunched = app;
      const deliveries = () => countInputs(relaunched, g.callerPath, g.completion);
      // The watch, given its completion back, queues it again behind a
      // start that fails; the next start delivers it.
      await expect.poll(() => g.state(), { timeout: 60_000 }).toMatchObject({ watch: 'queued', rows: 1, written: 0 });
      expect(g.state()).toMatchObject({ request: { delivered: 0, how: '', notify: 0 }, draft: '' });
      await away.restore();
      await app.startSession(g.caller);
      const input = await wakeInput(app, g.callerPath, g.completion, 60_000);
      expect(input.report.input).toContain('build 812 finished: green');
      const again = app.watchEvents('harness:mock', inputWith(g.callerPath, g.completion));
      await awaitTurnCompleted(app, g.caller);
      expect(deliveries()).toBe(1);
      expect(countInputs(app, g.callerPath, ANSWER)).toBe(0);
      expect(g.state()).toEqual({ request: { delivered: 0, how: '', notify: 0 }, watch: 'queued', draft: '', rows: 0, written: 0 });

      // The agent reads the answer with thread_status. The mock numbers tool
      // calls per process, so this one names its own id.
      await setScenario(
        app,
        g.callerPath,
        threadToolsScenario({
          name: `give-back-crash-status-${provider}`,
          provider,
          echoUserMessage: true,
          turns: [
            {
              steps: [{ call: { tool: 'thread_status', args: { tokens: [g.token] }, toolUseId: 'status-after-crash' } }],
              text: 'Read the notes.',
            },
          ],
          afterTurns: 'silent',
        }),
      );
      // The thread_status turn is the barrier: a second delivery queued for
      // the thread reaches its session before that turn's message.
      await again.expectNoneThrough(async () => {
        await app.stopSession(g.caller);
        await app.startSession(g.caller);
        await app.send(g.caller, 'did the notes come back?');
        const status = await awaitToolAnswer<{ requests?: { token: string; answer?: string }[] }>(app, {
          tool: 'thread_status',
          cwd: g.callerPath,
          timeoutMs: 60_000,
        });
        expect(status.isError, status.text).toBe(false);
        expect(status.value!.requests![0].token).toBe(g.token);
        expect(status.value!.requests![0].answer).toContain(ANSWER);
        await awaitTurnCompleted(app, g.caller);
      }, 'the completion was delivered again');
      expect(countInputs(app, g.callerPath, ANSWER)).toBe(0);
      // Reading the answer delivers nothing: it stays owed and disarmed.
      expect(g.state().request).toEqual({ delivered: 0, how: '', notify: 0 });

      await app.open(page);
      await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
      await openRunsFor(page, completionRows(page).last());
      await shoot(
        page,
        `${provider}-crash-returns-an-unconfirmed-completion-to-its-watch.png`,
        completionRows(page).last(),
      );
      await shoot(page, `${provider}-crash-returns-an-unconfirmed-answer-to-its-request.png`, page.getByText('Read the notes.').last());
    } finally {
      await away?.restore().catch(() => undefined);
      await Promise.allSettled([harness?.close(), remote?.close()]);
      await rm(root, { recursive: true, force: true });
    }
  });
}
