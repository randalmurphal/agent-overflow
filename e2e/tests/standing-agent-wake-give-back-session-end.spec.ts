// Answers and remote completions given back to their owners when a session
// ends (docs/specs/standing-agents.md, "Wake supervisor"), end to end on
// both mock providers.
//
// Coverage: an answer and a remote completion a dying session never took in
// going back to their request and watch; a Stop or an archive giving back
// what the session never confirmed; and a Codex completion the provider
// took in before its session died reaching the agent twice and the person
// once.
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

import { test, expect } from './fixtures.js';
import { harnessTiming, launchHarness, type HarnessMockEventData } from '../src/harness.js';
import { startTogether } from './launch-helpers.js';
import { pairBuildBox } from './build-box-helpers.js';
import {
  advanceGate,
  awaitTurnCompleted,
  setScenario,
  threadToolsScenario,
  type ProviderName,
} from './thread-tools-helpers.js';
import {
  wakeInput,
  laterMessage,
  countInputs,
  completionRows,
  openRunsFor,
  shoot,
  type NotificationSend,
} from './standing-agent-wake-helpers.js';
import { giveBackCaller, inputWith } from './standing-agent-wake-give-back-helpers.js';

// The first rung of the wake retry ladder a session end books a completion
// on (threadWakeRetryBase, half a minute in the product). The ladder's
// product length is a unit test's (internal/app).
const WAKE_RETRY_MS = 3_000;
const SHORT_WAKE_RETRY = { env: harnessTiming({ 'wake-retry': `${WAKE_RETRY_MS}ms` }) };

// A thread request's answer and a remote job's completion that a session
// read and died before taking in go back to their owners, not to the
// composer. The provider was handed each one, so no queue row is left: the
// request is owed and disarmed, and the watch is pending again. A session
// that keeps dying would be restarted for the completion every few seconds,
// so the watcher delivers it again on the ladder a request's undelivered
// wake is retried on: the first redelivery is half a minute out. Each goes
// to a session that reads it and holds: Claude's still starting, Codex's in
// a turn that never echoes it.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: an answer and a remote completion a dying session never took in go back to their owners`, async ({
    page,
  }) => {
    test.setTimeout(300_000);
    const ANSWER = 'The release notes are ready: five fixes.';
    const [harness, remote] = await startTogether(launchHarness(SHORT_WAKE_RETRY), launchHarness());
    try {
      const computer = await pairBuildBox(harness, remote);
      const g = await giveBackCaller(() => harness, remote, computer, provider, 'give-back-death', ANSWER);

      // Each held write keeps one recovery row until echo or give-back.
      await g.holdNextSession(`give-back-death-answer-held-${provider}`);
      await advanceGate(harness, g.responder.mockId, 'answer');
      const answerInput = await wakeInput(harness, g.callerPath, ANSWER, 60_000);
      const answerMock = await g.heldMock(answerInput);
      await expect.poll(() => g.state()).toMatchObject({ request: { delivered: 1, how: 'queued', notify: 1 }, rows: 1, written: 1 });
      expect(g.marks().answer).toBe(0);
      // The death's teardown starts the thread's session again, and that
      // session is the one the completion reaches, so it holds too. No Stop
      // comes between: StopSession takes a registered session only, and the
      // restart may still be starting.
      await g.held(`give-back-death-completion-held-${provider}`);
      const answerDeath = harness.waitForEvent<NotificationSend>(
        'notification:send',
        (data) => !data.retract && data.kind === 'error' && data.id === `thread:${g.caller}`,
        30_000,
      );
      const answerAgain = harness.watchEvents('harness:mock', inputWith(g.callerPath, ANSWER));
      await harness.rpc('HarnessMockCommand', answerMock, { type: 'exit', code: 1 });
      expect((await answerDeath).body).toBe('The provider stopped. Open the thread to see why.');
      await expect
        .poll(() => g.state().request, { timeout: 30_000 })
        .toEqual({ delivered: 0, how: '', notify: 0 });
      expect(g.state()).toMatchObject({ request: { delivered: 0, how: '', notify: 0 }, draft: '', rows: 0 });

      // ---- The completion. Its delivery is the answer's barrier: an answer
      // queued again would reach the next session before it.
      let completionInput!: HarnessMockEventData;
      await answerAgain.expectNoneThrough(async () => {
        await writeFile(g.release, '');
        completionInput = await wakeInput(harness, g.callerPath, g.completion, 60_000);
      }, 'the answer a dying session never took in was delivered again');
      expect(g.state().draft).toBe('');
      const completionMock = await g.heldMock(completionInput);
      await expect.poll(() => g.state()).toMatchObject({ watch: 'queued', rows: 1, written: 1 });
      await g.healthy(`give-back-death-completion-after-${provider}`);
      // The first death's notification may still stand (Claude's held start
      // never retracts it), so this one is not waited for.
      const died = Date.now();
      await harness.rpc('HarnessMockCommand', completionMock, { type: 'exit', code: 1 });
      // The watch goes pending again with its first redelivery booked one
      // rung of the wake retry ladder out, and the watcher, which polls every
      // two seconds, leaves it alone until then. It is delivered once to the
      // session the watcher starts, and the echo confirms it. The rung count
      // stays on the row through the delivery; the booked moment does not
      // (the watcher's check of the job books its next one), so the
      // redelivery is held to the rung itself.
      await expect.poll(() => countInputs(harness, g.callerPath, g.completion), { timeout: 60_000 }).toBe(2);
      expect(g.marks().attempts, 'the redelivery was booked on another rung of the ladder').toBe(1);
      const [, redelivered] = harness.eventTimes('harness:mock', inputWith(g.callerPath, g.completion));
      expect(redelivered, 'the watcher delivered the completion short of one rung').toBeGreaterThanOrEqual(died + WAKE_RETRY_MS);
      const third = harness.watchEvents('harness:mock', inputWith(g.callerPath, g.completion));
      await awaitTurnCompleted(harness, g.caller);
      expect(g.state()).toEqual({ request: { delivered: 0, how: '', notify: 0 }, watch: 'queued', draft: '', rows: 0, written: 0 });
      expect(g.marks().completion).toBe(1);
      await third.expectNoneThrough(() => laterMessage(harness, g.caller, g.callerPath), 'the completion was delivered a third time');

      await harness.open(page);
      await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
      await openRunsFor(page, completionRows(page).last());
      await shoot(
        page,
        `${provider}-death-returns-a-completion-to-its-watch.png`,
        completionRows(page).last(),
      );
    } finally {
      await Promise.allSettled([harness.close(), remote.close()]);
    }
  });
}

// A person's Stop or an archive that ends a session holding an answer or a
// completion it was handed and never confirmed gives it back: the request is
// owed and disarmed, and the watch is pending. Neither goes to the composer.
// A Stop or an archive is not a session dying on its own, so the completion
// is due at once: the watcher delivers it at its next poll once the thread
// is unarchived, well inside the half minute a session end would book.
for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: a Stop or an archive gives back an answer and a completion the session never confirmed`, async ({ pairedHarness, page }) => {
    test.setTimeout(240_000);
    const ANSWER = 'The release notes are ready: six fixes.';
    const { home: harness, remote, computer } = pairedHarness;
    const g = await giveBackCaller(() => harness, remote, computer, provider, 'give-back-stop', ANSWER);

    // ---- The answer, and a Stop.
    await g.holdNextSession(`give-back-stop-answer-held-${provider}`);
    await advanceGate(harness, g.responder.mockId, 'answer');
    await g.heldMock(await wakeInput(harness, g.callerPath, ANSWER, 60_000));
    await expect.poll(() => g.state()).toMatchObject({ request: { delivered: 1, how: 'queued', notify: 1 }, rows: 1, written: 1 });
    expect(g.marks().answer).toBe(0);
    const answerAgain = harness.watchEvents('harness:mock', inputWith(g.callerPath, ANSWER));
    await harness.stopSession(g.caller);
    expect(g.state()).toMatchObject({ request: { delivered: 0, how: '', notify: 0 }, draft: '', rows: 0 });

    // ---- The completion, and an archive. Its delivery is the answer's
    // barrier: an answer queued again would reach the next session first.
    let completionInput!: HarnessMockEventData;
    await answerAgain.expectNoneThrough(async () => {
      await g.holdNextSession(`give-back-stop-completion-held-${provider}`);
      await writeFile(g.release, '');
      completionInput = await wakeInput(harness, g.callerPath, g.completion, 60_000);
    }, 'the answer the Stop gave back was delivered again');
    expect(g.state().draft).toBe('');
    await g.heldMock(completionInput);
    await expect.poll(() => g.state()).toMatchObject({ watch: 'queued', rows: 1, written: 1 });
    expect(g.marks().completion).toBe(0);
    await g.healthy(`give-back-stop-completion-after-${provider}`);
    await harness.rpc('ArchiveThread', g.caller);
    // Due at once, not booked on the ladder; the watcher's due query
    // (internal/store remoteWatchCheckable) skips an archived thread's
    // watches, so it waits for the unarchive.
    expect(g.state()).toMatchObject({ watch: 'pending', draft: '', rows: 0 });
    expect(g.marks().attempts).toBe(0);

    await harness.rpc('UnarchiveThread', g.caller);
    await expect.poll(() => countInputs(harness, g.callerPath, g.completion), { timeout: 20_000 }).toBe(2);
    const third = harness.watchEvents('harness:mock', inputWith(g.callerPath, g.completion));
    await awaitTurnCompleted(harness, g.caller);
    expect(g.state()).toEqual({ request: { delivered: 0, how: '', notify: 0 }, watch: 'queued', draft: '', rows: 0, written: 0 });
    expect(g.marks()).toMatchObject({ completion: 1, attempts: 0 });
    await third.expectNoneThrough(() => laterMessage(harness, g.caller, g.callerPath), 'the completion was delivered a third time');

    await harness.open(page);
    await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
    await openRunsFor(page, completionRows(page).last());
    await shoot(
      page,
      `${provider}-archive-returns-an-unconfirmed-completion-to-its-watch.png`,
      completionRows(page).last(),
    );
  });
}

// The cost the give-back accepts, shown on Codex. The provider records a
// message in its thread when it takes it in, and the session died before
// the echo confirmed the completion, so it goes back to its watch and the
// watcher delivers it again into the thread the next session resumes. The
// agent then holds it twice; the person sees one row for it and an empty
// composer. A crash leaves the same state, but its relaunch resumes the
// thread during boot, before a client is connected to see the resume.
test('codex: a completion the provider took in before its session died reaches the agent twice and the person once', async ({ page }) => {
  test.setTimeout(300_000);
  const provider = 'codex';
  const [harness, remote] = await startTogether(launchHarness(SHORT_WAKE_RETRY), launchHarness());
  try {
    const computer = await pairBuildBox(harness, remote);
    const g = await giveBackCaller(() => harness, remote, computer, provider, 'give-back-duplicate', 'Unused.');
    // A session that records each message in its thread as it takes it in,
    // as Codex writes the user message to the rollout, then holds the turn
    // without echoing it.
    await harness.stopSession(g.caller);
    await setScenario(harness, g.callerPath, {
      ...threadToolsScenario({
        name: 'give-back-duplicate-held',
        provider,
        echoUserMessage: true,
        turns: [{ steps: [{ gate: 'hold' }], text: 'unreached', echo: false }],
        afterTurns: 'silent',
      }),
      codex: { keepHistory: true },
    });
    await writeFile(g.release, '');
    const held = await g.heldMock(await wakeInput(harness, g.callerPath, g.completion, 60_000));
    await expect.poll(() => g.state()).toMatchObject({ watch: 'queued', rows: 1, written: 1 });
    expect(g.marks().completion).toBe(0);
    await g.healthy('give-back-duplicate-after');
    await harness.rpc('HarnessMockCommand', held, { type: 'exit', code: 1 });
    await expect.poll(() => g.state().watch, { timeout: 30_000 }).toBe('pending');

    // The redelivery resumes the thread, which already holds the completion.
    const resumed = () =>
      harness.countEvents<HarnessMockEventData>(
        'harness:mock',
        (ev) => ev.report.kind === 'history_resumed' && ev.cwd === g.callerPath && (ev.report.input ?? '').includes(g.completion),
      );
    await expect.poll(() => countInputs(harness, g.callerPath, g.completion), { timeout: 90_000 }).toBe(2);
    const third = harness.watchEvents('harness:mock', inputWith(g.callerPath, g.completion));
    await awaitTurnCompleted(harness, g.caller);
    await third.expectNoneThrough(() => laterMessage(harness, g.caller, g.callerPath), 'the completion was delivered a third time');
    expect(
      { resumed: resumed(), redelivered: countInputs(harness, g.callerPath, g.completion) - 1 },
      'the resumed session holds the completion from its thread and from the redelivery',
    ).toEqual({ resumed: 1, redelivered: 1 });
    const conn = new DatabaseSync(join(g.dataDir, 'agent-overflow.db'), { readOnly: true });
    let rows: number;
    try {
      rows = (
        conn
          .prepare(`SELECT COUNT(*) AS n FROM items WHERE thread_id = ? AND kind = 'user_text' AND summary LIKE ?`)
          .get(g.caller, `%${g.requestId}%`) as { n: number }
      ).n;
    } finally {
      conn.close();
    }
    expect(rows, 'the person sees the completion once').toBe(1);
    expect(g.state()).toMatchObject({ watch: 'queued', draft: '', rows: 0 });
    expect(g.marks().completion).toBe(1);

    await harness.open(page);
    await page.getByTestId('thread-row').getByText('Weekly planner', { exact: true }).click();
    const completion = completionRows(page);
    await openRunsFor(page, completion.first());
    await expect(completion).toHaveCount(1);
    await expect(page.getByTestId('composer-root').locator('textarea')).toHaveValue('');
    await shoot(page, 'codex-duplicate-after-death-shows-one-completion.png', completion);
  } finally {
    await Promise.allSettled([harness.close(), remote.close()]);
  }
});
