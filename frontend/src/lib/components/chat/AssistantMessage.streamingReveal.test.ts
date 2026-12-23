import { render } from '@testing-library/svelte';
import { afterEach, describe, expect, it } from 'vitest';
import { tick } from 'svelte';
import { FakeSmoothingClock } from '../../../test/helpers/smoothingClock';
import { __setSmoothingClockForTest } from '../../stores/thread.svelte';
import { getSettings } from '../../stores/settings.svelte';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';
import { setHarnessSessionFromBootstrap } from '../../transport/harnessMode';
import {
  buildPane,
  installThreadSwitchMocks,
  makeItem,
  makeThread,
} from '../../../test/helpers/chat';
import TimelineLeaf from './TimelineLeaf.svelte';

afterEach(() => {
  __setSmoothingClockForTest(undefined);
  setPageGrantsFromBootstrap(false);
  getSettings().streamingEnabled = true;
});

// Position-distinguishable filler. Identical repeats made a divergence
// report unreadable: with every word the same you cannot tell WHICH
// repeat differed, only that something in 14KB did. Word width is
// unchanged in kind, so the boundary geometry these tests measure is
// the same shape.
const filler = (words: number): string =>
  Array.from({ length: words }, (_, word) => `ordinary streamed words${word} `).join('');

async function streamingAnswer() {
  const clock = new FakeSmoothingClock();
  __setSmoothingClockForTest(clock);
  const thread = makeThread({ id: 'streaming-thread' });
  const item = makeItem({
    id: 'streaming-answer',
    threadId: thread.id,
    kind: 'assistant_text',
    role: 'assistant',
    status: 'streaming',
    summary: '',
    updatedAt: 1,
  });
  const pane = await buildPane(thread, [item], 'streaming-pane');

  function mount() {
    return render(TimelineLeaf, { props: { pane, item } });
  }

  async function drain() {
    for (let frame = 0; clock.pendingCount() > 0 && frame < 1_000; frame++) {
      clock.tickFrame(100);
      await tick();
    }
    expect(clock.pendingCount()).toBe(0);
  }

  async function appendAndDrain(delta: string, updatedAt: number) {
    pane.applyItemDelta({ threadId: thread.id, itemId: item.id, kind: 'assistant_text', delta, updatedAt });
    await drain();
  }

  return { thread, item, pane, clock, mount, appendAndDrain, drain };
}

describe('assistant streaming reveal integration', () => {
  it('does not expose Markdown source state in an ordinary session', async () => {
    const item = makeItem({
      id: 'ordinary-answer',
      threadId: 'ordinary-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'completed',
      summary: 'ordinary answer',
    });
    const pane = await buildPane(
      makeThread({ id: item.threadId }),
      [item],
      'ordinary-pane',
    );
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();
    const body = view.getByTestId('assistant-message-body') as HTMLElement & {
      __aoMarkdownDiagnostics?: unknown;
    };
    expect(body.__aoMarkdownDiagnostics).toBeUndefined();
  });

  it('exposes source-owning Markdown diagnostics only in a harness session', async () => {
    setHarnessSessionFromBootstrap(true);
    const { item, mount, appendAndDrain } = await streamingAnswer();
    const view = mount();
    await tick();

    // A tick accrues at most one paint period of budget (`MAX_REVEAL_TICK_DT_MS`),
    // which at the base rate lands the first word; every reveal after that
    // first parse paints directly, so the parser source stays at it.
    await appendAndDrain('first words ', 2);
    await appendAndDrain('paint directly ', 3);

    const body = view.getByTestId('assistant-message-body') as HTMLElement & {
      __aoMarkdownDiagnostics?: {
        itemId: string;
        canonicalSource: string;
        parserSource: string;
        renderedSource: string;
        streaming: boolean;
      };
    };
    const diagnostics = body.__aoMarkdownDiagnostics;
    expect(diagnostics).toBeDefined();
    expect(diagnostics?.itemId).toBe(item.id);
    expect(diagnostics?.canonicalSource).toBe('first words paint directly ');
    expect(diagnostics?.parserSource).toBe('first ');
    expect(diagnostics?.renderedSource).toBe('first ');
    expect(diagnostics?.streaming).toBe(true);
    expect(Object.keys(body)).not.toContain('__aoMarkdownDiagnostics');
    const streamdown = body.querySelector<HTMLElement & {
      __aoStreamdownDiagnostics?: {
        readonly content: string;
        readonly lastPath: string;
        readonly incrementalLexMetrics: {
          readonly calls: number;
          readonly byPath: Record<string, { readonly calls: number }>;
        };
      };
    }>('.md-volatile');
    expect(streamdown?.__aoStreamdownDiagnostics?.content).toBe('first ');
    expect(streamdown?.__aoStreamdownDiagnostics?.lastPath).not.toBe('none');
    expect(streamdown?.__aoStreamdownDiagnostics?.incrementalLexMetrics.calls)
      .toBeGreaterThan(0);
    expect(streamdown?.__aoStreamdownDiagnostics?.incrementalLexMetrics.byPath.full.calls)
      .toBeGreaterThan(0);
    expect(Object.keys(streamdown ?? {})).not.toContain('__aoStreamdownDiagnostics');
  });

  async function catchUpAnswer() {
    const item = makeItem({
      id: 'catch-up-answer',
      threadId: 'catch-up-thread',
      updatedAt: 1,
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
    });
    const pane = await buildPane(makeThread({ id: item.threadId }), [item], 'catch-up');
    const mount = () => render(TimelineLeaf, { props: { pane, item } });

    function append(delta: string, updatedAt: number) {
      pane.applyItemDelta({
        threadId: item.threadId,
        itemId: item.id,
        kind: 'assistant_text',
        delta,
        updatedAt,
      });
      pane.snapSmoothersToReceived();
    }
    return { mount, append };
  }

  it('keeps both paragraphs when two hidden-page reveals precede one render', async () => {
    const { mount, append } = await catchUpAnswer();
    const view = mount();
    await tick();
    append('First Beat ', 2);
    await tick();
    // Both leaves end in "Beat". Appending "eleven" to the old leaf
    // would lose it when the renderer installs the second paragraph.
    append('one.\n\nBeat ', 3);
    append('eleven ', 4);
    await tick();

    expect(Array.from(view.container.querySelectorAll('p'), p => p.textContent?.trim()))
      .toEqual(['First Beat one.', 'Beat eleven']);
  });

  it('keeps the next word in every view when link permissions change before the render', async () => {
    setPageGrantsFromBootstrap(false);
    const { mount, append } = await catchUpAnswer();
    const first = mount();
    const second = mount();
    await tick();
    append('First words ', 2);
    await tick();

    setPageGrantsFromBootstrap(true);
    append('onwards ', 3);
    await tick();
    const fresh = mount();
    await tick();
    for (const view of [first, second, fresh]) {
      expect(view.container.querySelector('p')?.textContent?.trim()).toBe('First words onwards');
    }
  });

  it('restores a remounted representation while another view keeps streaming', async () => {
    const { mount, appendAndDrain } = await streamingAnswer();
    const keeper = mount();
    const firstMount = mount();
    await tick();

    await appendAndDrain('first words ', 2);
    await appendAndDrain('paint directly ', 3);
    expect(firstMount.container.textContent).toContain('first words paint directly');

    firstMount.unmount();
    await tick();
    const remounted = mount();
    await tick();
    expect(remounted.container.textContent).toContain('first words paint directly');

    await appendAndDrain('after remount ', 4);
    expect(keeper.container.textContent).toContain(
      'first words paint directly after remount',
    );
    expect(remounted.container.textContent).toContain(
      'first words paint directly after remount',
    );
  });

  it('re-registers a mounted representation after a same-thread reload', async () => {
    const { thread, pane, item, mount, appendAndDrain } = await streamingAnswer();
    const view = mount();
    await tick();

    await appendAndDrain('before reload ', 2);
    await appendAndDrain('paints directly ', 3);
    const reloadedItem = pane.getItemById(item.id);
    if (!reloadedItem) throw new Error('streaming item disappeared before reload');
    installThreadSwitchMocks(thread, [reloadedItem]);
    await pane.switchThread(thread);
    await tick();

    await appendAndDrain('after reload ', 4);
    await appendAndDrain('still direct ', 5);

    expect(view.container.textContent).toContain(
      'before reload paints directly after reload still direct',
    );
    expect(
      view.container.querySelector('[data-streamdown-direct-append-safe]')?.childNodes.length,
    ).toBeGreaterThan(1);
  });

  it('keeps the full direct suffix visible when a terminal patch settles mid-drain', async () => {
    const { pane, item, mount, appendAndDrain, drain } = await streamingAnswer();
    const view = mount();
    await tick();
    await appendAndDrain('first words ', 2);

    pane.applyItemDelta({
      threadId: item.threadId,
      itemId: item.id,
      kind: 'assistant_text',
      delta: 'paint directly ',
      updatedAt: 3,
    });
    pane.applyItemPatch({
      threadId: item.threadId,
      itemId: item.id,
      kind: 'assistant_text',
      patch: { rev: 0, status: 'completed', updatedAt: 4 },
    });
    await drain();

    expect(pane.getItemById(item.id)?.summary).toBe(
      'first words paint directly ',
    );
    expect(view.container.textContent).toContain('first words paint directly');
    for (const host of view.container.querySelectorAll(
      '[data-streamdown-direct-append-safe]',
    )) {
      expect(host.childNodes).toHaveLength(1);
    }
  });

  it('restores the full canonical tail after live updates are hidden and shown', async () => {
    const { mount, appendAndDrain } = await streamingAnswer();
    const view = mount();
    await tick();

    await appendAndDrain('first words ', 2);
    await appendAndDrain('paint directly ', 3);
    expect(view.container.textContent).toContain('first words paint directly');

    getSettings().streamingEnabled = false;
    await tick();
    getSettings().streamingEnabled = true;
    await tick();

    expect(view.container.textContent).toContain('first words paint directly');
  });

  // With live updates off a message's last block waits for the message to end.
  // A posts turn's message goes on in a later row, so an earlier row is whole
  // before that and shows whole, never after the row that follows it.
  it.each([
    { name: 'a posts turn', posts: 2, first: true, second: true },
    { name: 'an ordinary turn', posts: 0, first: false, second: false },
  ])('with live updates off, $name: a one-line row before a later row', async ({ posts, first, second }) => {
    getSettings().streamingEnabled = false;
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const thread = makeThread({ id: 'live-updates-off' });
    const rows = ['one', 'two'].map((id, itemIndex) => makeItem({
      id, threadId: thread.id, kind: 'assistant_text', role: 'assistant', status: 'streaming',
      turnIndex: 0, itemIndex, posts, summary: '', updatedAt: 1,
    }));
    const pane = await buildPane(thread, [rows[0]], 'live-updates-off-pane');
    const view = render(TimelineLeaf, { props: { pane, item: rows[0] } });
    const say = async (itemId: string, delta: string) => {
      pane.applyItemDelta({ threadId: thread.id, itemId, kind: 'assistant_text', delta, updatedAt: 2 });
      clock.advanceFrames(10);
      await tick();
    };
    const secondIsShown = () => pane.revealBoundary === null || pane.revealBoundary.itemIndex >= 1;

    await say('one', 'The first post.');
    expect(view.container.textContent).not.toContain('The first post.');
    expect(secondIsShown()).toBe(false);

    pane.upsertItem(rows[1]);
    await say('two', 'A committed paragraph.\n\nThe next');
    expect(view.container.textContent?.includes('The first post.')).toBe(first);
    expect(view.queryByTestId('assistant-message-meta') !== null).toBe(first);
    expect(secondIsShown()).toBe(second);

    const later = render(TimelineLeaf, { props: { pane, item: pane.getItemById('two')! } });
    await tick();
    expect(later.container.textContent).not.toContain('The next');
  });

  // A pane that loads while the message streams opens no streams for its rows.
  it.each([
    { name: 'a posts turn', posts: 2, first: true },
    { name: 'an ordinary turn', posts: 0, first: false },
  ])('with live updates off, $name: a one-line row loaded before a later row', async ({ posts, first }) => {
    getSettings().streamingEnabled = false;
    const thread = makeThread({ id: 'live-updates-off-loaded' });
    const rows = ['The first post.', 'A committed paragraph.\n\nThe next'].map((summary, itemIndex) => makeItem({
      id: `loaded-${itemIndex}`, threadId: thread.id, kind: 'assistant_text', role: 'assistant', status: 'streaming',
      turnIndex: 0, itemIndex, posts, summary, updatedAt: 1,
    }));
    const pane = await buildPane(thread, rows, 'live-updates-off-loaded-pane');
    const [one, two] = rows.map((item) => render(TimelineLeaf, { props: { pane, item } }).container);
    await tick();
    expect(one.textContent?.includes('The first post.')).toBe(first);
    expect(two.textContent).toContain('A committed paragraph.');
    expect(two.textContent).not.toContain('The next');
  });

  it('renders the full canonical tail before view-only linkification changes', async () => {
    setPageGrantsFromBootstrap(false);
    const { mount, appendAndDrain } = await streamingAnswer();
    const view = mount();
    await tick();

    await appendAndDrain('first words ', 2);
    await appendAndDrain('paint directly ', 3);
    const directHost = view.container.querySelector(
      '[data-streamdown-direct-append-safe]',
    );
    expect(directHost?.childNodes.length).toBeGreaterThan(1);

    setPageGrantsFromBootstrap(true);
    await tick();

    expect(view.container.textContent).toContain('first words paint directly');
    const authoritativeHost = view.container.querySelector(
      '[data-streamdown-direct-append-safe]',
    );
    // The host presents the whole canonical tail exactly once. How many
    // bounded Text nodes carry it is the literal owner's business — the render
    // context change relinquishes the RUN, and an authoritative update that
    // merely extends what the reveal already painted appends to those nodes
    // rather than collapsing the leaf. Asserting a node count
    // here is what a delete-then-rebuild reset used to guarantee, and that
    // rebuild is the rollback the single owner exists to remove.
    expect(authoritativeHost?.textContent).toBe('first words paint directly');
  });

  it('keeps the volatile markdown tree bounded across direct literal runs', async () => {
    const { pane, item, clock, mount } = await streamingAnswer();
    const view = mount();
    await tick();

    const paragraphs = Array.from({ length: 24 }, (_, paragraph) =>
      `Paragraph ${paragraph} ${filler(24)}ends.`,
    );
    const source = paragraphs.join('\n\n');
    pane.applyItemDelta({
      threadId: item.threadId,
      itemId: item.id,
      kind: 'assistant_text',
      delta: source,
      updatedAt: 2,
    });

    let maxVolatileCharacters = 0;
    for (let frame = 0; clock.pendingCount() > 0 && frame < 10_000; frame++) {
      clock.tickFrame(100);
      await tick();
      maxVolatileCharacters = Math.max(
        maxVolatileCharacters,
        view.container.querySelector('.md-volatile')?.textContent?.length ?? 0,
      );
    }

    expect(clock.pendingCount()).toBe(0);
    expect(pane.getItemById(item.id)?.summary).toEqualWithFirstDivergence(source);
    const body = view.getByTestId('assistant-message-body');
    const committed = body.querySelector('.md-committed');
    const volatile = body.querySelector('.md-volatile');
    expect(committed?.textContent).toContain(paragraphs.at(-2));
    expect(volatile?.textContent).toBe(paragraphs.at(-1));
    expect(maxVolatileCharacters).toBeLessThan(paragraphs[0].length * 2);
    expect(
      Array.from(body.querySelectorAll('p'), (paragraph) => paragraph.textContent),
    ).toEqualWithFirstDivergence(paragraphs);
  });

  it('advances markdown boundaries in every pane when reveal frames are shared', async () => {
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const paragraphs = Array.from({ length: 8 }, (_, paragraph) =>
      `Paragraph ${paragraph} ${filler(24)}ends.`,
    );
    const source = paragraphs.join('\n\n');
    const chunks = source.match(/\S+\s*|\s+/g) ?? [];
    const panes: Array<{
      item: ReturnType<typeof makeItem>;
      pane: Awaited<ReturnType<typeof buildPane>>;
      view: { container: HTMLElement };
    }> = [];
    for (let index = 0; index < 4; index++) {
      const threadId = `shared-frame-thread-${index}`;
      const item = makeItem({
        id: 'text:1:0',
        threadId,
        kind: 'assistant_text',
        role: 'assistant',
        status: 'streaming',
        summary: '',
        updatedAt: 1,
      });
      const pane = await buildPane(
        makeThread({ id: threadId }),
        [item],
        `shared-frame-pane-${index}`,
      );
      const view = render(TimelineLeaf, { props: { pane, item } });
      panes.push({ item, pane, view });
    }
    await tick();

    const maxVolatileCharacters = [0, 0, 0, 0];
    let chunkIndex = 0;
    let elapsed = 0;
    for (let frame = 0; chunkIndex < chunks.length || clock.pendingCount() > 0; frame++) {
      if (frame >= 10_000) throw new Error('shared-frame reveal did not drain');
      elapsed += 16;
      while (chunkIndex < chunks.length && chunkIndex * 45 <= elapsed) {
        const delta = chunks[chunkIndex];
        for (const { item, pane } of panes) {
          pane.applyItemDelta({
            threadId: item.threadId,
            itemId: item.id,
            kind: 'assistant_text',
            delta,
            updatedAt: chunkIndex + 2,
          });
        }
        chunkIndex++;
      }
      clock.tickFrame(16);
      await tick();
      for (let index = 0; index < panes.length; index++) {
        maxVolatileCharacters[index] = Math.max(
          maxVolatileCharacters[index],
          panes[index].view.container.querySelector('.md-volatile')?.textContent?.length ?? 0,
        );
      }
    }

    for (let index = 0; index < panes.length; index++) {
      const { item, pane, view } = panes[index];
      expect(pane.getItemById(item.id)?.summary).toBe(source);
      const body = view.container.querySelector('[data-testid="assistant-message-body"]');
      if (!body) throw new Error(`pane ${index} assistant body did not mount`);
      expect(
        Array.from(body.querySelectorAll('p'), (paragraph) => paragraph.textContent),
      ).toEqual(paragraphs);
      expect(body.querySelector('.md-volatile')?.textContent).toBe(paragraphs.at(-1));
      expect(maxVolatileCharacters[index]).toBeLessThan(paragraphs[0].length * 2);
    }
  });

});
