import { tick } from 'svelte';
import { describe, expect, it, vi } from 'vitest';
import { makeItem } from '../../test/helpers/chat';
import type { Item } from '../types/models';
import { markdownAppend, markdownText, matchesProvenAppend } from '../markdown';
import { createThreadAssistantReveal } from './threadAssistantReveal.svelte';
import type {
  StreamingAssistantCommitMode,
  StreamingAssistantRenderContext,
  StreamingAssistantRevealSink,
} from './streamingAssistantReveal';

const RENDER_CONTEXT: StreamingAssistantRenderContext = {
  streaming: true,
  volatileTailVisible: true,
  pathLinksInert: false,
  workspacePath: '/workspace',
  previewKey: '',
};

function literalSink(): StreamingAssistantRevealSink {
  return {
    canAppendLiteral: () => true,
    appendLiteral: () => {},
    restoreLiteral: () => true,
    reset: () => {},
  };
}

function mount(sink = literalSink()) {
  let item: Item = makeItem({
    id: 'assistant',
    kind: 'assistant_text',
    status: 'streaming',
    summary: '',
  });
  const reveal = createThreadAssistantReveal({
    getItemIndex: (itemId) => itemId === item.id ? 0 : undefined,
    getItems: () => [item],
    setItemAt: (index, next) => {
      if (index !== 0 || next.id !== item.id) throw new Error('wrong test item');
      item = next;
    },
  });
  reveal.register(item.id, sink);
  reveal.register(item.id, literalSink());
  const publish = (delta: string): StreamingAssistantCommitMode => {
    const source = item.summary;
    const previousCodeUnit = source.length === 0
      ? -1
      : source.charCodeAt(source.length - 1);
    let committedMode: StreamingAssistantCommitMode | undefined;
    reveal.publish(
      item.id,
      previousCodeUnit,
      source,
      delta,
      (nextSource, mode) => {
        committedMode = mode;
        item = { ...item, summary: nextSource };
      },
    );
    if (!committedMode) throw new Error('publish did not commit');
    return committedMode;
  };
  return {
    publish,
    read: () => reveal.parserSource(item.id, item.summary, RENDER_CONTEXT),
    updateTimestamp: () => reveal.reconcileItemWrite(item, { ...item, updatedAt: item.updatedAt + 1 }),
    settle() {
      reveal.clearPresentation(item.id);
      return item.summary;
    },
  };
}

describe('thread assistant parser source', () => {
  it('batches direct suffixes without copying the full parser checkpoint', async () => {
    const { publish, read, updateTimestamp, settle } = mount();
    expect(publish('alpha')).toBe('authoritative');
    const checkpoint = markdownText(read());
    expect(checkpoint).toBe('alpha');
    await tick();
    expect(publish(' beta')).toBe('direct');
    expect(publish(' gamma')).toBe('direct');

    // A metadata-only row write leaves the displayed suffix with the sinks.
    updateTimestamp();
    expect(markdownText(read())).toBe(checkpoint);

    // Two authoritative units can arrive before either view reads again.
    expect(publish('.')).toBe('authoritative');
    expect(publish('\n\n')).toBe('authoritative');
    const join = vi.spyOn(Array.prototype, 'join');
    const parserSource = read();
    const other = read();
    const joined = join.mock.calls.length;
    join.mockRestore();
    expect(other).toBe(parserSource);
    expect(markdownText(parserSource)).toBe('alpha beta gamma.\n\n');
    expect(matchesProvenAppend(markdownAppend(parserSource), checkpoint, markdownText(parserSource))).toBe(true);
    // Join just the pending units once, never the full checkpoint.
    expect(joined).toBe(1);
    // Another representation can ask after the first render has finished.
    await tick();
    expect(read()).toBe(parserSource);
    const finalSource = settle();
    expect(read()).toBe(finalSource);
  });

  it('keeps the whole suffix once when a failed direct write replays through the parser', () => {
    const sink = literalSink();
    const { publish, read } = mount(sink);
    expect(publish('alpha ')).toBe('authoritative');
    expect(markdownText(read())).toBe('alpha ');
    expect(publish('beta ')).toBe('direct');

    const warning = vi.spyOn(console, 'warn').mockImplementation(() => {});
    sink.appendLiteral = () => { throw new Error('host lost'); };
    expect(publish('gamma')).toBe('authoritative');
    expect(warning).toHaveBeenCalledOnce();
    warning.mockRestore();
    expect(read()).toMatchObject({
      previous: 'alpha ',
      delta: 'beta gamma',
      next: 'alpha beta gamma',
    });
  });
});
