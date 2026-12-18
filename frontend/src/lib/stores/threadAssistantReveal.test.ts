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

describe('thread assistant parser source', () => {
  it('batches direct suffixes without copying the full parser checkpoint', async () => {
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
    reveal.register(item.id, literalSink());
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

    expect(publish('alpha')).toBe('authoritative');
    const checkpoint = markdownText(reveal.parserSource(item.id, item.summary, RENDER_CONTEXT));
    expect(checkpoint).toBe('alpha');
    await tick();
    expect(publish(' beta')).toBe('direct');
    expect(publish(' gamma')).toBe('direct');

    // A metadata-only row write leaves the displayed suffix with the sinks.
    reveal.reconcileItemWrite(item, { ...item, updatedAt: item.updatedAt + 1 });
    expect(markdownText(reveal.parserSource(item.id, item.summary, RENDER_CONTEXT))).toBe(checkpoint);

    const join = vi.spyOn(Array.prototype, 'join');
    expect(publish('.')).toBe('authoritative');
    // Combining pending reveal units may join those units once. Copying
    // [checkpoint, combinedDelta] would make every authoritative reveal
    // allocate the full growing answer again.
    expect(join).toHaveBeenCalledTimes(1);
    join.mockRestore();

    const parserSource = reveal.parserSource(item.id, item.summary, RENDER_CONTEXT);
    expect(markdownText(parserSource)).toBe('alpha beta gamma.');
    expect(matchesProvenAppend(markdownAppend(parserSource), checkpoint, markdownText(parserSource))).toBe(true);
    // Another representation can ask after the first render has finished.
    await tick();
    expect(reveal.parserSource(item.id, item.summary, RENDER_CONTEXT)).toBe(parserSource);
    reveal.clearPresentation(item.id);
    expect(reveal.parserSource(item.id, item.summary, RENDER_CONTEXT)).toBe(item.summary);
  });
});
