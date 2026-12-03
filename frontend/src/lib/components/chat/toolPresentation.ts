import type {
  CommandOutputMeta,
  DiffMeta,
  Item,
  ProposedPlanMeta,
  ToolResultMeta,
} from '../../types/models';
import { PROVIDER_DEFINITIONS } from '../../providers/catalog';
import { parseJsonObject } from '../../utils/parseJsonObject';
import { parseProposedPlanPayloadMetaOrNull } from '../../utils/proposedPlan';
import { parsePatchFilesCached, type PatchFile, type PatchLine } from '../../utils/patchFiles';
import { isClaudeResumeCarrierItem } from '../../utils/subagentLaunch';
import { isCodexCollabControlToolName } from './codexCollabControls';
import { commandTextForItem, isCommandToolName } from './commandDisplay';
import { structuredFileEditPathTargets } from './toolCardPreview';

export type ToolPresentationSurface = 'timeline' | 'tray';

export interface ToolPresentationInput {
  item: Item;
  provider?: string | null;
  surface?: ToolPresentationSurface;
  displayItem?: Item;
  statusItem?: Item;
  outputItem?: Item;
  workspacePath?: string;
}

export type ToolPresentation =
  | { kind: 'user-input'; item: Item }
  | {
      kind: 'collab';
      item: Item;
      displayItem?: Item;
      statusItem?: Item;
    }
  | {
      kind: 'proposed-plan';
      item: Item;
      payloadId: string;
      meta: ProposedPlanMeta;
    }
  | {
      kind: 'single-file-diff';
      item: Item;
      payloadId?: string;
      file: PatchFile;
    }
  | {
      kind: 'file-edit-placeholder';
      item: Item;
      file: PatchFile;
    }
  | {
      kind: 'file-edit-placeholders';
      item: Item;
      files: PatchFile[];
    }
  | {
      kind: 'diff-stack';
      item: Item;
      payloadId?: string;
      meta: ToolResultMeta;
    }
  | {
      kind: 'tool-result';
      item: Item;
      payloadId?: string;
      meta: ToolResultMeta;
    }
  | {
      kind: 'command';
      item: Item;
      displayItem?: Item;
      statusItem?: Item;
      payloadId?: string;
      meta: CommandOutputMeta;
      collapsedPreview: string;
    }
  | {
      kind: 'agent';
      item: Item;
      displayItem?: Item;
      statusItem?: Item;
    }
  | {
      kind: 'advisor';
      item: Item;
    }
  | {
      kind: 'generic';
      item: Item;
      displayItem?: Item;
      statusItem?: Item;
    };

export type TimelineToolPresentation = Extract<
  ToolPresentation,
  | { kind: 'user-input' }
  | { kind: 'collab' }
  | { kind: 'proposed-plan' }
  | { kind: 'single-file-diff' }
  | { kind: 'file-edit-placeholder' }
  | { kind: 'file-edit-placeholders' }
  | { kind: 'diff-stack' }
  | { kind: 'tool-result' }
  | { kind: 'command' }
  | { kind: 'agent' }
  | { kind: 'advisor' }
  | { kind: 'generic' }
>;

export type TrayToolPresentation = Extract<
  ToolPresentation,
  { kind: 'collab' } | { kind: 'command' } | { kind: 'agent' } | { kind: 'generic' }
>;

export function resolveToolPresentation(
  input: ToolPresentationInput & { surface: 'tray' },
): TrayToolPresentation;
export function resolveToolPresentation(
  input: ToolPresentationInput & { surface?: 'timeline' },
): TimelineToolPresentation;
export function resolveToolPresentation(input: ToolPresentationInput): ToolPresentation {
  const surface = input.surface ?? 'timeline';
  if (surface === 'tray') {
    return resolveTrayToolPresentation(input);
  }
  return resolveTimelineToolPresentation(input);
}

function resolveTimelineToolPresentation(input: ToolPresentationInput): ToolPresentation {
  const item = input.item;
  const payloadId = item.payloadId;

  if (isUserInputTool(item)) {
    return { kind: 'user-input', item };
  }

  if (isCollabControlTool(input.provider, item)) {
    return { kind: 'collab', item };
  }

  if (item.payloadKind === 'proposed_plan' && payloadId) {
    const planMeta = parseProposedPlanPayloadMetaOrNull(item);
    if (planMeta) {
      return {
        kind: 'proposed-plan',
        item,
        payloadId,
        meta: planMeta,
      };
    }
  }

  const diffMeta = parsePayloadMeta<DiffMeta>(item, 'diff');
  const diffFile = diffMeta ? patchFileFromDiffMeta(diffMeta) : null;
  if (diffFile) {
    return {
      kind: 'single-file-diff',
      item,
      payloadId,
      file: diffFile,
    };
  }

  const toolResultMeta = parsePayloadMeta<ToolResultMeta>(item, 'tool_result', {
    requirePayloadId: false,
  });
  if (toolResultMeta?.inlineDiff?.files && toolResultMeta.inlineDiff.files.length > 0) {
    return {
      kind: 'diff-stack',
      item,
      payloadId,
      meta: toolResultMeta,
    };
  }
  if (toolResultMeta) {
    return {
      kind: 'tool-result',
      item,
      payloadId,
      meta: toolResultMeta,
    };
  }

  const fileEditPlaceholders = fileEditPlaceholderPatchFiles(item, input.workspacePath ?? '');
  if (fileEditPlaceholders.length === 1) {
    return {
      kind: 'file-edit-placeholder',
      item,
      file: fileEditPlaceholders[0],
    };
  }
  if (fileEditPlaceholders.length > 1) {
    return {
      kind: 'file-edit-placeholders',
      item,
      files: fileEditPlaceholders,
    };
  }

  if (isCommandPresentation(item, item)) {
    return commandPresentation(item, item, item);
  }

  if (isClaudeAgentTool(item) || isClaudeResumeCarrierItem(item)) {
    return { kind: 'agent', item };
  }

  if (isAdvisorTool(item)) {
    return { kind: 'advisor', item };
  }

  return {
    kind: 'generic',
    item,
  };
}

function resolveTrayToolPresentation(input: ToolPresentationInput): ToolPresentation {
  const displayItem = input.displayItem ?? input.item;
  const statusItem = input.statusItem ?? input.item;
  const outputItem = input.outputItem ?? input.item;

  // A Monitor is a command on the tray: its row shows the command it
  // watches, and its open body the live tail of what that command prints
  // (claude-wire.md §E7), the same way a backgrounded Bash does.
  if (isCommandPresentation(displayItem, outputItem) || isClaudeMonitorTool(displayItem)) {
    return commandPresentation(outputItem, displayItem, statusItem);
  }

  if (isCollabControlTool(input.provider, displayItem)) {
    return {
      kind: 'collab',
      item: displayItem,
      displayItem,
      statusItem,
    };
  }

  if (isClaudeAgentTool(displayItem) || isClaudeResumeCarrierItem(displayItem)) {
    return {
      kind: 'agent',
      item: outputItem,
      displayItem,
      statusItem,
    };
  }

  return {
    kind: 'generic',
    item: outputItem,
    displayItem,
    statusItem,
  };
}

function isClaudeMonitorTool(item: Item): boolean {
  return item.toolName === 'Monitor';
}

function commandPresentation(
  item: Item,
  displayItem: Item,
  statusItem: Item,
): Extract<ToolPresentation, { kind: 'command' }> {
  const parsedMeta = parseCommandOutputMeta(item);
  const meta: CommandOutputMeta = {
    command: commandTextForItem(displayItem, parsedMeta),
    lineCount: parsedMeta?.lineCount ?? 0,
    preview: parsedMeta?.preview,
    errorMessage: parsedMeta?.errorMessage,
    devServerUrl: parsedMeta?.devServerUrl,
  };
  if (parsedMeta?.exitCode !== undefined) {
    meta.exitCode = parsedMeta.exitCode;
  }
  return {
    kind: 'command',
    item,
    displayItem,
    statusItem,
    payloadId: item.payloadId,
    meta,
    collapsedPreview: collapsedCommandPreview(item, meta),
  };
}

function parsePayloadMeta<T>(
  item: Item,
  kind: string,
  opts: { requirePayloadId?: boolean } = {},
): T | null {
  if (item.payloadKind !== kind) {
    return null;
  }
  if (opts.requirePayloadId !== false && !item.payloadId) {
    return null;
  }
  return parseJsonObject(item.payloadMeta) as T | null;
}

function parseCommandOutputMeta(item: Item): CommandOutputMeta | null {
  if (item.payloadKind !== 'command_output') {
    return null;
  }
  const parsed = parseJsonObject(item.payloadMeta) as Partial<CommandOutputMeta> | null;
  if (!parsed) {
    return null;
  }
  return {
    command: typeof parsed.command === 'string' ? parsed.command : '',
    exitCode: typeof parsed.exitCode === 'number' ? parsed.exitCode : undefined,
    lineCount: typeof parsed.lineCount === 'number' ? parsed.lineCount : 0,
    preview: typeof parsed.preview === 'string' ? parsed.preview : undefined,
    errorMessage: typeof parsed.errorMessage === 'string' ? parsed.errorMessage : undefined,
  };
}

function patchFileFromDiffMeta(diffMeta: DiffMeta): PatchFile {
  // Cached parse: this runs inside every ToolCallCard's presentation
  // $derived, so it re-executes on each windowing remount and item churn.
  const parsed = parsePatchFilesCached(diffMeta.preview);
  if (parsed.length > 0 && parsed[0]) {
    return parsed[0];
  }
  return {
    path: diffMeta.filePath,
    kind: diffMeta.changeKind,
    additions: diffMeta.insertions,
    deletions: diffMeta.deletions,
    lines: [] as PatchLine[],
  };
}

function isCommandPresentation(displayItem: Item, outputItem: Item): boolean {
  const summaryToolName = displayItem.summary?.split(':', 1)[0];
  return (
    outputItem.payloadKind === 'command_output' ||
    isCommandToolName(displayItem.toolName) ||
    isCommandToolName(summaryToolName)
  );
}

function isUserInputTool(item: Item): boolean {
  return item.toolName === 'AskUserQuestion' || item.toolName === 'request_user_input';
}

function isClaudeAgentTool(item: Item): boolean {
  return item.toolName === 'Agent' || item.toolName === 'Task';
}

function isAdvisorTool(item: Item): boolean {
  return item.toolName === 'advisor';
}

function isCollabControlTool(provider: string | null | undefined, item: Item): boolean {
  return (
    provider === PROVIDER_DEFINITIONS.codex.id &&
    isCodexCollabControlToolName(item.toolName?.trim())
  );
}

function fileEditPlaceholderPatchFiles(item: Item, workspacePath: string): PatchFile[] {
  const itemMeta = parseJsonObject(item.meta);
  return structuredFileEditPathTargets(item, itemMeta, workspacePath).map((path) => ({
    path,
    kind: 'modified',
    additions: 0,
    deletions: 0,
    lines: [] as PatchLine[],
  }));
}

function collapsedCommandPreview(item: Item, meta: CommandOutputMeta): string {
  if (item.kind !== 'tool_completion' || !item.completionOf) {
    return '';
  }
  const parsed = parseJsonObject(item.meta);
  const carrierID = parsed?.wait_carrier_id ?? parsed?.waitCarrierID;
  if (typeof carrierID !== 'string' || !carrierID.trim()) {
    return '';
  }
  return meta.preview ?? '';
}
