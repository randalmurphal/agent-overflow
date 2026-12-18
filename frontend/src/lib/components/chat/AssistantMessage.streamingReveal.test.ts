import { render } from '@testing-library/svelte';
import { afterEach, describe, expect, it } from 'vitest';
import { tick } from 'svelte';
import type { SmoothingClock } from '../../markdown/smoothing/PerItemSmoother';
import {
  __setSmoothingClockForTest,
} from '../../stores/thread.svelte';
import { getSettings } from '../../stores/settings.svelte';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';
import {
  setHarnessSessionFromBootstrap,
} from '../../transport/harnessMode';
import {
  buildPane,
  installThreadSwitchMocks,
  makeItem,
  makeThread,
} from '../../../test/helpers/chat';
import TimelineLeaf from './TimelineLeaf.svelte';

class FakeSmoothingClock implements SmoothingClock {
  private current = 0;
  private nextHandle = 1;
  private pending = new Map<number, () => void>();

  now(): number {
    return this.current;
  }

  schedule(callback: () => void): number {
    const handle = this.nextHandle++;
    this.pending.set(handle, callback);
    return handle;
  }

  cancel(handle: number): void {
    this.pending.delete(handle);
  }

  tickFrame(milliseconds: number): void {
    this.current += milliseconds;
    const callbacks = [...this.pending.values()];
    this.pending.clear();
    for (const callback of callbacks) callback();
  }

  hasPendingFrame(): boolean {
    return this.pending.size > 0;
  }
}

afterEach(() => {
  __setSmoothingClockForTest(undefined);
  setPageGrantsFromBootstrap(false);
});

// Position-distinguishable filler. Identical repeats made a divergence
// report unreadable: with every word the same you cannot tell WHICH
// repeat differed, only that something in 14KB did. Word width is
// unchanged in kind, so the boundary geometry these tests measure is
// the same shape.
const filler = (words: number): string =>
  Array.from({ length: words }, (_, word) => `ordinary streamed words${word} `).join('');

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
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const item = makeItem({
      id: 'diagnostic-streaming-answer',
      threadId: 'diagnostic-streaming-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(
      makeThread({ id: item.threadId }),
      [item],
      'diagnostic-streaming-pane',
    );
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const appendAndDrain = async (delta: string, updatedAt: number) => {
      pane.applyItemDelta({
        threadId: item.threadId,
        itemId: item.id,
        kind: 'assistant_text',
        delta,
        updatedAt,
      });
      for (let frame = 0; clock.hasPendingFrame() && frame < 1_000; frame++) {
        clock.tickFrame(100);
        await tick();
      }
      if (clock.hasPendingFrame()) throw new Error('reveal did not drain');
    };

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
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const item = makeItem({
      id: 'shared-streaming-answer',
      threadId: 'shared-streaming-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(
      makeThread({ id: item.threadId }),
      [item],
      'shared-streaming-pane',
    );
    const keeper = render(TimelineLeaf, { props: { pane, item } });
    const firstMount = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const appendAndDrain = async (delta: string, updatedAt: number) => {
      pane.applyItemDelta({
        threadId: item.threadId,
        itemId: item.id,
        kind: 'assistant_text',
        delta,
        updatedAt,
      });
      for (let frame = 0; clock.hasPendingFrame() && frame < 1_000; frame++) {
        clock.tickFrame(100);
        await tick();
      }
      if (clock.hasPendingFrame()) throw new Error('reveal did not drain');
    };

    await appendAndDrain('first words ', 2);
    await appendAndDrain('paint directly ', 3);
    expect(firstMount.container.textContent).toContain('first words paint directly');

    firstMount.unmount();
    await tick();
    const remounted = render(TimelineLeaf, { props: { pane, item } });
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
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const thread = makeThread({ id: 'same-thread-reload' });
    const item = makeItem({
      id: 'same-thread-answer',
      threadId: thread.id,
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(thread, [item], 'same-thread-reload-pane');
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const appendAndDrain = async (delta: string, updatedAt: number) => {
      pane.applyItemDelta({
        threadId: thread.id,
        itemId: item.id,
        kind: 'assistant_text',
        delta,
        updatedAt,
      });
      for (let frame = 0; clock.hasPendingFrame() && frame < 1_000; frame++) {
        clock.tickFrame(100);
        await tick();
      }
      if (clock.hasPendingFrame()) throw new Error('reveal did not drain');
    };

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
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const item = makeItem({
      id: 'terminal-direct-answer',
      threadId: 'terminal-direct-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(
      makeThread({ id: item.threadId }),
      [item],
      'terminal-direct-pane',
    );
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const drain = async () => {
      for (let frame = 0; clock.hasPendingFrame() && frame < 1_000; frame++) {
        clock.tickFrame(100);
        await tick();
      }
      if (clock.hasPendingFrame()) throw new Error('reveal did not drain');
    };
    pane.applyItemDelta({
      threadId: item.threadId,
      itemId: item.id,
      kind: 'assistant_text',
      delta: 'first words ',
      updatedAt: 2,
    });
    await drain();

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
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const item = makeItem({
      id: 'toggle-streaming-answer',
      threadId: 'toggle-streaming-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(
      makeThread({ id: item.threadId }),
      [item],
      'toggle-streaming-pane',
    );
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const appendAndDrain = async (delta: string, updatedAt: number) => {
      pane.applyItemDelta({
        threadId: item.threadId,
        itemId: item.id,
        kind: 'assistant_text',
        delta,
        updatedAt,
      });
      for (let frame = 0; clock.hasPendingFrame() && frame < 1_000; frame++) {
        clock.tickFrame(100);
        await tick();
      }
      if (clock.hasPendingFrame()) throw new Error('reveal did not drain');
    };

    await appendAndDrain('first words ', 2);
    await appendAndDrain('paint directly ', 3);
    expect(view.container.textContent).toContain('first words paint directly');

    getSettings().streamingEnabled = false;
    await tick();
    getSettings().streamingEnabled = true;
    await tick();

    expect(view.container.textContent).toContain('first words paint directly');
  });

  it('renders the full canonical tail before view-only linkification changes', async () => {
    setPageGrantsFromBootstrap(false);
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const item = makeItem({
      id: 'view-only-streaming-answer',
      threadId: 'view-only-streaming-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(
      makeThread({ id: item.threadId }),
      [item],
      'view-only-streaming-pane',
    );
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const appendAndDrain = async (delta: string, updatedAt: number) => {
      pane.applyItemDelta({
        threadId: item.threadId,
        itemId: item.id,
        kind: 'assistant_text',
        delta,
        updatedAt,
      });
      for (let frame = 0; clock.hasPendingFrame() && frame < 1_000; frame++) {
        clock.tickFrame(100);
        await tick();
      }
      if (clock.hasPendingFrame()) throw new Error('reveal did not drain');
    };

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
    const clock = new FakeSmoothingClock();
    __setSmoothingClockForTest(clock);
    const item = makeItem({
      id: 'streaming-answer',
      threadId: 'streaming-thread',
      kind: 'assistant_text',
      role: 'assistant',
      status: 'streaming',
      summary: '',
      updatedAt: 1,
    });
    const pane = await buildPane(
      makeThread({ id: 'streaming-thread' }),
      [item],
      'streaming-pane',
    );
    const view = render(TimelineLeaf, { props: { pane, item } });
    await tick();

    const paragraphs = Array.from({ length: 24 }, (_, paragraph) =>
      `Paragraph ${paragraph} ${filler(24)}ends.`,
    );
    const source = paragraphs.join('\n\n');
    pane.applyItemDelta({
      threadId: 'streaming-thread',
      itemId: item.id,
      kind: 'assistant_text',
      delta: source,
      updatedAt: 2,
    });

    let maxVolatileCharacters = 0;
    for (let frame = 0; clock.hasPendingFrame() && frame < 10_000; frame++) {
      clock.tickFrame(100);
      await tick();
      maxVolatileCharacters = Math.max(
        maxVolatileCharacters,
        view.container.querySelector('.md-volatile')?.textContent?.length ?? 0,
      );
    }

    expect(clock.hasPendingFrame()).toBe(false);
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
    for (let frame = 0; chunkIndex < chunks.length || clock.hasPendingFrame(); frame++) {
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
