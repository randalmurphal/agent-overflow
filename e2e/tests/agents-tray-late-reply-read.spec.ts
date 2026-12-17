// A settled send whose answer came by a wake and whose late reply is still
// owed to its own wake when the caller reads it with thread_status: the read
// shows the late reply and delivers nothing (thread_requests.late_delivered_at
// stays unset), the Agents row keeps "Show the answer" and lands on the wake
// row that carried the first answer, and the late reply's wake still arrives
// once its retry comes due (docs/specs/standing-agents.md, "Agents segment";
// docs/specs/agent-thread-tools.md, `thread_status`).
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { randomUUID } from 'node:crypto';
import { test, expect, type HarnessMockEvent, type SeedResult } from './fixtures.js';
import { agentRow, agentsBody, openAgents } from './agents-tray-helpers.js';
import { awaitToolAnswer, awaitTurnCompleted, setScenario, threadToolsScenario } from './thread-tools-helpers.js';

const WORKER = 'Docs worker';
const LEAD = 'Docs lead';
const LATE = 'Also ran the tests.';

for (const provider of ['claude', 'codex'] as const) {
  test(`${provider}: a late reply a status call read stays owed to its wake and the row keeps its link to the first answer's wake`, async ({ harness, page }) => {
    const token = randomUUID();
    const workers = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `late-read-worker-${provider}`, repo: {}, threads: [{ title: WORKER, provider }] }],
    });
    const workerId = workers.projects[0].threadIds[0];
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [{ name: `late-read-${provider}`, repo: {}, threads: [
        { title: LEAD, provider, turns: [
          { userText: 'Ask the docs worker.', items: [{ kind: 'assistant_text', summary: 'Asked.' }] },
          {
            userText: `"${WORKER}" (${workerId}) [token ${token}]: Rebased.`,
            userMeta: { origin: 'agent-thread', originThread: { threadId: workerId, title: WORKER, kind: 'wake', token }, sendId: `thread-wake:${token}` },
            items: [{ kind: 'assistant_text', summary: 'The worker rebased.' }],
          },
        ] },
      ] }],
    });
    const project = seed.projects[0];
    const lead = project.threadIds[0];
    const dbPath = join(harness.bootstrap.dataDir, 'agent-overflow.db');
    // The send settled just now and its answer came by the confirmed wake
    // above, whose row the echo recorded (wake_item_id). The worker has
    // since written a late reply; its wake is owed (notify, which keeps a
    // send listed) and its retry is not due for an hour, so it is still owed
    // when the lead reads it below.
    const conn = new DatabaseSync(dbPath);
    try {
      conn.exec('PRAGMA busy_timeout = 5000');
      const now = Date.now();
      conn.prepare(`INSERT INTO thread_requests (token, caller_thread_id, kind, target_thread_id, target_thread_title, notify, state, answer, answer_kind,
        settled_at, delivered_at, delivered_how, confirmed_at, wake_item_id, late_reply, late_reply_at, revision, wake_next_check, created_at, updated_at)
        VALUES (?, ?, 'send', ?, ?, 1, 'finished', ?, 'final', ?, ?, 'queued', ?,
          (SELECT id FROM items WHERE thread_id = ? AND kind = 'user_text' AND json_extract(meta, '$.sendId') = ?),
          ?, ?, 2, ?, ?, ?)`)
        .run(token, lead, workerId, WORKER, Buffer.from('Rebased.'), now, now, now, lead, `thread-wake:${token}`,
          Buffer.from(LATE), now, now + 3_600_000, now - 60_000, now);
    } finally {
      conn.close();
    }
    const lateDelivery = () => {
      const db = new DatabaseSync(dbPath, { readOnly: true });
      try {
        return db.prepare('SELECT late_delivered_at IS NOT NULL AS delivered, late_delivered_how AS how, notify FROM thread_requests WHERE token = ?')
          .get(token) as { delivered: number; how: string; notify: number };
      } finally {
        db.close();
      }
    };
    const listed = async () => (await harness.rpc<{ rows: { token: string; wakeItemId?: string }[] }>('ListThreadAgentRows', lead))
      .rows.find((row) => row.token === token);
    const wakeItemId = (await listed())?.wakeItemId;
    expect(wakeItemId, 'the first answer names its wake row').toBeTruthy();

    // The lead reads the late reply with thread_status, then, in its next
    // turn, arms a reminder.
    await setScenario(harness, project.path, threadToolsScenario({
      name: `late-read-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [
        { steps: [{ call: { tool: 'thread_status', args: { tokens: [token] } } }], text: 'Read the late reply.' },
        { steps: [{ call: { tool: 'thread_remind', args: { after_seconds: 3600, note: 'Check the docs again.' } } }], text: 'Set a reminder.' },
      ],
      afterTurns: 'silent',
    }));
    await harness.send(lead, 'check the worker');
    const status = await awaitToolAnswer<{ requests: { delivered?: string; answer?: string; notify: boolean }[] }>(harness, { tool: 'thread_status', cwd: project.path });
    expect(status.isError, status.text).toBe(false);
    // delivered still names the first answer's route; the late reply has
    // none.
    expect(status.value?.requests[0]).toMatchObject({ delivered: 'queued', answer: LATE, notify: true });
    await awaitTurnCompleted(harness, lead);
    expect(lateDelivery()).toEqual({ delivered: 0, how: '', notify: 1 });

    await harness.open(page);
    await openAgents(page, LEAD);
    const row = agentRow(page, token);
    const open = row.getByTestId('agent-tray-row-open');
    await expect(open).toHaveAttribute('aria-label', `Show the answer from ${WORKER}`);
    await open.click();
    const timeline = page.getByTestId('message-timeline-scroll').filter({ visible: true }).first();
    await expect(timeline.locator(`[data-item-id="${wakeItemId}"]`)).toBeInViewport({ timeout: 10_000 });
    await expect(agentsBody(page).locator(`[data-token="${token}"]`)).toHaveCount(0);
    expect((await listed())?.wakeItemId, 'the listing still names the first answer\'s wake').toBe(wakeItemId);

    // The retry comes due. Arming the reminder wakes the request sweep,
    // which would otherwise sleep up to its retention interval, and the
    // sweep hands the late reply to the lead as a message.
    const db = new DatabaseSync(dbPath);
    try {
      db.exec('PRAGMA busy_timeout = 5000');
      db.prepare('UPDATE thread_requests SET wake_next_check = 0 WHERE token = ?').run(token);
    } finally {
      db.close();
    }
    const lateWake = harness.waitForEvent<HarnessMockEvent>(
      'harness:mock',
      (ev) => ev.report.kind === 'user_input' && ev.cwd === project.path && (ev.report.input ?? '').includes(LATE),
      60_000,
    );
    await harness.send(lead, 'remind me later');
    expect((await lateWake).report.input).toContain(token);
    await expect.poll(lateDelivery, { timeout: 30_000 }).toMatchObject({ delivered: 1 });
  });
}
