// An assistant's posts end to end on both mock providers: its current
// thread's turns run live (posts-run.spec.ts seeds a posts turn's rows
// instead, posts-streaming.spec.ts reads a post while it is written). Text
// between post tags is the turn's message and the turn's other prose folds
// into its activity run. A turn that ends with <ao:quiet/> shows nothing:
// the thread stays read and no completion is said. A turn that ends with
// neither is reminded once, through the Stop hook the app registers with
// the provider: a model that answers the reminder by posting ends the turn
// with its post and no flag, and one that does not is flagged as a problem.
// A post's needs raises the flag with the post's first line as its reason,
// and a later post's needs none lowers it and takes its notification back.
// Every turn settles once, and the session never warns that the turn-end
// check did not arrive. On Claude, a message sent while the reminded turn
// runs its continuation and drained inside it splits that turn mid-turn,
// after the continuation's post, and the post still shows.
import { expect, test, type SeedResult } from './fixtures.js';
import { assistantRow, rowIn, rowStates } from './sidebar-sections-helpers.js';
import type { NotificationSend } from './standing-agent-wake-helpers.js';
import {
  POSTS_REMINDER,
  QUIET_END,
  advanceGate,
  awaitGate,
  expectTurnAnswered,
  isStopHookRun,
  postText,
  postTurn,
  setScenario,
  threadToolsScenario,
} from './thread-tools-helpers.js';
import type { HarnessApp, HarnessMockEventData } from '../src/harness.js';

const POST = 'The board is clear: nothing is blocked.';
const FOLDED = 'Checked every column before posting.';
const QUIET_PROSE = 'Nothing on the board needs the user.';
const UNPOSTED = 'Looked at the board and stopped there.';
const BEFORE_REMINDER = 'Glanced at the board.';
const REMINDED_POST = 'Two cards moved to Done.';
const DECISION = 'Pick a column for the new card.';
const LOWERED = 'Moved the card to Review myself.';
const DRAINED = 'Also check the Doing column.';
const DRAINED_POST = 'Doing is empty too.';

/**
 * An assistant's current thread on provider and an ordinary thread beside
 * it; home is where the assistant's sessions run.
 */
async function postsAssistant(harness: HarnessApp, provider: 'claude' | 'codex', name: string) {
  // A page is open; the focused-window default would hold every
  // notification a test reads.
  await harness.rpc('UpdateSettings', { assistantsEnabled: true, notifyQuietWhen: 'never' });
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name, repo: {},
      threads: [
        { title: 'Board assistant', provider, turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }] },
        { title: 'Elsewhere', provider: 'claude', turns: [{ userText: 'Hello', items: [{ kind: 'assistant_text', summary: 'Hi.' }] }] },
      ],
    }],
  });
  const [agent, elsewhere] = seed.projects[0].threadIds;
  const { home } = await harness.rpc<{ home: string }>('HarnessMakeAssistant', agent);
  return { agent, elsewhere, home };
}

for (const provider of ['claude', 'codex'] as const) {
  test(`${provider}: a posts session posts, ends quiet, is reminded once and flags`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const { agent, elsewhere, home } = await postsAssistant(harness, provider, `posts-session-${provider}`);
    await setScenario(harness, home, threadToolsScenario({
      name: `posts-session-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [
        { text: `${FOLDED}\n${postText(POST)}` },
        { text: `${QUIET_PROSE}\n${QUIET_END}` },
        { text: BEFORE_REMINDER, continuation: postTurn(REMINDED_POST) },
        { text: UNPOSTED },
        postTurn(`${DECISION}\nIt fits Doing or Review.`, [], 'decision'),
        postTurn(LOWERED, [], 'none'),
        // The barrier the settlements are counted through.
        { text: QUIET_END },
      ],
      afterTurns: 'silent',
    }));
    const sends = (kind: string) => (data: NotificationSend) => !data.retract && data.kind === kind && data.target.threadId === agent;
    const count = (predicate: (data: NotificationSend) => boolean) => harness.countEvents<NotificationSend>('notification:send', predicate);
    const runs = (decision: 'block' | 'allow') => harness.countEvents<HarnessMockEventData>('harness:mock', isStopHookRun(home, decision));
    // Each turn's settlement, by turn index; a turn settles once.
    type TurnCompleted = { threadId?: string; turnIndex?: number; quiet?: boolean };
    const settlements = harness.watchEvents<TurnCompleted>('provider:turn_completed', (data) => data.threadId === agent);
    const settledTurns: number[] = [];
    const settled = async (predicate: (data: TurnCompleted) => boolean = () => true) => {
      const data = await harness.waitForEvent<TurnCompleted>(
        'provider:turn_completed', (data) => data.threadId === agent && predicate(data), 60_000);
      settledTurns.push(data.turnIndex ?? -1);
    };
    // Barrier: the page has applied everything sent before this rename.
    let renames = 0;
    const caughtUp = async () => {
      const title = `Elsewhere ${++renames}`;
      await harness.rpc('RenameThread', elsewhere, title);
      await expect(rowIn(page, elsewhere)).toContainText(title);
    };

    await harness.open(page);
    await assistantRow(page, agent).click();
    const timeline = page.getByTestId('message-timeline-scroll');
    await expect(timeline).toBeVisible();

    // ---- A post is the turn's message; the rest folds into its run.
    await harness.send(agent, 'how is the board?');
    await settled();
    await expect(timeline.getByText(POST)).toBeVisible();
    const run = timeline.getByTestId('activity-run').last();
    await expect(run).toHaveAttribute('data-collapsed', 'true');
    await expect(timeline.getByText(FOLDED)).toHaveCount(0);
    await expect(timeline.getByTestId('activity-run').getByText(POST)).toHaveCount(0);
    await run.getByTestId('activity-run-header').click();
    await expect(run.getByText(FOLDED)).toBeVisible();
    // The post settled the turn: its check let it end at once.
    expect(runs('block')).toBe(0);
    await expect.poll(() => runs('allow')).toBe(1);

    // ---- A quiet turn shows nothing and the thread stays read.
    await rowIn(page, elsewhere).click();
    await expect.poll(async () => (await rowStates(page, [agent]))[agent]).toMatchObject({ bold: false, status: null, attention: null });
    const restsBefore = count(sends('turn-complete'));
    await harness.send(agent, 'anything new?');
    await settled((data) => data.quiet === true);
    await caughtUp();
    expect((await rowStates(page, [agent]))[agent]).toMatchObject({ bold: false, status: null, attention: null });
    expect(runs('block')).toBe(0);

    // ---- A turn the model answers the reminder for by posting ends with
    // the post and no flag.
    const remindedFirst = harness.waitForEvent<HarnessMockEventData>('harness:mock', isStopHookRun(home, 'block'), 60_000);
    await harness.send(agent, 'and the done column?');
    expect((await remindedFirst).report.input).toBe(POSTS_REMINDER);
    await settled();
    await caughtUp();
    expect(runs('block')).toBe(1);
    await expect.poll(() => runs('allow')).toBe(3);
    // This turn said its completion and the quiet turn said none: a second
    // one would show by the flag below, which is said in order after both.
    const rests = restsBefore + 1;
    await expect.poll(() => count(sends('turn-complete'))).toBe(rests);
    expect(count(sends('thread-attention'))).toBe(0);
    expect((await rowStates(page, [agent]))[agent].attention).toBeNull();

    // ---- A turn with neither is reminded once, then flagged.
    const reminded = harness.waitForEvent<HarnessMockEventData>('harness:mock', isStopHookRun(home, 'block'), 60_000);
    const problem = harness.waitForEvent<NotificationSend>('notification:send', sends('thread-attention'), 60_000);
    await harness.send(agent, 'look again');
    expect((await reminded).report.input).toBe(POSTS_REMINDER);
    await settled();
    expect((await problem).body).toBe('Hit a problem that needs you');
    await caughtUp();
    expect(runs('block')).toBe(2);
    await expect.poll(() => runs('allow')).toBe(4);
    // The flagged turn said no completion.
    expect(count(sends('turn-complete'))).toBe(rests);
    expect((await rowStates(page, [agent]))[agent]).toMatchObject({
      bold: true,
      attention: { kind: 'problem', reason: 'Ended a turn without posting' },
    });

    // ---- A post's needs replaces the flag with its kind and first line.
    const decided = harness.waitForEvent<NotificationSend>('notification:send', sends('thread-attention'), 60_000);
    await harness.send(agent, 'what should I do with the new card?');
    await settled();
    expect((await decided).body).toBe('Needs your decision');
    await caughtUp();
    expect((await rowStates(page, [agent]))[agent]).toMatchObject({ bold: true, attention: { kind: 'decision', reason: DECISION } });

    // ---- A later post's needs none lowers it and takes its notification back.
    const withdrawn = harness.waitForEvent<NotificationSend>(
      'notification:send', (data) => Boolean(data.retract) && data.id === `attention:${agent}`, 60_000);
    await harness.send(agent, 'never mind, handle it');
    await settled();
    await withdrawn;
    await caughtUp();
    expect((await rowStates(page, [agent]))[agent].attention).toBeNull();
    const thread = await harness.rpc<{ attention?: unknown }>('GetThread', agent);
    expect(thread.attention ?? null).toBeNull();
    expect(runs('block')).toBe(2);

    // ---- Every turn settled once: a second settlement of any of them
    // would arrive before a later turn's, which is the barrier.
    await settlements.expectExactlyThrough(7, async () => {
      await harness.send(agent, 'anything else?');
      await settled((data) => data.quiet === true);
    }, 'settlements of the seven turns');
    expect(new Set(settledTurns).size).toBe(7);
    for (const turnIndex of settledTurns) {
      expect(harness.countEvents<TurnCompleted>(
        'provider:turn_completed', (data) => data.threadId === agent && data.turnIndex === turnIndex), `turn ${turnIndex}`).toBe(1);
    }
    // The turn-end check reached the app at every end: no warning row.
    const warnings = (await harness.items<Record<string, unknown>>(agent, true))
      .filter((item) => JSON.stringify(item).includes('turn_end_check'));
    expect(warnings).toEqual([]);

    // ---- The posts are the thread's messages; the quiet and the unposted
    // turns' prose is not.
    await assistantRow(page, agent).click();
    for (const text of [POST, REMINDED_POST, DECISION, LOWERED]) await expect(timeline.getByText(text)).toBeVisible();
    for (const text of [QUIET_PROSE, UNPOSTED, BEFORE_REMINDER]) await expect(timeline.getByText(text)).toHaveCount(0);
    await expect(timeline.getByText('did not receive the turn-end check')).toHaveCount(0);
  });
}

// A message sent while the reminded turn runs its continuation reaches the
// CLI, which holds it, and a continuation that runs tools drains it after a
// tool result, inside the invocation: one result, no second init
// (claude-wire.md, Reading the delivery flavour). The message splits the
// reminded turn, which changes course: the app reads its delivery as mid
// turn, its row lands in that turn after the post, and the post shows.
test('claude: a message drained inside the reminded continuation splits the turn and its post shows', async ({ harness, page }) => {
  test.setTimeout(120_000);
  const { agent, home } = await postsAssistant(harness, 'claude', 'posts-session-drain');
  await setScenario(harness, home, threadToolsScenario({
    name: 'posts-session-drain',
    provider: 'claude',
    echoUserMessage: true,
    holdQueuedInput: true,
    turns: [{
      text: BEFORE_REMINDER,
      continuation: {
        steps: [{ gate: 'continuing' }, { say: postText(DRAINED_POST) }, { drainQueued: true }],
      },
    }],
    afterTurns: 'silent',
  }));
  await harness.open(page);
  await assistantRow(page, agent).click();
  const timeline = page.getByTestId('message-timeline-scroll');
  await expect(timeline).toBeVisible();

  const reminded = harness.waitForEvent<HarnessMockEventData>('harness:mock', isStopHookRun(home, 'block'), 60_000);
  const continuing = awaitGate(harness, 'continuing', home);
  await harness.send(agent, 'how is the board?');
  expect((await reminded).report.input).toBe(POSTS_REMINDER);
  const parked = await continuing;
  await harness.send(agent, DRAINED);
  await expect.poll(async () => {
    const live = await harness.rpc<{ flushedItems?: unknown[] }>('GetThreadLiveState', agent);
    return live.flushedItems?.length ?? 0;
  }, { message: 'the message never reached the running session' }).toBe(1);
  await advanceGate(harness, parked.mockId, 'continuing');

  // The drained message's row lands in the reminded turn, after its post,
  // and its delivery split that turn rather than opening one of its own.
  type Row = { id: string; kind: string; summary?: string; turnIndex: number };
  let drainedRow = '';
  await expect.poll(async () => {
    const items = await harness.items<Row>(agent, true);
    const at = (match: (item: Row) => boolean) => items.findIndex(match);
    const asked = at((item) => item.kind === 'user_text' && item.summary === 'how is the board?');
    const post = at((item) => item.kind === 'assistant_text' && item.summary === DRAINED_POST);
    const drained = at((item) => item.kind === 'user_text' && item.summary === DRAINED);
    if (asked < 0 || post < 0 || drained < 0) return 'rows missing';
    drainedRow = items[drained].id;
    const turn = items[asked].turnIndex;
    return { postInTurn: items[post].turnIndex === turn, drainedInTurn: items[drained].turnIndex === turn, drainedAfterPost: drained > post };
  }, { message: 'the drained message is not in the reminded turn after its post' })
    .toEqual({ postInTurn: true, drainedInTurn: true, drainedAfterPost: true });
  const started = await harness.waitForEvent<{ threadId?: string; userItemId?: string; state?: string; delivery?: string }>(
    'provider:command_lifecycle', (data) => data.threadId === agent && data.userItemId === drainedRow && data.state === 'started', 60_000);
  expect(started.delivery).toBe('mid_turn');
  await expect(timeline.getByText(DRAINED)).toBeVisible();
  await expect(timeline.getByText(DRAINED_POST)).toBeVisible();
});

// Posts are the assistant's text, so an assistant whose thread tools are off
// still posts, ends quiet and is checked at each turn's end.
for (const provider of ['claude', 'codex'] as const) {
  test(`${provider}: an assistant without thread tools still posts`, async ({ harness, page }) => {
    const { agent, home } = await postsAssistant(harness, provider, `posts-without-tools-${provider}`);
    await harness.rpc('UpdateSettings', { threadToolsEnabled: false });
    await setScenario(harness, home, threadToolsScenario({
      name: `posts-without-tools-${provider}`,
      provider,
      echoUserMessage: true,
      turns: [{ text: `${FOLDED}\n${postText(POST)}` }, { text: QUIET_END }],
      afterTurns: 'silent',
    }));
    await harness.open(page);
    await assistantRow(page, agent).click();
    const timeline = page.getByTestId('message-timeline-scroll');
    await harness.send(agent, 'how is the board?');
    await expectTurnAnswered(harness, { cwd: home });
    await expect(timeline.getByText(POST, { exact: true })).toBeVisible();
    await expect(timeline.getByText(FOLDED)).toHaveCount(0);
    await harness.send(agent, 'anything new?');
    await expectTurnAnswered(harness, { cwd: home });
    await harness.waitForEvent<{ threadId?: string; quiet?: boolean }>(
      'provider:turn_completed', (data) => data.threadId === agent && data.quiet === true, 60_000);
    await harness.rpc('UpdateSettings', { threadToolsEnabled: true });
  });
}
