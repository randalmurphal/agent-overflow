// Claude turns the CLI starts on its own (claude-wire.md §E7 and §E11),
// replayed from the 2.1.284 cron captures in
// internal/provider/wirecaptures/claude/ through the mock provider:
//
//   - A session holding an armed recurring `CronCreate` job outlives the
//     idle-reap threshold, the job's fire still reaches it, and
//     `CronDelete` releases it so the next sweep reaps it. The reaper runs
//     on a shortened clock (HARNESS_TIMING idle-reap / idle-reap-sweep).
//     The same job never holds a service update.
//   - A CLI that exits by itself takes its ScheduleWakeup timer and a
//     one-shot job with it: neither holds a service update or a
//     conversation transfer afterwards. Each exit after a served turn is
//     resumed automatically.
//   - Each fire renders as a scheduled turn: the injected prompt as a user
//     row badged "Scheduled", never as a message from another Claude
//     session, including a fire the CLI held through a busy turn.
//   - A background completion and a Monitor event that wake an idle
//     session render a badged row naming the task and its result at the
//     start of the woken turn.

import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import path from 'node:path';

import type { Page, TestInfo } from '@playwright/test';
import { harnessTiming, launchHarness, type HarnessApp } from '../src/harness.js';
import { expect, test } from './fixtures.js';
import {
  type ScenarioStep,
  RESULT_LINE,
  advance,
  claudeTurnsScenario,
  emit,
  emitBurst,
  seedAgentThread,
  startMock,
  taskNotificationLine,
  taskStartedLine,
  taskUpdatedLine,
  textLines,
  toolResultLine,
  toolUseLine,
  waitForGate,
} from './agent-visibility-helpers.js';
import { screenshot } from '../src/screenshot.js';

const FIXTURES = path.resolve(import.meta.dirname, '../../internal/provider/wirecaptures/claude');
const CRON_CAPTURE = 'cron_create_fire_20261010.ndjson';
const LOOP_CAPTURE = 'cron_loop_midturn_20261010.ndjson';
const CRON_PROMPT = 'Reply with exactly the text CRON-FIRED and call no tools.';
const LOOP_PROMPT = 'Reply with exactly the text LOOP-PING and call no tools.';
// The CronCreate turn's own reply, in both captures.
const SCHEDULED_REPLY = /^Scheduled job /;

/**
 * Lines `from`..`to` (1-based, inclusive) of a capture. The mock owns the
 * session id, so the capture's synthetic one becomes the mock's own.
 */
function capture(file: string, from: number, to: number): string[] {
  const lines = readFileSync(path.join(FIXTURES, file), 'utf8').split('\n');
  return lines
    .slice(from - 1, to)
    .filter((line) => line.trim() !== '')
    .map((line) => line.replace(/"session_id":"00000000-0000-4000-8000-00000000c20[12]"/g, '"session_id":"${SESSION_ID}"'));
}

async function withHarness(
  page: Page,
  timing: Record<string, string>,
  run: (harness: HarnessApp) => Promise<void>,
): Promise<void> {
  const harness = await launchHarness({ env: harnessTiming(timing) });
  try {
    await run(harness);
  } finally {
    await page.close();
    await harness.close();
  }
}

async function openThread(harness: HarnessApp, page: Page, title: string): Promise<void> {
  await harness.open(page);
  await page.getByTestId('thread-row-title').getByText(title, { exact: true }).click();
  await expect(page.getByLabel('Message Input')).toBeEnabled();
}

/** The timeline row of the user message carrying `text`. */
function userRow(page: Page, text: string) {
  return page.locator('[data-item-id][data-item-kind="user_text"]').filter({ hasText: text });
}

/** The assistant reply with a paragraph that is exactly `text`, or matches it. */
function replyRow(page: Page, text: string | RegExp) {
  const paragraph = typeof text === 'string' ? page.getByText(text, { exact: true }) : page.getByText(text);
  return page.locator('[data-item-id][data-item-kind="assistant_text"]').filter({ has: paragraph });
}

async function shot(page: Page, testInfo: TestInfo, name: string): Promise<void> {
  await screenshot(page, { path: testInfo.outputPath(name) });
}

/** What a service update would wait for now; "" when nothing. */
function updateWorkReason(harness: HarnessApp): Promise<string> {
  return harness.rpc<string>('HarnessUpdateWorkReason');
}

/** Waits until `row` sits fully above the composer, which floats over the timeline's bottom. */
async function expectClearOfComposer(page: Page, row: ReturnType<Page['locator']>): Promise<void> {
  await expect.poll(async () => {
    const [box, composer] = [await row.boundingBox(), await page.getByTestId('composer-root').boundingBox()];
    return box !== null && composer !== null && box.y >= 0 && box.y + box.height <= composer.y;
  }, { message: 'the row is in view above the composer' }).toBe(true);
}

/**
 * Both rows are measured in one frame: the timeline can still be scrolling
 * to follow the newest row, and two separate reads would see two scroll
 * positions.
 */
async function expectAbove(upper: ReturnType<Page['locator']>, lower: ReturnType<Page['locator']>): Promise<void> {
  const [a, b] = [await upper.elementHandle(), await lower.elementHandle()];
  expect(a, 'upper row is laid out').not.toBeNull();
  expect(b, 'lower row is laid out').not.toBeNull();
  const tops = await upper.page().evaluate(([x, y]) => [x.getBoundingClientRect().top, y.getBoundingClientRect().top], [a!, b!] as const);
  expect(tops[0], 'upper row sits above the lower row').toBeLessThan(tops[1]);
}

test('an armed recurring cron job keeps its session alive until CronDelete releases it', async ({ page }) => {
  test.setTimeout(120_000);
  // The session is a reap candidate after 3s idle; the sweep runs twice a
  // second. Every assertion below is about the cron record, not the cadence.
  await withHarness(page, { 'idle-reap': '3s', 'idle-reap-sweep': '500ms' }, async (harness) => {
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeTurnsScenario('cron-reap', [
        [
          // CronCreate "* * * * *" and the turn's result.
          emitBurst(capture(CRON_CAPTURE, 7, 57)),
          { waitSignal: { name: 'fire' } },
          // One idle fire: bracket, mirror row, reply, result.
          emit(capture(CRON_CAPTURE, 59, 72)),
        ],
        // CronList, a one-shot CronCreate, a CronDelete of an unknown id,
        // both real CronDeletes and an empty CronList.
        [emitBurst(capture(CRON_CAPTURE, 106, 212))],
      ]),
    });
    const threadId = await seedAgentThread(harness, 'cron-reap', 'Cron reap');
    await openThread(harness, page, 'Cron reap');
    const mockId = await startMock(harness, threadId);
    const exitsOf = (id: string) => () =>
      harness.countEvents<{ mockId: string; report: { kind: string } }>(
        'harness:mock',
        (ev) => ev.mockId === id && ev.report.kind === 'exiting',
      );
    const exited = exitsOf(mockId);
    // The barrier for "not reaped": a session with no job, started idle
    // after the cron session last did anything, is reaped by sweeps that
    // would have reaped the cron session too.
    let controls = 0;
    const reapAnIdleControl = async () => {
      controls += 1;
      const control = await seedAgentThread(harness, `cron-reap-control-${controls}`, `Idle control ${controls}`);
      await expect.poll(exitsOf(await startMock(harness, control)), { timeout: 15_000 }).toBe(1);
    };

    await harness.send(threadId, 'Schedule the cron job.');
    await expect(replyRow(page, SCHEDULED_REPLY)).toBeVisible();
    await waitForGate(harness, 'fire');

    // A recurring job never holds a service update: the update restarts
    // the backend, which ends the job either way. Soft, so the reaper
    // half below still runs when this fails.
    await expect.configure({ soft: true }).poll(() => updateWorkReason(harness), { message: 'a recurring job held a service update' }).toBe('');

    // Sweeps past the idle threshold with the job armed.
    await reapAnIdleControl();
    expect(exited(), 'the session holding an armed recurring job was reaped').toBe(0);

    // The fire reaches the live session.
    await advance(harness, mockId, 'fire');
    await expect(replyRow(page, 'CRON-FIRED')).toBeVisible();
    await reapAnIdleControl();
    expect(exited(), 'the session was reaped after its job fired').toBe(0);

    // CronDelete releases the job; the next sweeps reap the idle session.
    await harness.send(threadId, 'List and delete the jobs.');
    await expect(replyRow(page, 'DONE')).toBeVisible();
    await expect.poll(exited, { timeout: 10_000 }).toBe(1);
  });
});

test('a cron fire renders as a scheduled turn with its prompt', async ({ page }, testInfo) => {
  await withHarness(page, {}, async (harness) => {
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeTurnsScenario('cron-fire', [
        [
          emitBurst(capture(CRON_CAPTURE, 7, 57)),
          { waitSignal: { name: 'fires' } },
          // Three idle fires, each its own bracket.
          emit(capture(CRON_CAPTURE, 59, 100)),
        ],
      ]),
    });
    const threadId = await seedAgentThread(harness, 'cron-fire', 'Cron fire');
    await openThread(harness, page, 'Cron fire');
    const mockId = await startMock(harness, threadId);
    await harness.send(threadId, 'Schedule the cron job.');
    await expect(replyRow(page, SCHEDULED_REPLY)).toBeVisible();
    await waitForGate(harness, 'fires');
    await advance(harness, mockId, 'fires');
    await expect(replyRow(page, 'CRON-FIRED')).toHaveCount(3);
    await shot(page, testInfo, 'cron-fire-turn.png');

    const fires = userRow(page, CRON_PROMPT);
    await expect(fires).toHaveCount(3);
    await expect(fires.getByTestId('user-message-scheduled-origin')).toHaveCount(3);
    await expect(fires.first().getByTestId('user-message-scheduled-origin')).toHaveText('Scheduled');
    await expect(page.getByTestId('agent-message-row')).toHaveCount(0);
    await expectAbove(fires.first(), replyRow(page, 'CRON-FIRED').first());
  });
});

test('a cron fire held through a busy turn renders after that turn as a scheduled turn', async ({ page }, testInfo) => {
  await withHarness(page, {}, async (harness) => {
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeTurnsScenario('cron-held', [
        // /loop 1m: CronCreate "*/1 * * * *".
        [emitBurst(capture(LOOP_CAPTURE, 7, 96))],
        // The 80s foreground Bash turn, then the fire it held.
        [emitBurst(capture(LOOP_CAPTURE, 103, 137)), emit(capture(LOOP_CAPTURE, 139, 152))],
      ]),
    });
    const threadId = await seedAgentThread(harness, 'cron-held', 'Cron held');
    await openThread(harness, page, 'Cron held');
    await startMock(harness, threadId);
    await harness.send(threadId, 'Loop every minute.');
    await expect(replyRow(page, SCHEDULED_REPLY)).toBeVisible();
    // `/loop` runs its prompt once right away, so the reply above already
    // ends in LOOP-PING; the fire's reply is the second one.
    const pings = replyRow(page, 'LOOP-PING');
    await expect(pings).toHaveCount(1);
    await harness.send(threadId, 'Sleep for 80 seconds.');
    await expect(pings).toHaveCount(2);
    await expectClearOfComposer(page, pings.last());
    await shot(page, testInfo, 'cron-held-fire.png');

    const fire = userRow(page, LOOP_PROMPT);
    await expect(fire.getByTestId('user-message-scheduled-origin')).toHaveCount(1);
    await expect(page.getByTestId('agent-message-row')).toHaveCount(0);
    await expectAbove(replyRow(page, 'SLEPT'), fire);
    await expectAbove(fire, pings.last());
  });
});

// One turn arming a ScheduleWakeup timer 30 minutes out and a one-shot
// weekly CronCreate job (claude-wire.md §E11), both shaped like the
// captured acks. `n` keeps each process's ids its own. Without its result
// the turn is still running when the process exits.
function armScheduleTurn(n: number, completes = true): ScenarioStep {
  const wake = `toolu_exit_wake_${n}`;
  const cron = `toolu_exit_cron_${n}`;
  const jobId = `0e5a1c2${n}`;
  return emit([
    toolUseLine(`msg-exit-wake-${n}`, wake, 'ScheduleWakeup', { delaySeconds: 1800, prompt: 'Check the deploy again.', reason: 'deploy check' }),
    toolResultLine(wake, 'Next wakeup scheduled in 1800s.', {
      toolUseResult: { clampedDelaySeconds: 1800, scheduledFor: Date.now() + 30 * 60_000, wasClamped: false },
    }),
    toolUseLine(`msg-exit-cron-${n}`, cron, 'CronCreate', { cron: '0 9 * * 1', prompt: 'Post the weekly summary.', recurring: false }),
    toolResultLine(cron, `Scheduled one-shot task ${jobId} (0 9 * * 1). Session-only (not written to disk, dies when Claude exits). It will fire once then auto-delete.`, {
      toolUseResult: { id: jobId, humanSchedule: '0 9 * * 1', recurring: false, durable: false },
    }),
    ...textLines(`msg-exit-armed-${n}`, `Armed schedule ${n}.`),
    ...(completes ? [RESULT_LINE] : []),
  ]);
}

test('a CLI that exits by itself takes its scheduled wakeup and one-shot job with it', async ({ page }) => {
  test.setTimeout(90_000);
  await withHarness(page, {}, async (harness) => {
    const scheduleFor = (n: number, completes = true) =>
      harness.rpc('HarnessSetScenario', { scenario: claudeTurnsScenario(`exit-schedule-${n}`, [[armScheduleTurn(n, completes)]]) });
    const exitCleanly = (mockId: string) => harness.rpc('HarnessMockCommand', mockId, { type: 'exit', code: 0 });
    const nextMock = async () =>
      (await harness.waitForEvent<{ mockId: string }>('harness:mock', (ev: any) => ev.report.kind === 'registered')).mockId;
    const registered = () =>
      harness.countEvents<{ report: { kind: string } }>('harness:mock', (ev) => ev.report.kind === 'registered');
    const held = 'Waiting for turns and queued work to finish…';
    const armed = async (n: number) => {
      await harness.send(threadId, `Schedule the checks (${n}).`);
      await expect(replyRow(page, `Armed schedule ${n}.`)).toBeVisible();
      await expect.poll(() => updateWorkReason(harness)).toBe(held);
    };

    await scheduleFor(1);
    const threadId = await seedAgentThread(harness, 'exit-schedule', 'Exit schedule');
    await openThread(harness, page, 'Exit schedule');
    const first = await startMock(harness, threadId);
    await armed(1);

    // Auto-reconnect makes one attempt per death and earns another when a
    // session serves a turn. The first exit is resumed; so is the second,
    // because its process served the turn that armed schedule 2.
    await scheduleFor(2);
    await exitCleanly(first);
    const second = await nextMock();
    await armed(2);
    await scheduleFor(3, false);
    await exitCleanly(second);
    const third = await nextMock();
    expect(registered(), 'each exit after a served turn is resumed').toBe(3);

    // The third process arms its schedule and exits before its turn
    // completes. It never served one, so it is not resumed
    // (TestAutoReconnectRearmsOnlyAfterAServedTurn) and only the exit
    // itself can drop what it armed.
    await harness.send(threadId, 'Schedule the checks (3).');
    await expect(replyRow(page, 'Armed schedule 3.')).toBeVisible();
    await exitCleanly(third);
    // Soft, so a failure here still records what the transfer does.
    await expect.configure({ soft: true }).poll(() => updateWorkReason(harness), {
      message: 'the exited process\'s wakeup or job still holds a service update',
    }).toBe('');
    const admitted = await harness.rpc<{ operationId: string }>('BeginThreadTransfer', threadId, randomUUID(), randomUUID(), 'copy', false)
      .then((intent) => intent.operationId, (error: Error) => `refused: ${error.message}`);
    expect(admitted, 'the transfer was refused').not.toMatch(/^refused/);
    await harness.rpc('CancelThreadTransfer', threadId, admitted);
  });
});

// The idle wakes below follow the shapes AO's provider-event logs recorded
// on 2.1.280 and 2.1.284 (claude-wire.md §E7): a terminal completion sends
// task_updated and task_notification before the wake, a Monitor event sends
// neither, and both start the woken turn with system/init and a
// main-transcript mirror row (`turnOrigin:"task_notification"`) carrying the
// `<task-notification>` block. Ids and text are synthetic.
const BUILD_TASK = 'bwake0001';
const BUILD_TOOL = 'toolu_wake_build';
const BUILD_DESC = 'Run the release build';
const WATCH_TASK = 'bwatch002';
const WATCH_TOOL = 'toolu_wake_watch';
const WATCH_DESC = 'deploy log errors';
const ARMED_REPLY = 'The build runs in the background and the deploy log is watched.';
const WATCH_REPLY = 'Deploy step 3 is failing to connect.';

function j(value: unknown): string {
  return JSON.stringify(value);
}

function initLine(): string {
  return j({ type: 'system', subtype: 'init', session_id: '${SESSION_ID}', model: 'claude-mock-1', cwd: '${CWD}', tools: ['Bash', 'Monitor'] });
}

function wakeMirror(uuid: string, body: string): string {
  return j({
    type: 'transcript_mirror',
    filePath: '/home/user/.claude/projects/-home-user-project/${SESSION_ID}.jsonl',
    entries: [
      { type: 'queue-operation', operation: 'enqueue', timestamp: '2026-10-10T20:00:00.000Z' },
      { type: 'queue-operation', operation: 'dequeue', timestamp: '2026-10-10T20:00:00.001Z' },
      {
        parentUuid: null,
        isSidechain: false,
        type: 'user',
        message: { role: 'user', content: body },
        uuid,
        timestamp: '2026-10-10T20:00:00.002Z',
        origin: { kind: 'task-notification', producer: 'session-task' },
        promptSource: 'system',
        turnOrigin: 'task_notification',
        queueSkipAttachments: true,
        userType: 'external',
      },
    ],
  });
}

test('a background completion and a Monitor event that wake an idle session each show one notice of what woke it', async ({ page }, testInfo) => {
  const buildSummary = `Background command "${BUILD_DESC}" completed (exit code 0)`;
  const watchEvent = 'ERROR deploy step 3 failed: connection refused';
  await withHarness(page, {}, async (harness) => {
    await harness.rpc('HarnessSetScenario', {
      scenario: claudeTurnsScenario('idle-wake', [
        [
          emit([
            toolUseLine('msg-launch-build', BUILD_TOOL, 'Bash', { command: 'make release', description: BUILD_DESC, run_in_background: true }),
            taskStartedLine(BUILD_TASK, BUILD_TOOL, BUILD_DESC, { taskType: 'local_bash' }),
            toolResultLine(BUILD_TOOL, `Command running in background with ID: ${BUILD_TASK}.`, {
              toolUseResult: { stdout: '', stderr: '', interrupted: false, isImage: false, noOutputExpected: false, backgroundTaskId: BUILD_TASK },
            }),
            toolUseLine('msg-launch-watch', WATCH_TOOL, 'Monitor', { command: 'tail -F deploy.log | grep ERROR', description: WATCH_DESC, persistent: true }),
            taskStartedLine(WATCH_TASK, WATCH_TOOL, WATCH_DESC, { taskType: 'local_bash' }),
            toolResultLine(WATCH_TOOL, `Monitor started (task ${WATCH_TASK}, persistent).`, {
              toolUseResult: { taskId: WATCH_TASK, timeoutMs: 0, persistent: true },
            }),
            ...textLines('msg-armed', ARMED_REPLY),
            RESULT_LINE,
          ]),
          { waitSignal: { name: 'build-done' } },
          emit([
            taskUpdatedLine(BUILD_TASK, { status: 'completed', end_time: 1791143870401 }),
            taskNotificationLine(BUILD_TASK, BUILD_TOOL, buildSummary),
            initLine(),
            j({ type: 'system', subtype: 'status', status: 'requesting' }),
            wakeMirror('wake-build-0001', [
              '<task-notification>',
              `<task-id>${BUILD_TASK}</task-id>`,
              `<tool-use-id>${BUILD_TOOL}</tool-use-id>`,
              '<output-file>/tmp/tasks/bwake0001.output</output-file>',
              '<status>completed</status>',
              `<summary>${buildSummary}</summary>`,
              '</task-notification>',
            ].join('\n')),
            ...textLines('msg-after-build', 'The release build finished cleanly.'),
            RESULT_LINE,
          ]),
          { waitSignal: { name: 'watch-event' } },
          emit([
            initLine(),
            j({ type: 'system', subtype: 'status', status: 'requesting' }),
            wakeMirror('wake-watch-0002', [
              '<task-notification>',
              `<task-id>${WATCH_TASK}</task-id>`,
              `<summary>Monitor event: "${WATCH_DESC}"</summary>`,
              `<event>${watchEvent}</event>`,
              '</task-notification>',
            ].join('\n')),
            ...textLines('msg-after-watch', WATCH_REPLY),
            RESULT_LINE,
          ]),
        ],
      ]),
    });
    const threadId = await seedAgentThread(harness, 'idle-wake', 'Idle wake');
    await openThread(harness, page, 'Idle wake');
    const mockId = await startMock(harness, threadId);
    await harness.send(threadId, 'Build the release and watch the deploy.');
    await expect(replyRow(page, ARMED_REPLY)).toBeVisible();

    await waitForGate(harness, 'build-done');
    await advance(harness, mockId, 'build-done');
    await expect(replyRow(page, 'The release build finished cleanly.')).toBeVisible();
    await waitForGate(harness, 'watch-event');
    await advance(harness, mockId, 'watch-event');
    await expect(replyRow(page, WATCH_REPLY)).toBeVisible();

    const wakes = page.locator('[data-testid="notification-row"][data-notification-kind="background_wake"]');
    // The Monitor event's only: the build's completion notice is its own
    // row, checked below.
    await expect(wakes).toHaveCount(1);
    const watchWake = wakes.filter({ hasText: WATCH_DESC });
    // The wake notice is an activity-run item: a run of one between the
    // two replies, whose collapsed header shows the notice's line.
    await expect(page.getByTestId('activity-run').filter({ has: watchWake })).toHaveCount(1);
    await page.getByTestId('activity-run').filter({ has: watchWake }).getByTestId('activity-run-header').click();
    await expect(wakes).toHaveCount(0);
    const wakeLine = page.getByTestId('activity-run-header-notification');
    await expect(wakeLine).toHaveCount(1);
    await expect(wakeLine).toContainText(WATCH_DESC);
    await page.getByTestId('activity-run-header').filter({ has: wakeLine }).click();
    await expect(wakes).toHaveCount(1);
    await expectClearOfComposer(page, watchWake);
    await expectClearOfComposer(page, replyRow(page, WATCH_REPLY));
    await shot(page, testInfo, 'e7-idle-wake.png');

    // The build's completion row is the one notice of what woke its turn.
    const buildDone = page.locator('[data-item-id]').filter({ hasText: 'make release' });
    await expect(buildDone).toHaveCount(1);
    await expectAbove(replyRow(page, ARMED_REPLY), buildDone);
    await expectAbove(buildDone, replyRow(page, 'The release build finished cleanly.'));
    await expect(watchWake).toContainText(watchEvent);
    await expectAbove(replyRow(page, 'The release build finished cleanly.'), watchWake);
    await expectAbove(watchWake, replyRow(page, WATCH_REPLY));
  });
});
