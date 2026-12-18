import type { Item } from '../types/models';
import {
  createProvenAppend,
  markdownText,
  type MarkdownSource,
  type ProvenAppend,
} from '../markdown';
import {
  StreamingAssistantRevealRouter,
  type StreamingAssistantCommitMode,
  type StreamingAssistantRenderContext,
  type StreamingAssistantRevealSink,
} from './streamingAssistantReveal';

interface AssistantAppendRecord {
  /** Canonical reveal rope. Never hand this string to the Markdown parser. */
  currentSource: string;
  /** All projections share the same proof until the next checkpoint or settle. */
  parserSource: MarkdownSource;
  /** Raw reveal units since parserSource, retained once and joined on demand. */
  pendingParserDeltas: string[];
}

export interface ThreadAssistantRevealOptions {
  getItemIndex(itemId: string): number | undefined;
  getItems(): Item[];
  setItemAt(index: number, item: Item): void;
}

export interface ThreadAssistantReveal {
  readonly registrationGeneration: number;
  register(itemId: string, sink: StreamingAssistantRevealSink): () => void;
  parserSource(
    itemId: string,
    canonicalSource: string,
    renderContext: StreamingAssistantRenderContext,
  ): MarkdownSource;
  publish(
    itemId: string,
    previousCodeUnit: number,
    source: string,
    delta: string,
    commitCanonical: (
      nextSource: string,
      mode: StreamingAssistantCommitMode,
      append: ProvenAppend,
    ) => void,
  ): boolean;
  reconcileItemWrite(previous: Item, next: Item): void;
  clearPresentation(itemId: string): void;
  discardItem(itemId: string): void;
  disposeAll(): void;
}

/**
 * Pane-local bridge between canonical assistant rows, parser checkpoints, and
 * mounted direct-DOM sinks. Append lineage lives here with the router so each
 * transition updates both or fails before either can become stale.
 */
export function createThreadAssistantReveal(
  options: ThreadAssistantRevealOptions,
): ThreadAssistantReveal {
  const router = new StreamingAssistantRevealRouter();
  // A same-thread reload keeps pane, row, and item identities stable while a
  // pane-wide dispose clears the sink registry. This reactive edge makes the
  // mounted rows register again even when disposal reports a reset error.
  let registrationGeneration = $state(0);
  // Canonical reveal strings remain an uninspected cons rope. Markdown lexing
  // flattens its input; handing it that rope mutates every checkpoint into a
  // full flat prefix, and later appends retain all of those prefixes through
  // the final rope. Records therefore keep raw reveal units and materialize a
  // separate parser string only when Svelte needs an authoritative render.
  // The parser still receives opaque append lineage over that independent
  // string, so parseBlocks keeps its suffix-only path.
  const appendByItem = new Map<string, AssistantAppendRecord>();

  function publishPending(record: AssistantAppendRecord): void {
    if (record.pendingParserDeltas.length === 0) return;
    const delta = record.pendingParserDeltas.length === 1
      ? record.pendingParserDeltas[0]
      : record.pendingParserDeltas.join('');
    // Keep the parser source separate from the canonical per-reveal rope, but
    // do not copy its complete prefix. ChatMarkdown's streaming boundary
    // splitter consumes this proof and hands marked only its bounded committed
    // and volatile pieces. The full parser rope is parsed once after settle,
    // when it can no longer retain a chain of later checkpoints.
    record.parserSource = createProvenAppend(markdownText(record.parserSource), delta);
    record.pendingParserDeltas.length = 0;
  }

  // A failed restore and the end of a direct run both hand the complete
  // source to the parser. A fresh row identity wakes every mounted view.
  function requestAuthoritativeRender(itemId: string): void {
    const index = options.getItemIndex(itemId);
    const current = index === undefined ? undefined : options.getItems()[index];
    if (index === undefined || current?.id !== itemId) {
      throw new Error(`streaming assistant reveal cannot render missing item ${itemId}`);
    }
    options.setItemAt(index, { ...current });
  }

  function register(itemId: string, sink: StreamingAssistantRevealSink): () => void {
    return router.register(itemId, sink, () => requestAuthoritativeRender(itemId));
  }

  function parserSource(
    itemId: string,
    canonicalSource: string,
    renderContext: StreamingAssistantRenderContext,
  ): MarkdownSource {
    const source = router.parserSourceFor(itemId, canonicalSource, renderContext);
    const record = appendByItem.get(itemId);
    if (record?.currentSource === canonicalSource) {
      // A shorter router source is the standing parser checkpoint while the
      // canonical row carries a direct DOM suffix. Equal lengths mean the
      // router requested the current authoritative source. Length is enough:
      // every transition is append-only inside this record, and comparing the
      // two string values would flatten the canonical rope we are protecting.
      if (source.length === canonicalSource.length) {
        publishPending(record);
      }
      return record.parserSource;
    }
    return source;
  }

  function stageAppend(itemId: string, append: ProvenAppend): void {
    let record = appendByItem.get(itemId);
    // After a sink failure the router republishes the same quiet write
    // through Svelte. The parser still needs the whole pending suffix once.
    if (record?.currentSource === append.next) return;
    if (!record || record.currentSource !== append.previous) {
      record = {
        currentSource: append.next,
        parserSource: append.previous,
        pendingParserDeltas: [append.delta],
      };
      appendByItem.set(itemId, record);
      return;
    }
    record.pendingParserDeltas.push(append.delta);
    record.currentSource = append.next;
  }

  function publish(
    itemId: string,
    previousCodeUnit: number,
    source: string,
    delta: string,
    commitCanonical: (
      nextSource: string,
      mode: StreamingAssistantCommitMode,
      append: ProvenAppend,
    ) => void,
  ): boolean {
    return router.publish(
      itemId,
      previousCodeUnit,
      source,
      delta,
      (nextSource, mode, append) => {
        stageAppend(itemId, append);
        try {
          commitCanonical(nextSource, mode, append);
        } catch (error) {
          appendByItem.delete(itemId);
          throw error;
        }
      },
    );
  }

  function reconcileItemWrite(previous: Item, next: Item): void {
    router.reconcileItemWrite(previous, next);
    const record = appendByItem.get(next.id);
    if (
      record &&
      (next.kind !== 'assistant_text' || next.summary !== record.currentSource)
    ) {
      appendByItem.delete(next.id);
    }
  }

  function discardItem(itemId: string): void {
    try {
      router.clearItem(itemId);
    } finally {
      appendByItem.delete(itemId);
    }
  }

  function clearPresentation(itemId: string): void {
    // The last parser proof belongs to the live reveal. A caught-up
    // smoother can settle long after either projection last read it.
    appendByItem.delete(itemId);
    router.retireItem(itemId, () => requestAuthoritativeRender(itemId));
  }

  function disposeAll(): void {
    appendByItem.clear();
    try {
      router.dispose();
    } finally {
      registrationGeneration++;
    }
  }

  return {
    get registrationGeneration() {
      return registrationGeneration;
    },
    register,
    parserSource,
    publish,
    reconcileItemWrite,
    clearPresentation,
    discardItem,
    disposeAll,
  };
}
