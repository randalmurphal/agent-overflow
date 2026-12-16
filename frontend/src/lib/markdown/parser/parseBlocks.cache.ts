/**
 * `parseBlocks`' incremental cache: the raw/block arrays it maintains in
 * place, the string-materialization pass that detaches completed blocks from
 * marked's document buffer, and the trailing-block descent record that lets
 * the next append start INSIDE the last block.
 *
 * The cache is opaque to callers: one per Streamdown instance, passed on
 * every call. `parseBlocks.ts` is its only writer.
 */
import { isPartialListMarker, startsWithListItem } from './listMarker';
import { ParseBlockSource } from './parseBlockSource';
import { materializeString } from './provenAppend';
import type { ProvenAppend } from './provenAppend';
import { blockExtensionsOf, isKeptType } from './lexer';
import type { Extension } from './lexer';
import {
    openFenceInfo,
    paragraphAppendSafe,
    sealedLengthOf,
    tableAppendInfo,
    tablePrefixLength
} from './geometry';
import type { BlockToken } from './geometry';
import { alignmentAfter, isAlignmentMarkerBlock } from './extensions/align';
import type { Alignment } from './extensions/align';
export const createParseBlocksCache = (observeLex?: ParseBlocksLexObserver): ParseBlocksCache => ({
    source: new ParseBlockSource(),
    extKey: null,
    aligns: true,
    alignStart: null,
    alignAfter: [],
    raws: [],
    keep: [],
    rawStarts: [],
    blockIndexes: [],
    blockRawIndexes: [],
    blocks: [],
    materializedBlocks: [],
    dirtyBlockStart: 0,
    materializationEnabled: false,
    trailingBlock: null,
    lastBlockAppend: undefined,
    lastPath: 'none',
    generation: 0,
    changedFrom: 0,
    observeLex
});
// The cache mutates in place. A consumer can skip the unchanged prefix
// only when it observed this parse or the one immediately preceding it.
export type BlockRevision = { readonly cache: ParseBlocksCache; readonly generation: number };
export const blockRevision = (cache: ParseBlocksCache): BlockRevision => ({ cache, generation: cache.generation });

export function unchangedRaws(cache: ParseBlocksCache, previous?: BlockRevision): number {
    if (previous?.cache !== cache) return 0;
    if (previous.generation === cache.generation) return cache.raws.length;
    return previous.generation + 1 === cache.generation ? cache.changedFrom : 0;
}

// Spaces and definitions count as raw tokens but have no rendered index.
function renderedLength(cache: ParseBlocksCache, rawLength: number): number {
    for (let i = rawLength - 1; i >= 0; i--) {
        const blockIndex = cache.blockIndexes[i];
        if (blockIndex >= 0) return blockIndex + 1;
    }
    return 0;
}

export function unchangedBlocks(cache: ParseBlocksCache, previous?: BlockRevision): number {
    return renderedLength(cache, unchangedRaws(cache, previous));
}

export const truncateParseBlocksCache = (cache: ParseBlocksCache, rawLength: number): void => {
    const blockLength = renderedLength(cache, rawLength);
    cache.changedFrom = Math.min(cache.changedFrom, rawLength);
    cache.raws.length = rawLength;
    cache.alignAfter.length = rawLength;
    cache.keep.length = rawLength;
    cache.rawStarts.length = rawLength;
    cache.blockIndexes.length = rawLength;
    cache.blockRawIndexes.length = blockLength;
    cache.blocks.length = blockLength;
    cache.dirtyBlockStart = Math.min(cache.dirtyBlockStart, blockLength);
};
export const appendParseBlockRaw = (cache: ParseBlocksCache, raw: string, keep: boolean, start: number): number => {
    const rawIndex = cache.raws.length;
    cache.changedFrom = Math.min(cache.changedFrom, rawIndex);
    cache.rawStarts.push(start);
    cache.raws.push(raw);
    cache.alignAfter.push(alignAfterRaw(cache, raw, rawIndex));
    cache.keep.push(keep);
    if (keep) {
        const blockIndex = cache.blocks.length;
        cache.blockIndexes.push(blockIndex);
        cache.blockRawIndexes.push(rawIndex);
        cache.blocks.push(raw);
        cache.dirtyBlockStart = Math.min(cache.dirtyBlockStart, blockIndex);
    }
    else {
        cache.blockIndexes.push(-1);
    }
    return start + raw.length;
};
export const replaceParseBlockRaw = (cache: ParseBlocksCache, rawIndex: number, raw: string): void => {
    const previous = cache.raws[rawIndex];
    cache.changedFrom = Math.min(cache.changedFrom, rawIndex);
    cache.raws[rawIndex] = raw;
    // Only the trailing raw is replaced, and never a marker's. Even a
    // first-character probe for a marker can flatten a growing fence.
    const blockIndex = cache.blockIndexes[rawIndex];
    if (blockIndex >= 0) {
        cache.blocks[blockIndex] = raw;
        cache.dirtyBlockStart = Math.min(cache.dirtyBlockStart, blockIndex);
    }
    const lengthDelta = raw.length - previous.length;
    for (let i = rawIndex + 1; i < cache.rawStarts.length; i++)
        cache.rawStarts[i] += lengthDelta;
};
const alignAfterRaw = (cache: ParseBlocksCache, raw: string, rawIndex: number): Alignment =>
    cache.aligns ? alignmentAfter(raw, alignmentBefore(cache, rawIndex)) : null;
/** The alignment in force at the end of the last parsed source. */
export const alignmentAtEnd = (cache: ParseBlocksCache): Alignment =>
    alignmentBefore(cache, cache.raws.length);
/** The alignment in force where raw `rawIndex` starts. */
export const alignmentBefore = (cache: ParseBlocksCache, rawIndex: number): Alignment =>
    rawIndex > 0 ? cache.alignAfter[rawIndex - 1] : cache.alignStart;
/**
 * How rendered block `blockIndex` shows: a marker, which renders nothing, or
 * a block aligned by the alignment in force before it.
 */
export const blockAlignment = (cache: ParseBlocksCache, blockIndex: number): Alignment | 'marker' => {
    const rawIndex = cache.blockRawIndexes[blockIndex];
    const before = alignmentBefore(cache, rawIndex);
    if (cache.trailingBlock?.rawIndex === rawIndex)
        return before;
    const block = cache.raws[rawIndex];
    return cache.aligns && isAlignmentMarkerBlock(block, before) ? 'marker' : before;
};
/**
 * Detach every published block from marked's full-document input string.
 *
 * Marked returns token raws as V8 substrings. A long-lived block array then
 * retains one whole historical document for every checkpoint that introduced
 * a block. The prior independent value is reused when parseBlocks reparses its
 * two-block safety suffix unchanged, so each completed block is copied once
 * rather than once per later boundary. Work starts at parseBlocks' dirty
 * suffix instead of rescanning the growing block array.
 *
 * The compact completed renderer enables this after parseBlocks. The volatile
 * renderer disables it: its final blocks are replaced on each append, and
 * copying a growing open block per reveal would be O(n²). Disabling clears the
 * independent history and makes a later re-enable revisit every current block.
 */
export const updateParseBlockStringMaterialization = (cache: ParseBlocksCache, enabled: boolean): void => {
    if (!enabled) {
        if (cache.materializationEnabled) {
            cache.materializedBlocks.length = 0;
            cache.dirtyBlockStart = 0;
            cache.materializationEnabled = false;
        }
        return;
    }
    if (!cache.materializationEnabled) {
        cache.dirtyBlockStart = 0;
        cache.materializationEnabled = true;
    }
    for (let blockIndex = cache.dirtyBlockStart; blockIndex < cache.blocks.length; blockIndex++) {
        const rawIndex = cache.blockRawIndexes[blockIndex];
        const current = cache.blocks[blockIndex];
        const previous = cache.materializedBlocks[blockIndex];
        const raw = previous !== undefined && previous === current
            ? previous
            : materializeString(current);
        cache.raws[rawIndex] = raw;
        cache.blocks[blockIndex] = raw;
        cache.materializedBlocks[blockIndex] = raw;
    }
    cache.materializedBlocks.length = cache.blocks.length;
    cache.dirtyBlockStart = cache.blocks.length;
};
// Only the final rendered block normally changes when bytes append. A partial
// table delimiter or setext underline is the exception: marked can expose that
// marker as its own provisional block, then merge it backward once the line
// becomes valid. Keep the preceding block live only for marker-only tails.
// Ignored space/footnote tokens after the rendered block stay in the same raw
// suffix. This avoids feeding marked an unrelated prior list/table on every
// prose reveal while preserving the backward-merge transition.
const BLANK_LINE_CACHE = /(?:\r\n|\n|\r(?!\n))[ \t]*(?:\r\n|\n|\r)/;

const endsWithLineBreak = (raw: string): boolean => {
    if (raw.length === 0) return false;
    const last = raw.charCodeAt(raw.length - 1);
    return last === 10 || last === 13;
};
const BACKWARD_MERGE_MARKER = /^[|:=_*\- \t\r\n]+$/;
export const trailingBlockMayMergeBackward = (cache: ParseBlocksCache): boolean => {
    for (let i = cache.raws.length - 1; i >= 0; i--) {
        if (!cache.keep[i])
            continue;
        const raw = cache.raws[i];
        if (raw.trim().length > 0 && BACKWARD_MERGE_MARKER.test(raw))
            return true;
        const previous = cache.blocks.at(-2);
        // Until its closing pipe arrives, a row of a headerless table
        // looks like a separate paragraph, even after its first word.
        if (raw[0] === '|' && previous?.[0] === '|')
            return true;
        if (previous && isPartialListMarker(raw) && (startsWithListItem(previous) || isPartialListMarker(previous)))
            return true;
        const start = cache.rawStarts[i];
        // The simple-table extension can provisionally stop at a closing pipe
        // and expose the rest of that same source line as another block. A later
        // pipe merges both. Any kept token beginning mid-line therefore keeps
        // its predecessor live until a newline seals the split.
        return start > 0 && cache.source.charAt(start - 1) !== '\n' && cache.source.charAt(start - 1) !== '\r';
    }
    return false;
};
// A single live block consumes the exact source even when the block
// tokenizer normalized its trailing space. Simple tables are excluded:
// another pipe on the same line can split a row into multiple blocks.
export function canExtendIsolatedBlock(cache: ParseBlocksCache, extensions?: Extension[]): boolean {
    const t = cache.trailingBlock;
    if (!t || t.rawIndex !== 0 || cache.extKey !== null) return false;
    if (extensions && blockExtensionsOf(extensions) !== null) return false;
    switch (t.kind) {
        case 'paragraph':
        case 'line-block':
        case 'list-line':
            return true;
        case 'list':
            return !/[\r\n]$/.test(t.tail);
        case 'fence':
            // A partial closer can still end the fence on the same line.
            return t.state.phase === 'invalid';
        default:
            return false;
    }
}

export function rowSuffix(source: string, raw: string, start: number): { tail: string; exact: boolean } {
    const tail = source.slice(start);
    return { tail, exact: tail === raw.slice(start) };
}

// The tokens cover the source from tokensOffset to the end. After
// descending into a list, the first one only covers its open items.
// Carry the earlier items forward without re-reading them.
export const updateTrailingBlockRecord = (
    cache: ParseBlocksCache,
    tokens: readonly BlockToken[],
    tokensOffset: number,
    rawIndex: number,
    previous?: { sealedPrefix: string; source: string }
): void => {
    for (let i = tokens.length - 1; i >= 0; i--) {
        const token = tokens[i];
        if (token.raw.length === 0)
            continue;
        // A trailing omitted token still owns source bytes. In particular, a
        // blank-line `space` token means the next append starts a new block;
        // descending into the preceding rendered block would splice content
        // across that separator. Footnote definitions are source-owning too.
        if (!isKeptType(token.type)) {
            cache.trailingBlock = null;
            return;
        }
        const prior = i === 0 ? previous : undefined;
        let blockStart = tokensOffset;
        for (let j = 0; j < i; j++)
            blockStart += tokens[j].raw.length;
        const sealed = token.type === 'list' ? sealedLengthOf(token) : 0;
        if (token.type === 'list' && (sealed > 0 || prior)) {
            const prefix = prior?.sealedPrefix ?? '';
            const source = prior?.source ?? cache.source.slice(blockStart);
            cache.trailingBlock = {
                kind: 'list',
                rawIndex: rawIndex + i,
                blockStart: blockStart - prefix.length,
                sealedPrefix: prefix + source.slice(0, sealed),
                ...rowSuffix(source, token.raw, sealed)
            };
            return;
        }
        if (token.type === 'table' && !prior) {
            const info = tableAppendInfo(token, token.raw);
            if (info) {
                const source = cache.source.slice(blockStart);
                cache.trailingBlock = {
                    kind: 'table',
                    rawIndex: rawIndex + i,
                    blockStart,
                    header: materializeString(source.slice(0, info.prefixLen)),
                    sealedPrefix: source.slice(0, info.lastRowStart),
                    ...rowSuffix(source, token.raw, info.lastRowStart)
                };
                return;
            }
            const prefixLen = tablePrefixLength(token, token.raw);
            if (prefixLen !== null) {
                cache.trailingBlock = {
                    kind: 'table-line',
                    rawIndex: rawIndex + i,
                    blockStart,
                    prefixLen,
                    endsWithNewline: endsWithLineBreak(token.raw),
                    hasBlankLine: BLANK_LINE_CACHE.test(token.raw)
                };
                return;
            }
        }
        if (token.type === 'code' && !prior) {
            const fence = openFenceInfo(token.raw);
            if (fence) {
                cache.trailingBlock = {
                    kind: 'fence',
                    rawIndex: rawIndex + i,
                    blockStart,
                    char: fence.char,
                    length: fence.length,
                    state: fence.state
                };
                return;
            }
        }
        const startsOnLine = blockStart === 0 ||
            cache.source.charAt(blockStart - 1) === '\n' ||
            cache.source.charAt(blockStart - 1) === '\r';
        if (token.type === 'paragraph' &&
            !prior &&
            startsOnLine &&
            paragraphAppendSafe(token.raw)) {
            cache.trailingBlock = {
                kind: 'paragraph',
                rawIndex: rawIndex + i,
                blockStart,
                endsWithNewline: false
            };
            return;
        }
        if (!prior &&
            startsOnLine &&
            !/[\r\n]/.test(token.raw) &&
            (token.type === 'heading' || token.type === 'blockquote')) {
            cache.trailingBlock = {
                kind: 'line-block',
                rawIndex: rawIndex + i,
                blockStart,
                endsWithNewline: false
            };
            return;
        }
        if (token.type === 'list' &&
            !prior &&
            startsOnLine) {
            const sourceEnd = blockStart + token.raw.length - 1;
            const sourceEndChar = cache.source.charAt(sourceEnd);
            const normalized = token.raw.endsWith('\n') &&
                (sourceEndChar === ' ' || sourceEndChar === '\t') &&
                !/[\r\n]/.test(token.raw.slice(0, -1));
            if (!/[\r\n]/.test(token.raw) || normalized) {
                cache.trailingBlock = {
                    kind: 'list-line',
                    rawIndex: rawIndex + i,
                    blockStart,
                    normalized,
                    startsWithListItem: startsWithListItem(token.raw)
                };
                return;
            }
        }
        cache.trailingBlock = null;
        return;
    }
    cache.trailingBlock = null;
};

export type ParseBlocksLexPath = 'full' | 'append-tail' | 'list-descent' | 'table-descent';
export type ParseBlocksLexObserver = (path: ParseBlocksLexPath, inputLength: number, source: string) => void;

/** Only the last row/item can change. Its token raw may end in a
 * normalized newline where the exact source window has a space. */
export type TrailingRows = {
    rawIndex: number;
    blockStart: number;
    sealedPrefix: string;
    tail: string;
    exact: boolean;
} & ({ kind: 'list' } | { kind: 'table'; header: string });
/**
 * Opaque incremental state for `parseBlocks`. Create one per Streamdown
 * instance (or per simulated stream) and pass it on every call: append-only
 * content updates then re-lex only the last couple of blocks instead of the
 * whole document. Any non-append update falls back to a full parse.
 */
export type ParseBlocksCache = {
    /** Canonical source and the exact suffix available to the next parse. */
    source: ParseBlockSource;
    /** block-level custom extensions used to build the cached block boundaries */
    extKey: Extension[] | null;
    /** whether `[center]` markers align: false under a forge's grammar
     * (`usesChatGrammar`) */
    aligns: boolean;
    /** the alignment in force at offset 0 (extensions/align.ts) */
    alignStart: Alignment;
    /** parallel to raws: the alignment in force after each token */
    alignAfter: Alignment[];
    /** every block token's raw (including space/footnote tokens) in document order */
    raws: string[];
    /** parallel to raws: whether the token is part of the rendered block list */
    keep: boolean[];
    /** parallel to raws: source offset where the token starts */
    rawStarts: number[];
    /** parallel to raws: rendered block index, or -1 for an omitted token */
    blockIndexes: number[];
    /** parallel to blocks: raw-token index that owns each rendered block */
    blockRawIndexes: number[];
    /** cache-owned live rendered-block array, updated in place on each call */
    blocks: string[];
    /** last independent value published at each rendered block index */
    materializedBlocks: string[];
    /** first rendered block changed since the last materialization pass */
    dirtyBlockStart: number;
    /** whether independent completed-block strings are currently retained */
    materializationEnabled: boolean;
    /** descent record when the last rendered block has append-safe internal geometry */
    trailingBlock: TrailingRows | {
        kind: 'table-line';
        rawIndex: number;
        blockStart: number;
        prefixLen: number;
        endsWithNewline: boolean;
        hasBlankLine: boolean;
    } | {
        kind: 'fence';
        rawIndex: number;
        blockStart: number;
        char: '`' | '~';
        length: number;
        state: {
            phase: 'leading' | 'run' | 'trailing' | 'invalid';
            indent: number;
            run: number;
            lineStart: number;
        };
    } | {
        kind: 'paragraph';
        rawIndex: number;
        blockStart: number;
        endsWithNewline: boolean;
    } | {
        kind: 'line-block';
        rawIndex: number;
        blockStart: number;
        endsWithNewline: boolean;
    } | {
        kind: 'list-line';
        rawIndex: number;
        blockStart: number;
        normalized: boolean;
        startsWithListItem: boolean;
    } | null;
    /** proven append applied to the last rendered block by the latest call */
    lastBlockAppend?: ProvenAppend;
    /** counts parses; with `changedFrom`, what changed since a given one */
    generation: number;
    /** the first raw index the latest parse changed: every raw before it is
     * the previous parse's, unchanged; `raws.length` when none changed */
    changedFrom: number;
    /** debug breadcrumb for the latest parseBlocks path */
    lastPath: 'none' | 'unchanged' | 'full' | 'initial-boundary' | 'append-tail' | 'paragraph-append' | 'line-block-append' | 'list-line-append' | 'table-line-append' | 'list-descent' | 'table-descent' | 'fence-append';
    /** optional diagnostic observer invoked for each marked block-lexer call */
    observeLex?: ParseBlocksLexObserver;
};
