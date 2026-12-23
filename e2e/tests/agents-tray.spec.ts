// The activity rail's Agents segment (docs/specs/standing-agents.md,
// "Agents segment"), end to end: the rows, a row's Stop, Stop All and an
// incoming row on both mock providers; a rested worker's later runs on the
// Claude mock.
//
// Coverage: a spawn appears as a running row with its title and provider; a
// send with notify appears; the spawn's own spawn nests under it; a row
// blocked on an approval says so, and runs again once it is answered; a
// settled row shows its outcome, and its click lands on the wake item that
// carried its answer; a click opens the target in a pane; a row's Stop
// cancels the request for the user, keeps the caller's wake armed with the
// user named, brings the spawned child to rest (its turn cut, its session
// ended with its background shell) and the grandchild with it, whose
// request is cancelled with its wake disarmed, so the child takes no new
// turn and nothing starts it again, while a later message does; the stopped row
// lingers and leaves for Past, where the segment stays; the grandchild's
// approval is routed to the child that spawned it; Stop All cascades;
// Background's Stop All leaves the rows; the thread's own Stop does not
// cascade; and an answer held in the caller's queue (its session cannot
// start) is an incoming row there, named by its sender and kind, whose Stop
// withdraws it and leaves the answer owed with its wake disarmed. A row is
// a run: once a spawned worker with no sidebar row answered and rested, a
// person's message to it is a nudge, one running row of its spawner's,
// counted, that joins Past at the worker's rest and delivers the spawner
// nothing; the spawner's own send to it is one row, the send's, counted
// once, offering Show in Sidebar, beside the spawn and the nudge in Past,
// and joins Past itself once the worker rests. Two open sends to a thread
// the caller did not spawn are one row, `1 running`: when the first settles
// the second takes the row over, each in Past with its own answer, and one
// Stop, the row's or Stop All, cancels both and cuts the one turn, reported
// as one agent. The cross-computer rows are
// thread-tools-paired.spec.ts's.
import { expect, type SeedResult } from './fixtures.js';
import type { HarnessApp, HarnessMockEventData } from '../src/harness.js';
import { rename } from 'node:fs/promises';
import { captureProcessIdentity, processHoldState, type ProcessIdentity } from '../src/harness-process.js';
import { advanceGate, awaitGate, awaitMockInput, awaitToolAnswer, awaitTurnCompleted, setScenario, threadToolsScenario, type ProviderName } from './thread-tools-helpers.js';
import { capture } from './wake-rows-helpers.js';
import { scrollTimelineToTop } from './standing-agent-home-contents-helpers.js';
import {
  CHILD,
  GRAND,
  LEAD,
  PEER,
  agentRow,
  approvalTool,
  agentsBody,
  heldSendIds,
  ledgerRow,
  mockInterrupt,
  openAgentRow,
  openAgents,
  openPast,
  pastRow,
  pastTotal,
  seedAgentsTree,
  seedPeerSentTwice,
  startTree,
  test,
} from './agents-tray-helpers.js';

const USER_STOP = 'The user stopped it from the Agents tray';

/** How many provider sessions have started in cwd: each start registers a new mock there. */
function sessionStarts(harness: HarnessApp, cwd: string): number {
  return harness.countEvents<HarnessMockEventData>('harness:mock', (ev) => ev.report.kind === 'registered' && ev.cwd === cwd);
}

/** The one live mock in cwd: its id and the process id it registered with. */
async function liveMockIn(harness: HarnessApp, cwd: string): Promise<{ mockId: string; pid: number }> {
  const mocks = await harness.rpc<{ mockId: string; exited: boolean; registration: { cwd: string; pid: number } }[]>('HarnessListMocks');
  const live = mocks.filter((mock) => mock.registration.cwd === cwd && !mock.exited);
  expect(live, `one live session in ${cwd}`).toHaveLength(1);
  expect(live[0].registration.pid, 'the session registered a process id').toBeGreaterThan(0);
  return { mockId: live[0].mockId, pid: live[0].registration.pid };
}

/**
 * Whether the captured process no longer holds its pid: it exited, or the
 * pid now names another process. Either way the captured one is gone, a
 * mock's exit report or not.
 */
async function processGone(identity: ProcessIdentity): Promise<boolean> {
  return (await processHoldState(identity)) !== 'held';
}

interface TurnCompleted {
  threadId: string;
  turnIndex: number;
  completedAt: number;
  errorMessage?: string;
  aborted?: boolean;
  stopReason?: string;
}

/** The assistant texts of one turn of the thread, read from a bounded page. */
async function turnReplies(harness: HarnessApp, threadId: string, turnIndex: number): Promise<string[]> {
  const page = await harness.rpc<{ items: { kind: string; summary: string; turnIndex: number }[] }>(
    'ListItemsAfterCursor', threadId, { turnIndex, itemIndex: -1, itemId: '' }, 50, {},
  );
  return page.items.filter((item) => item.turnIndex === turnIndex && item.kind === 'assistant_text').map((item) => item.summary);
}

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: rows list, nest, block, settle and leave; a row's Stop brings the child to rest`, async ({ harness, page }) => {
    test.setTimeout(300_000);
    const tree = await seedAgentsTree(harness, provider, `agents-${provider}`);
    const approvalSeen = harness.waitForEvent<{ action: string; request?: { requestId: string; threadId: string; toolName: string } }>(
      'provider:approval', (ev) => ev.action === 'request' && ev.request?.toolName === approvalTool(provider), 90_000);
    const started = await startTree(harness, tree);
    const approval = await approvalSeen;
    expect(approval.request!.threadId).toBe(started.grand);
    // A seeded thread is listed once it has a message.
    await harness.open(page);

    const toggle = await openAgents(page, LEAD);
    const child = agentRow(page, started.childToken);
    const grand = agentRow(page, started.grandToken);
    const send = agentRow(page, started.sendToken);
    await expect(page.getByTestId('activity-rail-agents-count').filter({ visible: true })).toHaveText('3');
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await expect(child.getByTestId('agent-tray-row-title')).toHaveText(CHILD);
    await expect(child.getByTestId('agent-tray-row-provider')).toHaveAttribute('data-provider', provider);
    await expect(child.getByTestId('agent-tray-row-state')).toHaveText('running');
    await expect(child).toHaveAttribute('data-depth', '0');
    await expect(grand).toHaveAttribute('data-depth', '1');
    await expect(grand.getByTestId('agent-tray-row-title')).toHaveText(GRAND);
    await expect(grand.getByTestId('agent-tray-row-state')).toHaveText('blocked');
    await expect(grand.getByTestId('agent-tray-row-blocked')).toContainText(`Needs approval for ${approvalTool(provider)}`);
    // The child spawned it, so its approval went to the child, not the user.
    await expect(grand.getByTestId('agent-tray-row-blocked')).toContainText(`waiting on ${CHILD}`);
    await expect(send.getByTestId('agent-tray-row-title')).toHaveText(PEER);
    await expect(send).toHaveAttribute('data-kind', 'send');
    await capture(page, `agents-${provider}-running-blocked-nested.png`, agentsBody(page));

    // Answering the approval lets the grandchild run again.
    await harness.rpc('RespondToApproval', started.grand, { requestId: approval.request!.requestId, decision: 'allow' });
    await awaitGate(harness, 'grand-hold', tree.grandPath);
    await expect(grand.getByTestId('agent-tray-row-state')).toHaveText('running');

    // The peer answers: its row shows the outcome, and once the lead took
    // the answer in, its click leaves the tray and lands on the wake item.
    // Scrolled up to the lead's first message, past a report longer than
    // the pane, the wake row will be out of view; only the click can bring
    // it in. The scroll is done before the peer answers: the settled row
    // lingers AGENT_ROW_LINGER_MS from there, and the click must come
    // within it.
    const timeline = page.getByTestId('message-timeline-scroll').filter({ visible: true }).first();
    const firstAsk = timeline.getByText('run the release', { exact: true });
    await scrollTimelineToTop(page, firstAsk);
    const peerHold = await awaitGate(harness, 'peer-hold', tree.peerPath);
    await advanceGate(harness, peerHold.mockId, 'peer-hold');
    await expect(send).toHaveAttribute('data-settled', 'true', { timeout: 30_000 });
    await expect(send.getByTestId('agent-tray-row-state')).toHaveText(/finished|replied/);
    await expect(send.getByTestId('agent-tray-row-provider')).toHaveAttribute('data-provider', provider);
    await capture(page, `agents-${provider}-settled.png`, agentsBody(page));
    await expect(page.getByTestId('activity-rail-agents-count').filter({ visible: true })).toHaveText('2');
    const sendOpen = send.getByTestId('agent-tray-row-open');
    await expect(sendOpen).toHaveAttribute('aria-label', `Show the answer from ${PEER}`, { timeout: 30_000 });
    const listing = await harness.rpc<{ rows: { token: string; wakeItemId?: string }[] }>('ListThreadAgentRows', tree.lead);
    const wakeItemId = listing.rows.find((row) => row.token === started.sendToken)?.wakeItemId;
    expect(wakeItemId, 'the settled send names its wake item').toBeTruthy();
    const wakeItem = timeline.locator(`[data-item-id="${wakeItemId}"]`);
    await expect(firstAsk).toBeInViewport();
    if (await wakeItem.count() > 0) await expect(wakeItem).not.toBeInViewport();
    await sendOpen.click();
    await expect(wakeItem).toBeInViewport({ timeout: 10_000 });
    await expect(send).toHaveCount(0);

    // A click opens the child in a pane.
    await child.getByTestId('agent-tray-row-open').click();
    await expect(page.getByTestId('chat-header-title').filter({ hasText: CHILD })).toBeVisible();
    await page.getByTestId('thread-row-title').getByText(LEAD, { exact: true }).click();
    await expect(agentsBody(page)).toBeVisible();

    // The child's background shell is listed in its own Backgrounded set.
    await expect.poll(async () => (await harness.rpc<{ status: string }[]>('ListLiveBackgroundTasks', started.child))
      .filter((item) => item.status === 'running').length, { timeout: 30_000 }).toBe(1);

    // Stop on the child's row: the request is cancelled for the user and
    // the lead woken with the user named; the child's turn is interrupted,
    // its shell stopped, and the grandchild's request cancelled with its
    // wake disarmed and its turn interrupted, so the child, whose work the
    // person stopped, takes no new turn for it.
    const childInterrupted = mockInterrupt(harness, tree.childPath);
    const grandInterrupted = mockInterrupt(harness, tree.grandPath);
    const leadWoken = awaitMockInput(harness, { cwd: tree.leadPath, includes: [started.childToken, USER_STOP] });
    const childWoken = harness.watchEvents<HarnessMockEventData>(
      'harness:mock',
      (ev) => ev.report.kind === 'user_input' && ev.cwd === tree.childPath && (ev.report.input ?? '').includes(started.grandToken),
    );
    const startsAtStop = sessionStarts(harness, tree.childPath);
    // The child's session. The rest ends it, and in the harness that ends
    // its process: every Codex thread gets its own app-server with no idle
    // grace (acquireCodexConn), and a Claude session is its own process.
    const { mockId: original, pid: originalPid } = await liveMockIn(harness, tree.childPath);
    const originalProcess = await captureProcessIdentity(originalPid);
    await child.getByTestId('agent-tray-row-stop').click();
    // The stopped row lingers, watched for from the stop on; how long is
    // activityRailAgents.svelte.test.ts's.
    await Promise.all([
      expect(page.getByTestId('toast-message').filter({ hasText: `Stopped ${CHILD}` }))
        .toHaveText(`Stopped ${CHILD}: its turn, 1 background task and 1 agent of its own.`, { timeout: 30_000 }),
      expect(child.getByTestId('agent-tray-row-state')).toHaveText('stopped'),
    ]);
    expect((await childInterrupted).mockId, 'the stop interrupted the child\'s session').toBe(original);
    await grandInterrupted;
    await leadWoken;
    const lead = ledgerRow(harness, started.childToken)!;
    expect(lead.state).toBe('cancelled');
    expect(lead.answer).toContain(USER_STOP);
    expect(lead.notify, 'the pressed row keeps its wake armed').toBe(1);
    const nested = ledgerRow(harness, started.grandToken)!;
    expect(nested.state).toBe('cancelled');
    expect(nested.answer).toContain(USER_STOP);
    expect(nested.notify, 'the cascade disarms the nested wake').toBe(0);
    await expect.poll(async () => (await harness.rpc<{ status: string }[]>('ListLiveBackgroundTasks', started.child))
      .filter((item) => item.status === 'running').length, { timeout: 30_000 }).toBe(0);
    // Then it leaves.
    await expect(agentsBody(page).getByTestId('agent-tray-row')).toHaveCount(0, { timeout: 30_000 });
    // The segment stays for Past, which holds the send and the stopped child.
    await expect(agentsBody(page).getByTestId('activity-rail-agents-past-count')).toHaveText('2');
    // The child is at rest: its session ended with its shell, and nothing
    // started another one. A later message starts exactly one and is answered;
    // a wake for the stopped grandchild would have reached the child first.
    await expect.poll(() => processGone(originalProcess), { message: 'the stopped child\'s process is gone', timeout: 30_000 }).toBe(true);
    expect(sessionStarts(harness, tree.childPath), 'the stopped child came back').toBe(startsAtStop);
    await setScenario(harness, tree.childPath, threadToolsScenario({
      name: `agents-${provider}-child-again`, provider, echoUserMessage: true, turns: [{ text: 'Back on it.' }],
    }));
    expect(sessionStarts(harness, tree.childPath), 'a session started before the message').toBe(startsAtStop);
    const sentAt = Date.now();
    let taken!: HarnessMockEventData;
    let followUp!: TurnCompleted;
    await childWoken.expectNoneThrough(async () => {
      await harness.send(started.child, 'one more thing');
      // The waiters read the retained event log first, so the send's events
      // are not missed. The follow-up's own completion: the stopped turn's,
      // still in the event log, completed before the send.
      [taken, followUp] = await Promise.all([
        awaitMockInput(harness, { cwd: tree.childPath, includes: 'one more thing' }),
        harness.waitForEvent<TurnCompleted>(
          'provider:turn_completed', (ev) => ev.threadId === started.child && ev.completedAt >= sentAt, 60_000,
        ),
      ]);
    }, 'the child took a turn for the agent the person stopped');
    // A new session took the message, its turn settled, and it answered.
    expect(taken.mockId, 'the message reached a new session').not.toBe(original);
    expect(followUp.aborted ?? false, 'the follow-up turn was not aborted').toBe(false);
    expect(followUp.errorMessage ?? '', 'the follow-up turn reported no error').toBe('');
    // A provider can end a turn failed without an error message.
    expect(followUp.stopReason ?? '', 'the follow-up turn did not fail').not.toBe('error');
    expect(await harness.rpc('HarnessThreadsWorking', [started.child]), 'the child is at rest after its answer').toEqual([]);
    expect(await turnReplies(harness, started.child, followUp.turnIndex)).toContain('Back on it.');
    // The registration report rides its own path to the event stream, so
    // it can land after the turn's completion.
    await harness.waitForEvent<HarnessMockEventData>(
      'harness:mock', (ev) => ev.report.kind === 'registered' && ev.cwd === tree.childPath && ev.mockId !== original, 30_000,
    );
    expect(sessionStarts(harness, tree.childPath), 'the message started one session').toBe(startsAtStop + 1);
  });

  test(`${provider}: Stop All brings each spawn to rest; Background's Stop All and the thread's own Stop leave the rows`, async ({ harness, page }) => {
    test.setTimeout(300_000);
    const tree = await seedAgentsTree(harness, provider, `agents-all-${provider}`, { leadHolds: true });
    const started = await startTree(harness, tree);
    await awaitGate(harness, 'lead-hold', tree.leadPath);
    await harness.open(page);
    await awaitGate(harness, 'child-hold', tree.childPath);
    await openAgents(page, LEAD);
    await expect(agentsBody(page).getByTestId('agent-tray-row')).toHaveCount(3);

    // Background's Stop All stops the lead's own shell and nothing listed
    // under Agents.
    await page.getByTestId('activity-rail-background-toggle').filter({ visible: true }).click();
    await page.getByTestId('activity-rail-background-stop-all').filter({ visible: true }).click();
    await expect.poll(async () => (await harness.rpc<{ status: string }[]>('ListLiveBackgroundTasks', tree.lead))
      .filter((item) => item.status === 'running').length, { timeout: 30_000 }).toBe(0);
    for (const token of [started.childToken, started.grandToken, started.sendToken]) {
      expect(ledgerRow(harness, token)!.state, token).toMatch(/running|accepted/);
    }
    await expect(agentsBody(page).getByTestId('agent-tray-row')).toHaveCount(3);

    // The thread's own Stop ends its own turn and leaves what it started.
    const leadInterrupted = mockInterrupt(harness, tree.leadPath);
    await page.getByRole('button', { name: 'Interrupt current turn', exact: true }).click();
    await leadInterrupted;
    await expect(page.getByRole('button', { name: 'Interrupt current turn', exact: true })).toHaveCount(0);
    for (const token of [started.childToken, started.grandToken, started.sendToken]) {
      expect(ledgerRow(harness, token)!.state, token).toMatch(/running|accepted/);
    }
    await expect(agentRow(page, started.childToken).getByTestId('agent-tray-row-state')).toHaveText('running');

    // Stop All stops every row with the cascade, in one toast.
    const childInterrupted = mockInterrupt(harness, tree.childPath);
    const grandInterrupted = mockInterrupt(harness, tree.grandPath);
    await agentsBody(page).getByTestId('activity-rail-agents-stop-all').click();
    await expect(page.getByTestId('toast-message').filter({ hasText: 'Stopped 2 agents' }))
      .toHaveText('Stopped 2 agents (2 turns, 1 background task and 1 agent of its own).', { timeout: 30_000 });
    await childInterrupted;
    await grandInterrupted;
    for (const token of [started.childToken, started.grandToken, started.sendToken]) {
      const row = ledgerRow(harness, token)!;
      expect(row.state, token).toBe('cancelled');
      expect(row.answer, token).toContain(USER_STOP);
      // The lead's own rows tell it; the child is not woken for its spawn.
      expect(row.notify, token).toBe(token === started.grandToken ? 0 : 1);
    }
    await expect(agentsBody(page).getByTestId('agent-tray-row')).toHaveCount(0, { timeout: 30_000 });
  });

  test(`${provider}: an answer held in the caller's queue is an incoming row there, and its Stop withdraws it`, async ({ harness, page }) => {
    test.setTimeout(180_000);
    const seed = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [
        { name: `incoming-${provider}-lead`, repo: {}, threads: [{ title: LEAD, provider }] },
        { name: `incoming-${provider}-peer`, repo: {}, threads: [{ title: PEER, provider }] },
      ],
    });
    const [leadProject, peerProject] = seed.projects;
    const lead = leadProject.threadIds[0];
    const peer = peerProject.threadIds[0];
    await setScenario(harness, leadProject.path, threadToolsScenario({
      name: `incoming-${provider}-lead`, provider, echoUserMessage: true,
      turns: [{ steps: [{ call: { tool: 'thread_send', args: { thread_id: peer, message: 'Check the changelog.', notify: true } } }], text: 'Asked the peer.' }],
    }));
    await setScenario(harness, peerProject.path, threadToolsScenario({
      name: `incoming-${provider}-peer`, provider, echoUserMessage: true,
      turns: [{ steps: [{ gate: 'peer-hold' }], text: 'The changelog is fine.' }],
    }));
    await harness.send(lead, 'ask the peer');
    const send = await awaitToolAnswer<{ token: string }>(harness, { tool: 'thread_send', cwd: leadProject.path, timeoutMs: 60_000 });
    expect(send.isError, send.text).toBe(false);
    const token = send.value!.token;
    await awaitTurnCompleted(harness, lead);
    const peerHold = await awaitGate(harness, 'peer-hold', peerProject.path);

    // A live session takes a queued message at once; the caller's session
    // has ended and cannot start again, so the answer waits in its queue.
    await harness.stopSession(lead);
    const away = `${leadProject.path}.away`;
    if (provider === 'codex') {
      await setScenario(harness, leadProject.path, {
        ...threadToolsScenario({ name: `incoming-${provider}-refused`, provider, turns: [{ text: 'unreached' }] }),
        codex: { responses: {
          initialize: '{"jsonrpc":"2.0","id":${REQUEST_ID},"error":{"code":-32603,"message":"mock: the app-server refused to start"}}',
        } },
      });
    } else {
      await rename(leadProject.path, away);
    }
    try {
      await advanceGate(harness, peerHold.mockId, 'peer-hold');
      await expect.poll(() => heldSendIds(harness, lead), { timeout: 30_000 }).toEqual([`thread-wake:${token}`]);

      await harness.open(page);
      await openAgents(page, LEAD);
      const incoming = agentsBody(page).getByTestId('agent-incoming-row');
      await expect(incoming).toHaveCount(1);
      await expect(incoming).toHaveAttribute('data-kind', 'reply');
      await expect(incoming.getByTestId('agent-incoming-row-sender')).toHaveText(`from ${PEER}`);
      await capture(page, `agents-${provider}-incoming.png`, agentsBody(page));

      await incoming.getByTestId('agent-incoming-row-stop').click();
      await expect(page.getByTestId('toast').filter({ hasText: "Withdrew the incoming reply before this thread's agent read it." })).toBeVisible({ timeout: 30_000 });
      expect(heldSendIds(harness, lead)).toEqual([]);
      // The answer stays owed, for thread_status to read, and its wake is disarmed.
      const row = ledgerRow(harness, token)!;
      expect(row.state).toMatch(/finished|replied/);
      expect(row.notify).toBe(0);
      await expect(incoming).toHaveCount(0);
    } finally {
      if (provider === 'claude') await rename(away, leadProject.path).catch(() => undefined);
    }
  });
}

for (const provider of ['claude', 'codex'] as const satisfies readonly ProviderName[]) {
  test(`${provider}: a thread sent to twice is one row, which the second send takes over when the first settles`, async ({ harness, page }) => {
    test.setTimeout(180_000);
    const { lead, peerPath, peerMock, first, second } = await seedPeerSentTwice(harness, provider, `twice-${provider}`);
    await harness.open(page);
    await openAgents(page, LEAD);
    const rows = agentsBody(page).getByTestId('agent-tray-row');
    const running = agentsBody(page).getByTestId('activity-rail-agents-running-label');
    await expect(rows).toHaveCount(1);
    await expect(rows).toHaveAttribute('data-token', first);
    await expect(rows.getByTestId('agent-tray-row-title')).toHaveText(PEER);
    await expect(rows.getByTestId('agent-tray-row-state')).toHaveText('running');
    await expect(rows.getByTestId('agent-tray-row-stop')).toHaveCount(1);
    await expect(running).toHaveText('1 running');
    await expect(page.getByTestId('activity-rail-agents-count').filter({ visible: true })).toHaveText('1');
    await capture(page, `agents-${provider}-sent-twice.png`, agentsBody(page));

    // The peer answers the first send and works on: the row that shows is
    // the second send's from then on.
    await advanceGate(harness, peerMock, 'peer-hold');
    await expect(openAgentRow(page, second).getByTestId('agent-tray-row-state')).toHaveText('running', { timeout: 30_000 });
    await expect(running).toHaveText('1 running');
    await expect(openAgentRow(page, first)).toHaveCount(0, { timeout: 30_000 });
    await expect(rows).toHaveCount(1);
    await expect(agentsBody(page).getByTestId('activity-rail-agents-past-count')).toHaveText('1');
    expect(ledgerRow(harness, first)).toMatchObject({ state: 'replied', answer: 'The changelog is fine.' });
    expect(ledgerRow(harness, second)!.state).toMatch(/running|accepted/);

    await awaitGate(harness, 'peer-more', peerPath);
    await advanceGate(harness, peerMock, 'peer-more');
    await expect.poll(() => pastTotal(harness, lead), { timeout: 30_000 }).toBe(2);
    await expect(agentsBody(page).getByTestId('activity-rail-agents-past-count')).toHaveText('2', { timeout: 30_000 });
    await openPast(page);
    await expect(pastRow(page, first)).toHaveCount(1);
    await expect(pastRow(page, second)).toHaveCount(1);
  });

  for (const all of [false, true]) {
    test(`${provider}: ${all ? 'Stop All' : 'a Stop'} of a thread sent to twice cancels both sends and cuts its one turn`, async ({ harness, page }) => {
      test.setTimeout(180_000);
      const { peerPath, first, second } = await seedPeerSentTwice(harness, provider, `twice-stop-${all}-${provider}`);
      await harness.open(page);
      await openAgents(page, LEAD);
      const rows = agentsBody(page).getByTestId('agent-tray-row');
      await expect(rows).toHaveCount(1);
      const interrupted = mockInterrupt(harness, peerPath);
      if (all) await agentsBody(page).getByTestId('activity-rail-agents-stop-all').click();
      else await rows.getByTestId('agent-tray-row-stop').click();
      await expect(page.getByTestId('toast-message').filter({ hasText: 'Stopped' }))
        .toHaveText(all ? 'Stopped 1 agent (1 turn).' : `Stopped ${PEER}: its turn.`, { timeout: 30_000 });
      await interrupted;
      for (const token of [first, second]) {
        const row = ledgerRow(harness, token)!;
        expect(row.state, token).toBe('cancelled');
        expect(row.answer, token).toContain(USER_STOP);
        expect(row.notify, token).toBe(1);
      }
      await expect(rows).toHaveCount(0, { timeout: 30_000 });
      await expect(agentsBody(page).getByTestId('activity-rail-agents-past-count')).toHaveText('2');
    });
  }
}

// A run's rows are app state (app_thread_agent_rows*.go branch on no
// provider), so the rested worker's later runs are read on the Claude mock.
test("claude: a rested worker's later runs: the person's is a nudge row that wakes nothing, the spawner's send is one row", async ({ harness, page }) => {
  const provider = 'claude';
  test.setTimeout(240_000);
  const tag = `agents-runs-${provider}`;
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      { name: `${tag}-lead`, repo: {}, threads: [{ title: LEAD, provider }] },
      { name: `${tag}-worker`, repo: {}, threads: [] },
    ],
  });
  const [leadProject, workerProject] = seed.projects;
  const lead = leadProject.threadIds[0];
  // Each session runs its whole script: a session started again would
  // number its turns from the first.
  await setScenario(harness, leadProject.path, threadToolsScenario({
    name: `${tag}-lead`, provider, echoUserMessage: true,
    turns: [
      { steps: [
        { call: { tool: 'thread_spawn', args: { prompt: 'Review the change.', title: CHILD, project_id: workerProject.projectId, provider, notify: true } } },
        { capture: { var: 'WORKER', from: '${MCP_RESULT}', pattern: '"thread_id":\\s*"([^"]+)"' } },
      ], text: 'Started the review.' },
      { text: 'Noted.' },
      { steps: [{ call: { tool: 'thread_send', args: { thread_id: '${WORKER}', message: 'Also check the migration.', notify: true } } }], text: 'Asked again.' },
      { text: 'Noted.' },
    ],
    afterTurns: 'repeatLast',
  }));
  await setScenario(harness, workerProject.path, threadToolsScenario({
    name: `${tag}-worker`, provider, echoUserMessage: true,
    turns: [
      { steps: [{ gate: 'review-hold' }], text: 'The change looks right.' },
      { steps: [{ gate: 'person-hold' }], text: 'Done for you.' },
      { steps: [{ gate: 'send-hold' }], text: 'The migration is fine.' },
    ],
  }));
  await harness.send(lead, 'get the change reviewed');
  const spawned = await awaitToolAnswer<{ token: string; thread_id: string }>(harness, { tool: 'thread_spawn', cwd: leadProject.path, timeoutMs: 60_000 });
  expect(spawned.isError, spawned.text).toBe(false);
  const spawn = spawned.value!.token;
  const worker = spawned.value!.thread_id;
  await awaitTurnCompleted(harness, lead);
  const review = await awaitGate(harness, 'review-hold', workerProject.path);
  // The worker answers and rests; its answer wakes the lead for one turn.
  const woken = awaitTurnCompleted(harness, lead);
  await advanceGate(harness, review.mockId, 'review-hold');
  await woken;
  await expect.poll(() => pastTotal(harness, lead), { timeout: 30_000 }).toBe(1);

  await harness.open(page);
  await openAgents(page, LEAD);
  const past = agentsBody(page).getByTestId('activity-rail-agents-past-count');
  const open = agentsBody(page).locator('[data-testid="agent-tray-row"]:not([data-past])');
  const toggleCount = page.getByTestId('activity-rail-agents-count').filter({ visible: true });
  await expect(past).toHaveText('1');
  await expect(open).toHaveCount(0, { timeout: 30_000 });

  // The person continues the worker from its own pane. With no sidebar
  // row the worker is the lead's sub-agent still, so that run is a nudge:
  // one row of the lead's, counted, its own run's figures, holding the
  // lead, and delivering the lead nothing when it ends.
  await harness.send(worker, 'also tidy the imports');
  const person = await awaitGate(harness, 'person-hold', workerProject.path);
  const nudgeRow = agentsBody(page).locator('[data-testid="agent-tray-row"][data-kind="nudge"]:not([data-past])');
  await expect(nudgeRow).toHaveCount(1, { timeout: 30_000 });
  await expect(nudgeRow.getByTestId('agent-tray-row-state')).toHaveText('running');
  await expect(open).toHaveCount(1);
  await expect(toggleCount).toHaveText('1');
  await expect(past).toHaveText('1');
  await expect.poll(async () => (await harness.rpc<{ open: number }>('GetThreadWorkerSummary', lead)).open, { timeout: 10_000 }).toBe(1);
  const nudge = await nudgeRow.getAttribute('data-token');
  expect(nudge).toBeTruthy();
  expect(nudge).not.toBe(spawn);
  await capture(page, `agents-${provider}-nudge-run.png`, agentsBody(page));
  const leadItems = (await harness.items<unknown>(lead, false)).length;
  const personDone = awaitTurnCompleted(harness, worker);
  await advanceGate(harness, person.mockId, 'person-hold');
  await personDone;
  await expect(past).toHaveText('2', { timeout: 30_000 });
  await expect(open).toHaveCount(0, { timeout: 30_000 });
  expect(heldSendIds(harness, lead)).toEqual([]);
  expect((await harness.items<unknown>(lead, false)).length).toBe(leadItems);

  // The lead sends the worker a follow-up: one row, the send's, counted once.
  await harness.send(lead, 'check the migration too');
  const sent = await awaitToolAnswer<{ token: string }>(harness, { tool: 'thread_send', cwd: leadProject.path, timeoutMs: 60_000 });
  expect(sent.isError, sent.text).toBe(false);
  const sendToken = sent.value!.token;
  const hold = await awaitGate(harness, 'send-hold', workerProject.path);
  const sendRow = openAgentRow(page, sendToken);
  await expect(sendRow).toHaveAttribute('data-kind', 'send', { timeout: 30_000 });
  await expect(sendRow.getByTestId('agent-tray-row-state')).toHaveText('running');
  await expect(open).toHaveCount(1);
  await expect(toggleCount).toHaveText('1');
  await expect(sendRow.getByTestId('agent-tray-row-show-in-sidebar')).toHaveCount(1);
  await expect(past).toHaveText('2');
  await expect(openAgentRow(page, spawn)).toHaveCount(0);
  await openPast(page);
  await expect(pastRow(page, spawn)).toHaveCount(1);
  await expect(pastRow(page, nudge!)).toHaveCount(1);
  await capture(page, `agents-${provider}-send-run.png`, agentsBody(page));

  // The worker answers and rests: the send's row joins Past beside the
  // spawn's and the nudge's.
  await advanceGate(harness, hold.mockId, 'send-hold');
  await expect(past).toHaveText('3', { timeout: 30_000 });
  await expect(open).toHaveCount(0, { timeout: 30_000 });
  await expect(pastRow(page, sendToken)).toHaveCount(1);
});
