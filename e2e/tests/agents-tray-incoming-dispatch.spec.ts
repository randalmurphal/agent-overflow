// An agent's message the app sends at once never shows in the Agents
// segment (docs/specs/standing-agents.md, "Agents segment"): its queue
// snapshot marks it dispatching, so it is not an incoming row.
//
// Coverage, on the Claude mock with the Agents segment expanded: a spawned
// worker's thread_reply reaching its spawner while the spawner's turn runs,
// and while the spawner is idle with its session live. The page's socket
// holds the reply's `provider:queue_flushed` frame and every frame after it,
// so the snapshot that lists the message is painted with nothing to take it
// back. Across those frames no incoming row mounts, and the Agents count, the
// composer's height, the Agents toggle's place and a transcript row's place
// do not move. The idle spawner's working chip, once it shows, stays until
// its turn ends. A message that waits (its session cannot start) is an
// incoming row with a Stop, in agents-tray.spec.ts.
import type { Page, WebSocketRoute } from '@playwright/test';
import { test, expect, type SeedResult } from './fixtures.js';
import { openAgents } from './agents-tray-helpers.js';
import { advanceGate, awaitGate, awaitTurnCompleted, FOOTER_TOKEN_PATTERN, setScenario, threadToolsScenario } from './thread-tools-helpers.js';

interface WireEvent {
  channel: string;
  data?: { threadId?: string; items?: Array<{ id?: string; queueItemId?: string; agentMessage?: boolean; dispatching?: boolean }> | null };
}

interface Sample {
  incoming: number;
  count: string | null;
  composer: number;
  toggleX: number;
  toggleRight: number;
  rowY: number;
  working: boolean;
}

/**
 * Holds the page's socket at the first `provider:queue_flushed` frame that
 * names an agent's message on threadId: the events before it in its batch
 * go through, it and everything after it, RPC replies included, wait for
 * release(). Records each snapshot that lists an agent's message, and
 * whether it came after that message's queue_flushed.
 */
async function holdAgentFlush(page: Page, threadId: string) {
  let held: string[] | null = null;
  let released = false;
  let pageSocket: WebSocketRoute | null = null;
  const flushed = new Set<string>();
  const listed: Array<{ dispatching: boolean; afterFlush: boolean }> = [];
  let reached!: () => void;
  const atHold = new Promise<void>((resolve) => { reached = resolve; });
  const agentItems = (evt: WireEvent, channel: string) =>
    evt.channel === channel && evt.data?.threadId === threadId
      ? (evt.data.items ?? []).filter((item) => item.agentMessage)
      : [];
  await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
    pageSocket = socket;
    const server = socket.connectToServer();
    socket.onMessage((message) => server.send(message));
    server.onMessage((message) => {
      const text = typeof message === 'string' ? message : message.toString('utf8');
      const frame = JSON.parse(text) as { type?: string; events?: WireEvent[] } & WireEvent;
      const events = frame.type === 'batch' ? frame.events ?? [] : frame.type === 'event' ? [frame] : [];
      let at = -1;
      events.forEach((evt, index) => {
        for (const item of agentItems(evt, 'provider:queue_state_changed')) {
          listed.push({ dispatching: item.dispatching === true, afterFlush: flushed.has(item.id ?? '') });
        }
        const names = agentItems(evt, 'provider:queue_flushed');
        for (const item of names) flushed.add(item.queueItemId ?? '');
        if (names.length > 0 && at < 0) at = index;
      });
      if (held) {
        held.push(text);
        return;
      }
      if (released || at < 0) {
        socket.send(message);
        return;
      }
      if (frame.type === 'batch' && at > 0) socket.send(JSON.stringify({ ...frame, events: events.slice(0, at) }));
      held = [frame.type === 'batch' ? JSON.stringify({ ...frame, events: events.slice(at) }) : text];
      reached();
    });
  });
  return {
    atHold,
    listed,
    release() {
      const out = held ?? [];
      held = null;
      released = true;
      for (const text of out) pageSocket!.send(text);
    },
  };
}

type Samples = { samples: Sample[]; marks: Record<string, number> };

/** Samples the composer every animation frame until the returned stop. */
async function sampleFrames(page: Page): Promise<{ mark(name: string): Promise<void>; stop(): Promise<Samples> }> {
  await page.evaluate(() => {
    const scroll = document.querySelector<HTMLElement>('[data-testid="message-timeline-scroll"]')!;
    const top = scroll.getBoundingClientRect().top;
    const anchor = [...scroll.querySelectorAll<HTMLElement>('[data-item-id]')]
      .find((row) => row.getBoundingClientRect().top > top + 40)!;
    const samples: Sample[] = [];
    const marks: Record<string, number> = {};
    let raf = 0;
    const box = (testid: string) => document.querySelector<HTMLElement>(`[data-testid="${testid}"]`)?.getBoundingClientRect();
    const tick = () => {
      const toggle = box('activity-rail-agents-toggle');
      samples.push({
        incoming: document.querySelectorAll('[data-testid="agent-incoming-row"]').length,
        count: document.querySelector('[data-testid="activity-rail-agents-count"]')?.textContent ?? null,
        composer: box('composer-overlay')?.height ?? -1,
        toggleX: toggle?.x ?? -1,
        toggleRight: toggle?.right ?? -1,
        rowY: anchor.getBoundingClientRect().top,
        working: !!document.querySelector('[data-testid="activity-rail-working"]'),
      });
      raf = requestAnimationFrame(tick);
    };
    tick();
    Object.assign(window, {
      markSamples: (name: string) => { marks[name] = samples.length - 1; },
      stopSamples: () => { cancelAnimationFrame(raf); return { samples, marks }; },
    });
  });
  type Hooks = { markSamples(name: string): void; stopSamples(): Samples };
  return {
    mark: (name) => page.evaluate((n) => (window as unknown as Hooks).markSamples(n), name),
    stop: () => page.evaluate(() => (window as unknown as Hooks).stopSamples()),
  };
}

const frames = (page: Page, n: number) =>
  page.evaluate(async (count) => {
    for (let i = 0; i < count; i++) await new Promise(requestAnimationFrame);
  }, n);

const history = Array.from({ length: 40 }, (_, i) => ({
  userText: `Historical question ${i}`,
  items: [{ kind: 'assistant_text', summary: `Response ${i} keeps the transcript taller than the pane.` }],
}));

for (const target of ['running', 'idle'] as const) {
  test(`a reply sent at once into ${target === 'idle' ? 'an idle' : 'a running'} spawner never shows as incoming`, async ({ harness, page }) => {
    test.setTimeout(120_000);
    const provider = 'claude';
    const { projects: [team, work] } = await harness.rpc<SeedResult>('HarnessSeed', {
      projects: [
        { name: `dispatch-${target}-team`, repo: {}, threads: [{ title: 'Lead', provider, turns: history }] },
        { name: `dispatch-${target}-work`, repo: {}, threads: [] },
      ],
    });
    const lead = team.threadIds[0];
    const spawn = { call: { tool: 'thread_spawn', args: { project_id: work.projectId, provider, notify: true, prompt: 'Check the build', title: 'Worker' } } };
    // Running: the spawner's turn stays open on `stay` and takes the reply
    // into it. Idle: that turn ends, and the reply opens the next, held on
    // `woken` so the working chip has a turn to stay up for.
    await setScenario(harness, team.path, threadToolsScenario({
      name: `dispatch-${target}-lead`, provider, holdQueuedInput: true,
      turns: target === 'running'
        ? [{ steps: [spawn, { gate: 'stay' }], text: 'Delegated.' }, { text: 'OK' }]
        : [{ steps: [spawn], text: 'Delegated.' }, { steps: [{ gate: 'woken' }], text: 'OK' }],
    }));
    await setScenario(harness, work.path, threadToolsScenario({
      name: `dispatch-${target}-worker`, provider,
      turns: [{ steps: [
        { capture: { var: 'TOKEN', from: '${USER_INPUT}', pattern: FOOTER_TOKEN_PATTERN } },
        { gate: 'reply' },
        { call: { tool: 'thread_reply', args: { token: '${TOKEN}', text: 'The build is green.' } } },
      ], text: 'Done' }],
    }));
    const gate = await holdAgentFlush(page, lead);
    await harness.send(lead, 'Check the build');
    if (target === 'running') await awaitGate(harness, 'stay', team.path);
    else await awaitTurnCompleted(harness, lead);
    const reply = await awaitGate(harness, 'reply', work.path);
    await harness.open(page);
    await openAgents(page, 'Lead');
    await frames(page, 30);

    const sampler = await sampleFrames(page);
    await frames(page, 4);
    await sampler.mark('before');
    await advanceGate(harness, reply.mockId, 'reply');
    await gate.atHold;
    // Painted with the snapshot that lists the message and nothing after it.
    await frames(page, 12);
    await sampler.mark('release');
    gate.release();
    if (target === 'idle') await awaitGate(harness, 'woken', team.path);
    await frames(page, 12);
    const { samples, marks } = await sampler.stop();

    const held = samples.slice(marks.before, marks.release + 1);
    expect(held.length).toBeGreaterThan(12);
    const base = held[0];
    expect(gate.listed.length, 'a snapshot listing the reply reached the page').toBeGreaterThan(0);
    expect(samples.filter((s) => s.incoming > 0), 'frames with an incoming row').toEqual([]);
    expect(held.map((s) => s.count), 'Agents count').toEqual(held.map(() => base.count));
    expect(held.map((s) => s.composer), 'composer height').toEqual(held.map(() => base.composer));
    expect(held.map((s) => s.rowY), 'transcript row y').toEqual(held.map(() => base.rowY));
    expect(held.map((s) => s.toggleX), 'Agents toggle x').toEqual(held.map(() => base.toggleX));
    if (target === 'running') {
      expect(held.every((s) => s.working), 'the running turn keeps its chip').toBe(true);
    } else {
      // The chip comes up for the turn the reply opens and stays through the
      // handoff. The right-aligned button shrinks when the worker moves
      // to Past and its count disappears. Its right edge stays fixed.
      const after = samples.slice(marks.before);
      const first = after.findIndex((s) => s.working);
      expect(first, 'the woken turn shows its chip').toBeGreaterThan(-1);
      expect(after.slice(first).every((s) => s.working), 'the chip stays up through the handoff').toBe(true);
      expect(after.map((s) => s.toggleRight)).toEqual(after.map(() => base.toggleRight));
    }
    expect(gate.listed, 'each snapshot marks the reply dispatching, none after its queue_flushed')
      .toEqual(gate.listed.map(() => ({ dispatching: true, afterFlush: false })));
  });
}
