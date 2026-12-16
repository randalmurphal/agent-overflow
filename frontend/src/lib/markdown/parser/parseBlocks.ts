/**
 * Document -> outer block boundaries, incrementally.
 *
 * `parseBlocks` splits one markdown document into the raw strings each
 * rendered block owns. It is called once per Streamdown evaluation, so the
 * whole design is about NOT re-lexing sealed prefix on every streamed word:
 * a proven append re-lexes only the tail, and a trailing-block descent
 * record (`parseBlocks.cache.ts`) lets that tail start inside the last
 * list, table or open fence. Every guard falls back to a full lex, so
 * correctness never depends on a fast path.
 */
import { Lexer } from './engine';
import {
    DEFAULT_BLOCK_OPTIONS,
    blockExtensionsOf,
    getBlockOptions,
    isKeptType,
    sameExtensionSequence,
    usesChatGrammar
} from './lexer';
import type { Extension } from './lexer';
import type { Alignment } from './extensions/align';
import { createProvenAppend } from './provenAppend';
import type { ProvenAppend } from './provenAppend';
import {
    lastLineStartOf,
    openFenceInfo,
    paragraphAppendSafe,
    scanFenceBody
} from './geometry';
import type { BlockToken } from './geometry';
import {
    appendParseBlockRaw,
    replaceParseBlockRaw,
    rowSuffix,
    trailingBlockMayMergeBackward,
    alignmentBefore,
    truncateParseBlocksCache,
    updateTrailingBlockRecord
} from './parseBlocks.cache';
import type { ParseBlocksCache, ParseBlocksLexPath, TrailingRows } from './parseBlocks.cache';
import { parseListSource } from './extensions/list';
import { startsWithListItem } from './listMarker';
import { parseTableBlockSource } from './extensions/tableSource';
import { parseBlockquoteSource } from './extensions/blockquoteSource';
const BLANK_BLOCK = /^\s+$/;
const INITIAL_HEADING = /^ {0,3}#{1,6}(?:[ \t]+|$)/;
// Seeds a boundary without a Lexer, so only where no alignment is in force:
// its list geometry does not stop at a closer.
const initialBlockToken = (markdown: string, extensions: Extension[], alignStart: Alignment): BlockToken | null => {
    if (alignStart !== null || extensions.some(({ level, applyInBlockParsing }) => level === 'block' && applyInBlockParsing))
        return null;
    const list = parseListSource(markdown, DEFAULT_BLOCK_OPTIONS, true);
    // A partial match already owns the first block. A later tokenizer
    // matching the whole input cannot override that boundary.
    if (list)
        return list.raw === markdown ? list : null;
    const table = parseTableBlockSource(markdown);
    if (table?.raw === markdown)
        return { type: 'table', ...table };
    const blockquote = parseBlockquoteSource(markdown);
    if (blockquote === markdown)
        return { type: 'blockquote', raw: markdown };
    const fence = openFenceInfo(markdown);
    if (fence)
        return { type: 'code', raw: markdown };
    if (!/[\r\n]/.test(markdown)) {
        if (paragraphAppendSafe(markdown))
            return { type: 'paragraph', raw: markdown };
        if (INITIAL_HEADING.test(markdown))
            return { type: 'heading', raw: markdown };
    }
    return null;
};
const blockTokensOf = (
    markdown: string,
    extensions: Extension[],
    cache: ParseBlocksCache | undefined,
    path: ParseBlocksLexPath,
    align: Alignment
): BlockToken[] => {
    cache?.observeLex?.(path, markdown.length, markdown);
    const lexer = new Lexer(getBlockOptions(extensions));
    lexer.align = align;
    return lexer.blockTokens(markdown, []);
};
// Compare only the re-lexed suffix. A normal row append then neither
// slices nor compares the growing block. If a final space was normalized
// we need the exact source prefix and cannot publish an append proof.
function replaceRowTail(cache: ParseBlocksCache, rows: TrailingRows, delta: string, source: string, raw: string): void {
    if (rows.exact && source === raw) {
        const append = createProvenAppend(cache.raws[rows.rawIndex], delta);
        replaceParseBlockRaw(cache, rows.rawIndex, append.next);
        cache.lastBlockAppend = append;
    }
    else {
        replaceParseBlockRaw(cache, rows.rawIndex, rows.sealedPrefix + raw);
    }
}

/** `alignStart` is the alignment in force before `markdown` (a volatile
 * tail inside an open `[center]` block). */
export const parseBlocks = (
    markdown: string,
    extensions: Extension[] = [],
    cache?: ParseBlocksCache,
    provenAppend?: ProvenAppend,
    alignStart: Alignment = null
): string[] => {
    const blocks = parseBlocksCached(markdown, extensions, cache, provenAppend, alignStart);
    if (cache) {
        // Appending inside an established block cannot advance its source
        // boundary. In particular, never inspect a growing fence per reveal.
        switch (cache.lastPath) {
            case 'unchanged':
            case 'paragraph-append':
            case 'line-block-append':
            case 'list-line-append':
            case 'table-line-append':
            case 'fence-append':
                return blocks;
        }
        if (cache.trailingBlock?.kind === 'list' || cache.trailingBlock?.kind === 'table') {
            // Closing a list or table can reparse the entire block. Keep it
            // available independently of the full document, just as for prose.
            cache.source.retainFrom(Math.max(0, cache.trailingBlock.blockStart - 1));
        } else if (cache.blockRawIndexes.length > 0) {
            // Backward-merging markers need two rendered blocks plus the byte
            // preceding them. All intervening omitted source stays exact too.
            const slack = trailingBlockMayMergeBackward(cache) ? 2 : 1;
            const rawIndex = cache.blockRawIndexes[Math.max(0, cache.blockRawIndexes.length - slack)];
            cache.source.retainFrom(Math.max(0, cache.rawStarts[rawIndex] - 1));
        }
    }
    return blocks;
};
const parseBlocksCached = (
    markdown: string,
    extensions: Extension[] = [],
    cache: ParseBlocksCache | undefined,
    provenAppend: ProvenAppend | undefined,
    alignStart: Alignment
): string[] => {
    const blockExtensions = blockExtensionsOf(extensions);
    // Check the old grammar before changing the cache. A boundary can
    // change alignment and empty the tail in the same update. Clearing
    // the old source first would publish that change as "unchanged".
    // Inline extensions affect only the subsequent render lex.
    const sameGrammar = cache && cache.alignStart === alignStart && sameExtensionSequence(cache.extKey, blockExtensions);
    const previous = cache?.source.content ?? '';
    if (cache) {
        cache.lastBlockAppend = undefined;
        if (sameGrammar && markdown === previous) {
            cache.lastPath = 'unchanged';
            return cache.blocks;
        }
        cache.alignStart = alignStart;
        cache.aligns = usesChatGrammar(extensions);
        cache.generation++;
        cache.changedFrom = cache.raws.length;
    }
    // No sealed boundary holds while an extension that reopens sealed blocks
    // takes part: every update is a full parse.
    const appendDelta = sameGrammar && !blockExtensions?.some(({ reopensSealedBlocks }) => reopensSealedBlocks)
        ? cache.source.append(markdown, provenAppend)
        : null;
    // A lone dash after a CRLF separator can temporarily make the blank
    // line its own paragraph. As the line grows it can rejoin the block
    // before it, invalidating both the last-block and the two-block cut.
    if (cache && appendDelta !== null && !BLANK_BLOCK.test(cache.blocks.at(-2) ?? '')) {
        // Trailing-block descent: when the last rendered block is a list or a
        // table, the block-level tail re-lex below still costs the WHOLE
        // block on every chunk (one list/table = one block token). The
        // record lets the append start inside the block instead — at the
        // list's last item, or at the table's last row (with the header
        // replayed for alignment context). Open fences track their closer
        // candidate without lexing. A mismatch falls through to the
        // standard append path.
        const t = cache.trailingBlock;
        if (t && t.rawIndex < cache.raws.length) {
            const blockStart = cache.rawStarts[t.rawIndex];
            const priorRaw = cache.raws[t.rawIndex];
            if ((t.kind === 'paragraph' || t.kind === 'line-block') &&
                blockStart === t.blockStart &&
                (blockStart === 0 || cache.source.charAt(blockStart - 1) === '\n' || cache.source.charAt(blockStart - 1) === '\r') &&
                !t.endsWithNewline &&
                !/[\r\n]/.test(appendDelta) &&
                !extensions.some(({ level, applyInBlockParsing }) => level === 'block' && applyInBlockParsing)) {
                const blockAppend = createProvenAppend(priorRaw, appendDelta);
                replaceParseBlockRaw(cache, t.rawIndex, blockAppend.next);
                cache.lastBlockAppend = blockAppend;
                cache.lastPath = t.kind === 'paragraph' ? 'paragraph-append' : 'line-block-append';
                return cache.blocks;
            }
            // The delta extends the table's last line, or after a row's line
            // ending starts the next row. The table grammar admits no blank
            // line, so one in the raw is the tokenizer's trailing blank
            // line: what follows it opens a new block.
            if (t.kind === 'table-line' &&
                blockStart === t.blockStart &&
                priorRaw.length >= t.prefixLen &&
                !/[\r\n]/.test(appendDelta) &&
                !t.hasBlankLine &&
                (!t.endsWithNewline || /^ {0,3}\|/.test(appendDelta)) &&
                !extensions.some(({ level, applyInBlockParsing }) => level === 'block' && applyInBlockParsing)) {
                const blockAppend = createProvenAppend(priorRaw, appendDelta);
                replaceParseBlockRaw(cache, t.rawIndex, blockAppend.next);
                if (appendDelta.length > 0) t.endsWithNewline = false;
                cache.lastBlockAppend = blockAppend;
                cache.lastPath = 'table-line-append';
                return cache.blocks;
            }
            if (t.kind === 'list-line' &&
                blockStart === t.blockStart &&
                (blockStart === 0 || cache.source.charAt(blockStart - 1) === '\n' || cache.source.charAt(blockStart - 1) === '\r') &&
                !/[\r\n]/.test(appendDelta) &&
                !extensions.some(({ level, applyInBlockParsing }) => level === 'block' && applyInBlockParsing)) {
                let trailingWhitespace = 0;
                for (let i = appendDelta.length - 1; i >= 0; i--) {
                    if (appendDelta[i] !== ' ' && appendDelta[i] !== '\t')
                        break;
                    trailingWhitespace++;
                }
                const priorSourceWhitespace = t.normalized
                    ? cache.source.charAt(blockStart + priorRaw.length - 1)
                    : '';
                const combinedTrailingWhitespace = trailingWhitespace === appendDelta.length
                    ? trailingWhitespace + (t.normalized ? 1 : 0)
                    : trailingWhitespace;
                const appended = t.normalized
                    ? priorRaw.slice(0, -1) + priorSourceWhitespace + appendDelta
                    : priorRaw + appendDelta;
                // A lone marker is an empty item; text right after it makes
                // the line a paragraph.
                const hasListItem = (!t.normalized && t.startsWithListItem) ||
                    startsWithListItem(appended);
                if (combinedTrailingWhitespace <= 1 && hasListItem) {
                    const blockAppend = createProvenAppend(priorRaw, appendDelta);
                    let nextRaw = t.normalized ? appended : blockAppend.next;
                    const normalized = combinedTrailingWhitespace === 1;
                    if (normalized) {
                        // Marked's built-in block list parser normalizes one
                        // trailing space/tab into a newline. Two or more are
                        // length-changing and take the lexer fallback above.
                        nextRaw = nextRaw.slice(0, -1) + '\n';
                    }
                    replaceParseBlockRaw(cache, t.rawIndex, nextRaw);
                    if (!t.normalized && !normalized && nextRaw === blockAppend.next)
                        cache.lastBlockAppend = blockAppend;
                    t.normalized = normalized;
                    t.startsWithListItem = true;
                    cache.lastPath = 'list-line-append';
                    return cache.blocks;
                }
            }
            if (t.kind === 'fence' && blockStart === t.blockStart) {
                const scan = scanFenceBody(
                    appendDelta,
                    0,
                    t.char,
                    t.length,
                    t.state,
                    priorRaw.length
                );
                if (!scan.closed) {
                    const blockAppend = createProvenAppend(priorRaw, appendDelta);
                    replaceParseBlockRaw(cache, t.rawIndex, blockAppend.next);
                    t.state = scan.state;
                    cache.lastBlockAppend = blockAppend;
                    cache.lastPath = 'fence-append';
                    return cache.blocks;
                }
            }
            else if (t.kind === 'list' && blockStart === t.blockStart) {
                const tailStart = t.blockStart + t.sealedPrefix.length;
                const source = t.tail + appendDelta;
                const items = blockTokensOf(source, extensions, cache, 'list-descent', alignmentBefore(cache, t.rawIndex));
                const first = items[0];
                let length = 0;
                for (const token of items)
                    length += token.raw.length;
                if (first?.type === 'list' && tailStart + length === markdown.length) {
                    replaceRowTail(cache, t, appendDelta, source, first.raw);
                    let start = tailStart + first.raw.length;
                    for (let i = 1; i < items.length; i++) {
                        const token = items[i];
                        start = appendParseBlockRaw(cache, token.raw, isKeptType(token.type), start);
                    }
                    updateTrailingBlockRecord(cache, items, tailStart, t.rawIndex, { sealedPrefix: t.sealedPrefix, source });
                    cache.lastPath = 'list-descent';
                    return cache.blocks;
                }
            }
            else if (t.kind === 'table' && blockStart === t.blockStart) {
                // Table boundaries depend on the header and the open row.
                // A second token or a shorter match means the table ended.
                const source = t.tail + appendDelta;
                const mini = t.header + source;
                const tokens = blockTokensOf(mini, extensions, cache, 'table-descent', alignmentBefore(cache, t.rawIndex));
                const table = tokens[0];
                if (tokens.length === 1 && table.type === 'table' && table.raw.length === mini.length) {
                    const tail = table.raw.slice(t.header.length);
                    replaceRowTail(cache, t, appendDelta, source, tail);
                    const advance = lastLineStartOf(tail);
                    if (advance) t.sealedPrefix += source.slice(0, advance);
                    Object.assign(t, rowSuffix(source, tail, advance));
                    cache.lastPath = 'table-descent';
                    return cache.blocks;
                }
            }
        }
        // Append-only update: seal everything except the last SEAL_SLACK rendered
        // blocks and re-lex only the tail. Token raws can normalize whitespace,
        // so verify that the lengths still match before trusting offsets.
        const sealSlack = trailingBlockMayMergeBackward(cache) ? 2 : 1;
        let cut = cache.raws.length;
        let liveBlocks = 0;
        while (cut > 0 && liveBlocks < sealSlack) {
            cut--;
            if (cache.keep[cut])
                liveBlocks++;
        }
        const offset = cut < cache.rawStarts.length
            ? cache.rawStarts[cut]
            : previous.length;
        const tailTokens = blockTokensOf(cache.source.slice(offset), extensions, cache, 'append-tail', alignmentBefore(cache, cut));
        let tailLength = 0;
        for (const token of tailTokens)
            tailLength += token.raw.length;
        // Contiguity guard: if the lexer normalized the tail (so raws no longer
        // reconstruct the input), the offsets cannot be trusted — full reparse.
        if (offset + tailLength === markdown.length) {
            truncateParseBlocksCache(cache, cut);
            let rawStart = offset;
            for (const token of tailTokens) {
                rawStart = appendParseBlockRaw(
                    cache,
                    token.raw,
                    isKeptType(token.type),
                    rawStart
                );
            }
            updateTrailingBlockRecord(cache, tailTokens, offset, cut);
            cache.lastPath = 'append-tail';
            return cache.blocks;
        }
    }
    // A fresh one-line tail normally starts as prose, a heading, or a quote.
    // Its outer raw boundary is the whole source regardless of later inline
    // tokenization. Seed that boundary directly; the first newline falls into
    // the normal append lexer and can still reinterpret setext/list/table
    // transitions. This avoids constructing a Lexer for every newly committed
    // streaming block.
    if (cache && cache.raws.length === 0 && previous.length === 0) {
        const token = initialBlockToken(markdown, extensions, alignStart);
        if (token) {
            appendParseBlockRaw(cache, token.raw, true, 0);
            cache.source.reset(markdown);
            updateTrailingBlockRecord(cache, [token], 0, 0);
            cache.lastPath = 'initial-boundary';
            cache.extKey = blockExtensions;
            return cache.blocks;
        }
    }
    // Full parse (first call, non-append update, or contiguity fallback).
    const tokens = blockTokensOf(markdown, extensions, cache, 'full', alignStart);
    if (cache) {
        truncateParseBlocksCache(cache, 0);
        let total = 0;
        for (const token of tokens) {
            const keep = isKeptType(token.type);
            total = appendParseBlockRaw(cache, token.raw, keep, total);
        }
        cache.source.reset(markdown, total);
        if (total > 0 && total === markdown.length) {
            updateTrailingBlockRecord(cache, tokens, 0, 0);
        }
        else {
            cache.trailingBlock = null;
        }
        cache.lastPath = 'full';
        cache.extKey = blockExtensions;
        return cache.blocks;
    }
    const blocks: string[] = [];
    for (const token of tokens) {
        if (isKeptType(token.type))
            blocks.push(token.raw);
    }
    return blocks;
};
