import type {
  Item,
  ProposedPlanItemMeta,
  ProposedPlanMeta,
  SourceProposedPlan,
} from '../types/models';
import { parseJsonObject } from './parseJsonObject';

export interface ProposedPlanMarkdownBlock {
  id: string;
  markdown: string;
  startLine: number;
  endLine: number;
}

const COLLAPSED_PLAN_VISIBLE_LINES = 10;

export function proposedPlanTitle(planMarkdown: string): string | null {
  const heading = planMarkdown.match(/^\s{0,3}#{1,6}\s+(.+)$/m)?.[1]?.trim();
  return heading && heading.length > 0 ? heading : null;
}

/**
 * Wrap plan markdown into the prompt body the agent sees when the user
 * implements a plan. Stable string literal — referenced from tests too.
 */
export function buildPlanImplementationPrompt(planMarkdown: string): string {
  return `PLEASE IMPLEMENT THIS PLAN:\n${planMarkdown.trim()}`;
}

/**
 * Title used for the new thread spawned by "Implement plan in new thread".
 * Falls back to a generic label when the plan has no leading heading.
 */
export function buildPlanImplementationThreadTitle(planMarkdown: string): string {
  const title = proposedPlanTitle(planMarkdown);
  if (!title) return 'Implement plan';
  return `Implement ${title}`;
}

function sanitizePlanFileSegment(input: string): string {
  const sanitized = input
    .toLowerCase()
    .replace(/[`'".,!?()[\]{}]+/g, '')
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '');
  return sanitized.length > 0 ? sanitized : 'plan';
}

export function buildProposedPlanMarkdownFilename(planMarkdown: string): string {
  return `${sanitizePlanFileSegment(proposedPlanTitle(planMarkdown) ?? 'plan')}.md`;
}

export function normalizePlanMarkdownForExport(planMarkdown: string): string {
  return `${planMarkdown.trimEnd()}\n`;
}

const DEFAULT_PROPOSED_PLAN_META: ProposedPlanMeta = {
  title: 'Proposed plan',
  preview: '',
  lineCount: 0,
  charCount: 0,
};

function finiteNumber(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined;
}

export function parseProposedPlanItemMeta(item?: Pick<Item, 'meta'> | null): ProposedPlanItemMeta {
  const raw = parseJsonObject(item?.meta);
  if (!raw) return {};

  const out: ProposedPlanItemMeta = {};
  const implementedAt = finiteNumber(raw.planImplementedAt);
  if (implementedAt !== undefined) out.planImplementedAt = implementedAt;
  if (typeof raw.planImplementedByThreadId === 'string') {
    out.planImplementedByThreadId = raw.planImplementedByThreadId;
  }
  if (typeof raw.planImplementedByItemId === 'string') {
    out.planImplementedByItemId = raw.planImplementedByItemId;
  }

  const rawCounts = raw.planCommentCounts;
  if (rawCounts && typeof rawCounts === 'object' && !Array.isArray(rawCounts)) {
    const countsObj = rawCounts as Record<string, unknown>;
    const counts: NonNullable<ProposedPlanItemMeta['planCommentCounts']> = {};
    const draft = finiteNumber(countsObj.draft);
    const sent = finiteNumber(countsObj.sent);
    const resolved = finiteNumber(countsObj.resolved);
    if (draft !== undefined) counts.draft = draft;
    if (sent !== undefined) counts.sent = sent;
    if (resolved !== undefined) counts.resolved = resolved;
    if (draft !== undefined || sent !== undefined || resolved !== undefined) {
      out.planCommentCounts = counts;
    }
  }
  return out;
}

export function parseProposedPlanPayloadMetaOrNull(
  item?: Pick<Item, 'payloadMeta'> | null,
): ProposedPlanMeta | null {
  const raw = parseJsonObject(item?.payloadMeta);
  if (!raw) return null;

  const out: ProposedPlanMeta = {
    title: typeof raw.title === 'string' && raw.title.length > 0 ? raw.title : DEFAULT_PROPOSED_PLAN_META.title,
    preview: typeof raw.preview === 'string' ? raw.preview : DEFAULT_PROPOSED_PLAN_META.preview,
    lineCount: finiteNumber(raw.lineCount) ?? DEFAULT_PROPOSED_PLAN_META.lineCount,
    charCount: finiteNumber(raw.charCount) ?? DEFAULT_PROPOSED_PLAN_META.charCount,
  };
  if (typeof raw.signature === 'string') out.signature = raw.signature;
  if (typeof raw.previewTruncated === 'boolean') out.previewTruncated = raw.previewTruncated;
  return out;
}

export function parseProposedPlanPayloadMeta(item?: Pick<Item, 'payloadMeta'> | null): ProposedPlanMeta {
  return parseProposedPlanPayloadMetaOrNull(item) ?? { ...DEFAULT_PROPOSED_PLAN_META };
}

export function isProposedPlanPreviewTruncated(meta: ProposedPlanMeta): boolean {
  if (meta.previewTruncated !== undefined) return meta.previewTruncated;
  if (meta.lineCount > COLLAPSED_PLAN_VISIBLE_LINES) return true;
  return meta.preview.trimEnd().endsWith('\n\n...');
}

export function shouldCapProposedPlanBody(meta: ProposedPlanMeta): boolean {
  return meta.charCount > 900 || isProposedPlanPreviewTruncated(meta);
}

export function proposedPlanPayloadVersion(
  item: Pick<Item, 'payloadMeta' | 'payloadId' | 'updatedAt'> | undefined,
  meta: ProposedPlanMeta,
): unknown {
  return meta.signature || item?.payloadMeta || item?.payloadId || item?.updatedAt;
}

// Registry-bound payloadVersion for proposed-plan rows. threadRowUiState
// retains this callback for the entry's whole lifetime, so it must stay
// module scope and derive everything from the current item — capturing a
// card instance's `item`/`meta` props would pin that instance (and its
// detached DOM) until the item is pruned.
export function proposedPlanVersionForItem(item: Item | undefined): unknown {
  return proposedPlanPayloadVersion(item, parseProposedPlanPayloadMeta(item));
}

export function sourceFromProposedPlanItem(threadId: string | null | undefined, item: Item | null | undefined): SourceProposedPlan | null {
  if (!threadId || !item || item.payloadKind !== 'proposed_plan') return null;
  const itemMeta = parseProposedPlanItemMeta(item);
  if (itemMeta.planImplementedAt) return null;
  const payloadMeta = parseProposedPlanPayloadMeta(item);
  return {
    threadId,
    itemId: item.id,
    payloadId: item.payloadId,
    title: payloadMeta.title || 'Proposed plan',
  };
}

export function latestProposedPlanItem(
  threadId: string | null | undefined,
  items: readonly Item[] | null | undefined,
): Item | null {
  if (!threadId) return null;
  let latest: Item | null = null;
  for (const item of items ?? []) {
    if (item.threadId !== threadId) continue;
    if (item.payloadKind !== 'proposed_plan' || !item.payloadId) continue;
    if (!latest || comparePlanItemPosition(item, latest) > 0) {
      latest = item;
    }
  }
  return latest;
}

export function comparePlanItemPosition(a: Item, b: Item): number {
  if (a.turnIndex !== b.turnIndex) return a.turnIndex - b.turnIndex;
  if (a.itemIndex !== b.itemIndex) return a.itemIndex - b.itemIndex;
  return a.updatedAt - b.updatedAt;
}

export function splitProposedPlanMarkdownBlocks(markdown: string): ProposedPlanMarkdownBlock[] {
  const lines = markdown.trimEnd().split(/\r?\n/);
  if (lines.length === 1 && lines[0] === '') return [];

  const blocks: ProposedPlanMarkdownBlock[] = [];
  let blockStart = 0;
  let inFence = false;
  let fenceChar = '';
  let fenceLength = 0;

  function pushBlock(endIndex: number): void {
    while (blockStart <= endIndex && lines[blockStart]?.trim() === '') {
      blockStart += 1;
    }
    while (endIndex >= blockStart && lines[endIndex]?.trim() === '') {
      endIndex -= 1;
    }
    if (blockStart > endIndex) return;
    blocks.push({
      id: `${blockStart + 1}-${endIndex + 1}`,
      markdown: lines.slice(blockStart, endIndex + 1).join('\n'),
      startLine: blockStart + 1,
      endLine: endIndex + 1,
    });
  }

  for (let index = 0; index < lines.length; index += 1) {
    const line = lines[index] ?? '';
    const fence = line.match(/^\s*(`{3,}|~{3,})/);
    if (fence) {
      const marker = fence[1] ?? '';
      if (!inFence) {
        inFence = true;
        fenceChar = marker[0] ?? '';
        fenceLength = marker.length;
      } else if ((marker[0] ?? '') === fenceChar && marker.length >= fenceLength) {
        inFence = false;
      }
      continue;
    }

    if (!inFence && line.trim() === '') {
      pushBlock(index - 1);
      blockStart = index + 1;
    }
  }
  pushBlock(lines.length - 1);
  return blocks;
}
