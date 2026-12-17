// A timeline row's find text: the text thread find counts and paints in
// it. Each row kind's renderer marks the elements that show it with
// `data-find-text`, and the highlighter paints only text inside
// them (ThreadPaneFind); `rowFindRuns` projects the same text from the
// row, so a row the bar counts holds the matches it paints. A row
// projects from the same functions its renderer shows text by.
//
// Find text, by what the row shows by default:
//   - user_text: the command line of each shell output's block, as the
//     row's meta holds it (the rest of a longer command shows only once the
//     block is read), then the bubble's text (userMessageVisibleText),
//     without image blocks and the typed `!command` the block stands for; a
//     message an agent wrote renders as an agent-message row instead
//     (utils/agentMessage.ts), whose find text is its header's first line,
//     not its body, which it shows only when expanded;
//   - assistant_text: the rendered markdown (markdownFindText under the
//     chat options, after the raw-JSON fence AssistantMessage applies); a
//     generated image or a question card has none;
//   - error: its text;
//   - tool_call, tool_completion: a command row's header (its description
//     or its command), or a generic card's argument preview; a preview of a
//     path, shown relative to the workspace, or of an AO tool's argument,
//     shown by this client's names for it, is not one, and no other card
//     has one;
//   - thinking, compaction_reasoning: the body the reader expanded. The
//     collapsed tail is not: which lines it shows depends on the pane's
//     width.
// Every other kind, the labels, timestamps, badges and controls of every
// row, and what a row shows only when expanded (command output, diffs) is
// not find text.
//
// The store's candidates (internal/store/find_candidate.go) hold every row
// whose find text can match; findCandidateVectors.json holds the two sides
// to each other (threadFindText.browser.test.ts).

import type { Item } from '../../types/models';
import { parseJsonObject } from '../../utils/parseJsonObject';
import { generatedImageRow } from '../../utils/generatedImageMeta';
import { agentMessageFromItem } from '../../utils/agentMessage';
import {
  isShellOutput,
  parseUserMessageAttachments,
  parseUserMessageMeta,
  userMessageOrigin,
  userMessageVisibleText,
} from '../../utils/userMessageMeta';
import {
  COMPACTION_REASONING_PAYLOAD_EXPANSION_STATE_KEY,
  THINKING_PAYLOAD_EXPANSION_STATE_KEY,
} from '../../utils/payloadVersion';
import { aoToolServer, NO_AO_NAMES } from './aoTools';
import { commandHeaderText } from './commandDisplay';
import { createMarkdownFindTextCache } from './markdown/markdownFindText';
import { registerIdleCacheTrimmer } from '../../stores/idleCacheTrim';
import { createStore } from '../../utils/store.svelte';
import { markdownText } from '../../markdown';
import { RawJsonFenceFormatter } from './markdown/rawJsonFence';
import { reasoningBodyText } from './reasoningTailSource';
import { presentToolCardInputPreview } from './toolCardPreview';
import { resolveToolPresentation } from './toolPresentation';

export const FIND_TEXT_SELECTOR = '[data-find-text]';

export interface FindTextContext {
  /** The thread's provider, which picks a tool row's presentation. */
  provider: string | undefined;
  /** The pane's workspace path, which a tool row's preview is shown against. */
  workspacePath: string;
  /** The payload text of a body the reader expanded (RowUiRegistry.expandedItemData). */
  expandedItemData(itemId: string, stateKey: string): string | null | undefined;
  /** The whole live text of a reasoning row still revealing, or null. */
  liveReasoningText(itemId: string): string | null;
  /** Whether a row's reveal still drains after it settled. */
  isItemSmoothing(itemId: string): boolean;
  /** Optional revision-scoped subagent id -> display label map. */
  subagentLabels?: ReadonlyMap<string, string>;
}

const REASONING_STATE_KEYS: Record<string, string> = {
  thinking: THINKING_PAYLOAD_EXPANSION_STATE_KEY,
  compaction_reasoning: COMPACTION_REASONING_PAYLOAD_EXPANSION_STATE_KEY,
};

const assistantRuns = createMarkdownFindTextCache({ embeddedHtml: false });
const store = createStore();
const wiring = store.wiring((life) => {
  life.add(registerIdleCacheTrimmer(() => assistantRuns.clear()));
});

/** Clears the find text of settled rows when idle. The stores layer cannot
 * import a component module, so this wires itself as it loads. */
export function wireThreadFindText(): () => void {
  return wiring();
}

wireThreadFindText();

/** The text AssistantMessage gives ChatMarkdown for a settled row. */
export function assistantMarkdownSource(summary: string): string {
  return markdownText(new RawJsonFenceFormatter().render(summary, false).source);
}

function assistantFindRuns(item: Item): readonly string[] {
  if (generatedImageRow(item) !== null) return [];
  if (Array.isArray(parseJsonObject(item.meta)?.questions)) return [];
  return assistantRuns(assistantMarkdownSource(item.summary)).runs;
}

function toolFindRuns(item: Item, context: FindTextContext): readonly string[] {
  const presentation = resolveToolPresentation({
    item,
    provider: context.provider,
    surface: 'timeline',
    workspacePath: context.workspacePath,
  });
  if (presentation.kind === 'command') {
    const text = commandHeaderText(presentation.item, presentation.meta);
    return text ? [text] : [];
  }
  if (presentation.kind !== 'generic') return [];
  const meta = parseJsonObject(item.meta);
  if (aoToolServer(meta)) return [];
  const aoNames = context.subagentLabels
    ? {
        ...NO_AO_NAMES,
        subagent: (id: string) => context.subagentLabels?.get(id.trim()) ?? '',
      }
    : undefined;
  const preview = presentToolCardInputPreview(
    item,
    parseJsonObject(item.payloadMeta),
    meta,
    context.workspacePath,
    aoNames,
  );
  return preview.path || !preview.text ? [] : [preview.text];
}

function reasoningFindRuns(item: Item, context: FindTextContext): readonly string[] {
  const data = context.expandedItemData(item.id, REASONING_STATE_KEYS[item.kind]);
  if (data === undefined) return [];
  const body = reasoningBodyText({
    summary: item.summary ?? '',
    liveWindow: null,
    liveText: () => context.liveReasoningText(item.id),
    persisted: data ?? '',
    expanded: true,
    isStreaming: item.status === 'streaming' || context.isItemSmoothing(item.id),
  });
  return body.text ? [body.text] : [];
}

/** The runs of text a row's find text shows, in document order. */
export function rowFindRuns(item: Item, context: FindTextContext): readonly string[] {
  switch (item.kind) {
    case 'user_text': {
      const agentMessage = agentMessageFromItem(item);
      if (agentMessage) return agentMessage.firstLine ? [agentMessage.firstLine] : [];
      const origin = userMessageOrigin(parseUserMessageMeta(item.meta));
      const attachments = parseUserMessageAttachments(item.meta, item.threadId);
      const commands = attachments.filter(isShellOutput).map((attachment) => attachment.shell.command);
      const text = userMessageVisibleText(item.summary, attachments, origin);
      return text ? [...commands, text] : commands;
    }
    case 'assistant_text':
      return assistantFindRuns(item);
    case 'error':
      return item.summary ? [item.summary] : [];
    case 'tool_call':
    case 'tool_completion':
      return toolFindRuns(item, context);
    case 'thinking':
    case 'compaction_reasoning':
      return reasoningFindRuns(item, context);
    default:
      return [];
  }
}

/** Whether a row expands to show more find text than it holds now. */
export function rowFindFollowsExpansion(item: Item): boolean {
  return item.kind in REASONING_STATE_KEYS;
}
