// The round the give-back specs share (standing-agent-wake-give-back*.spec.ts):
// a caller thread with an answer and a remote completion outstanding.
import { randomUUID } from 'node:crypto';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

import { expect, type SeedResult } from './fixtures.js';
import type { HarnessApp, HarnessMockEventData } from '../src/harness.js';
import {
  awaitGate,
  awaitToolAnswer,
  awaitTurnCompleted,
  FOOTER_TOKEN_PATTERN,
  setScenario,
  threadToolsScenario,
  type ProviderName,
} from './thread-tools-helpers.js';

/** A user_input carrying `text` on the mock at `cwd`. */
export const inputWith = (cwd: string, text: string) => (ev: HarnessMockEventData) =>
  ev.report.kind === 'user_input' && ev.cwd === cwd && (ev.report.input ?? '').includes(text);

// giveBackCaller sets up the round the give-back cases share: a caller
// thread on `provider` asks a Claude thread for release notes and starts a
// nightly build on `computer`, a paired Build box, then rests with both outstanding.
// The target holds its reply at the `answer` gate, and the build runs until
// `release` exists. Each helper acts on app(), the running process, which a
// relaunch replaces. state() reads the request, the watch, the composer and
// the caller's queue rows from the database.
export async function giveBackCaller(
  app: () => HarnessApp,
  remote: HarnessApp,
  computer: string,
  provider: ProviderName,
  name: string,
  answer: string,
) {
  await app().rpc('UpdateSettings', { notifyQuietWhen: 'never' });
  const dataDir = app().bootstrap.dataDir;
  const remoteSeed = await remote.rpc<SeedResult>('HarnessSeed', {
    projects: [{ name: `${name}-build-${provider}`, repo: {} }],
  });
  const { projectId: remoteProject, path: remotePath } = remoteSeed.projects[0];
  const seed = await app().rpc<SeedResult>('HarnessSeed', {
    projects: [
      { name: `${name}-caller-${provider}`, repo: {}, threads: [{ title: 'Weekly planner', provider }] },
      { name: `${name}-target-${provider}`, repo: {}, threads: [{ title: 'Release notes', provider: 'claude' }] },
    ],
  });
  const callerPath = seed.projects[0].path;
  const caller = seed.projects[0].threadIds[0];
  const targetPath = seed.projects[1].path;
  const target = seed.projects[1].threadIds[0];
  const requestId = randomUUID();
  const release = join(remotePath, 'build.release');
  await setScenario(
    app(),
    targetPath,
    threadToolsScenario({
      name: `${name}-target-${provider}`,
      provider: 'claude',
      turns: [
        {
          steps: [
            { capture: { var: 'TOKEN', from: '${USER_INPUT}', pattern: FOOTER_TOKEN_PATTERN } },
            { gate: 'answer' },
            { call: { tool: 'thread_reply', args: { token: '${TOKEN}', text: answer } } },
          ],
          text: 'Replied.',
        },
      ],
      afterTurns: 'silent',
    }),
  );
  await setScenario(
    app(),
    callerPath,
    threadToolsScenario({
      name: `${name}-caller-${provider}`,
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
  await app().startSession(caller);
  await app().send(caller, 'ask for the release notes and run the nightly build');
  const sent = await awaitToolAnswer<{ token: string; outcome: string }>(app(), {
    tool: 'thread_send',
    cwd: callerPath,
    timeoutMs: 60_000,
  });
  expect(sent.isError, sent.text).toBe(false);
  expect(sent.value!.outcome).toBe('backgrounded');
  const token = sent.value!.token;
  const started = await app().awaitMcpResult({
    server: 'ao-remote-tools',
    tool: 'remote_run',
    cwd: callerPath,
    timeoutMs: 60_000,
  });
  expect(started.report.result).toContain('"backgrounded":true');
  await awaitTurnCompleted(app(), caller);
  const responder = await awaitGate(app(), 'answer', targetPath);

  const state = () => {
    const conn = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
    try {
      const request = conn
        .prepare(`SELECT delivered_at IS NOT NULL AS delivered, delivered_how AS how, notify FROM thread_requests WHERE token = ?`)
        .get(token) as { delivered: number; how: string; notify: number };
      const watch = (
        conn.prepare(`SELECT notification FROM remote_watches WHERE request_id = ?`).get(requestId) as { notification: string }
      ).notification;
      const draft = conn.prepare(`SELECT content FROM thread_drafts WHERE thread_id = ?`).get(caller) as
        | { content: string }
        | undefined;
      const counts = conn.prepare(`SELECT COUNT(*) AS rows, COUNT(NULLIF(dispatch_item_id, '')) AS written
        FROM flush_queue_items WHERE thread_id = ?`).get(caller) as { rows: number; written: number };
      return { request, watch, draft: draft?.content ?? '', ...counts };
    } finally {
      conn.close();
    }
  };
  // The second phase of each delivery mark, and the watch's redelivery
  // pace (wake_attempts, next_check).
  const marks = () => {
    const conn = new DatabaseSync(join(dataDir, 'agent-overflow.db'), { readOnly: true });
    try {
      const request = conn.prepare(`SELECT confirmed_at IS NOT NULL AS confirmed FROM thread_requests WHERE token = ?`).get(token) as {
        confirmed: number;
      };
      const watch = conn
        .prepare(
          `SELECT confirmed_at IS NOT NULL AS confirmed, wake_attempts AS attempts FROM remote_watches WHERE request_id = ?`,
        )
        .get(requestId) as { confirmed: number; attempts: number };
      return { answer: request.confirmed, completion: watch.confirmed, attempts: watch.attempts };
    } finally {
      conn.close();
    }
  };
  // The next session started reads a message and holds, never echoing it:
  // Claude's still starting, Codex's in a turn held at its first step.
  const held = (scenario: string) =>
    setScenario(
      app(),
      callerPath,
      provider === 'claude'
        ? { ...threadToolsScenario({ name: scenario, provider, turns: [{ text: 'unreached' }] }), startupGate: 'held-start' }
        : threadToolsScenario({
            name: scenario,
            provider,
            echoUserMessage: true,
            turns: [{ steps: [{ gate: 'hold' }], text: 'unreached', echo: false }],
            afterTurns: 'silent',
          }),
    );
  // Each message starts a session that holds as `held` says.
  const holdNextSession = async (scenario: string) => {
    await app().stopSession(caller);
    await held(scenario);
  };
  // The mock can hold before the app settles the write that reached it, so
  // the queue row a delivery removes is polled for, not read once.
  const heldMock = async (input: HarnessMockEventData) =>
    provider === 'claude' ? input.mockId : (await awaitGate(app(), 'hold', callerPath)).mockId;
  const healthy = (scenario: string) =>
    setScenario(
      app(),
      callerPath,
      threadToolsScenario({ name: scenario, provider, echoUserMessage: true, turns: [{ text: 'Build 812 is green.' }], afterTurns: 'silent' }),
    );
  return {
    dataDir,
    caller,
    callerPath,
    token,
    requestId,
    release,
    responder,
    completion: `request_id: ${requestId}`,
    state,
    marks,
    held,
    holdNextSession,
    heldMock,
    healthy,
  };
}
