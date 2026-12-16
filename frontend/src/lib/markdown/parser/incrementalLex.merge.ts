/**
 * The append merges: how a tail-only re-lex is spliced back onto sealed,
 * reference-identical tokens for the two shapes that are one block token but
 * many independently-parsed units — lists (items) and tables (source rows) —
 * plus the position-matched token reuse both rely on.
 *
 * Every function here returns null rather than guessing. A null is a full
 * re-lex in `incrementalLex.ts`, which is always correct.
 */
import { Lexer } from './engine';
import { getLexOptions, lexCapture } from './lexer';
import { installDocumentScope } from './documentScope';
import type { Extension } from './lexer';
import { lastLineStartOf, sealedLengthOf, tableAppendInfo } from './geometry';
import { parseIncompleteMarkdown } from './incompleteMarkdown';
import type { IncrementalLexCache, ListTail, TableTail } from './incrementalLex.cache';
import { tokenizeListItemContent } from './extensions/list';
import type { ListItemToken, ListToken } from './extensions/list';
import { maySpanPreviousRow, tokenizeTableTail } from './extensions/table';
import type { TableToken } from './engine/table';
// Marked recreates every token object on a fallback lex. Svelte then treats
// those fresh objects as changed each-items and re-runs the nested branch tree,
// even when all but the trailing inline token are byte-identical. Reuse only
// position-matched tokens whose complete observable shape is equal. Unknown
// extension fields are compared too. Any object-valued field other than
// `tokens` keeps the new token rather than assuming an extension contract.
const sameTokenFields = (previous: TokenRecord, next: TokenRecord): boolean => {
    let previousCount = 0;
    let nextCount = 0;
    for (const key in previous) {
        if (Object.hasOwn(previous, key))
            previousCount++;
    }
    for (const key in next) {
        if (!Object.hasOwn(next, key))
            continue;
        nextCount++;
        if (key === 'tokens')
            continue;
        if (!Object.hasOwn(previous, key) || !Object.is(previous[key], next[key]))
            return false;
    }
    return previousCount === nextCount && previous.tokens === next.tokens;
};
const reuseToken = <T extends ReusableToken>(prior: T, next: T): T => {
    if (prior.type !== next.type)
        return next;
    if (isReusableTokenArray(prior.tokens) && isReusableTokenArray(next.tokens))
        next.tokens = reuseUnchangedTokens(prior.tokens, next.tokens);
    return sameTokenFields(prior as TokenRecord, next as TokenRecord) ? prior : next;
};

export const reuseUnchangedTokens = <T extends ReusableToken>(previous: T[], next: T[]): T[] => {
    let allReused = previous.length === next.length;
    for (let index = 0; index < next.length; index++) {
        const prior = previous[index];
        if (!prior || !next[index]) {
            allReused = false;
            continue;
        }
        next[index] = reuseToken(prior, next[index]);
        if (next[index] !== prior)
            allReused = false;
    }
    return allReused ? previous : next;
};

// Both appends replace one open item with one or more new items. Compare
// just that item and copy the sealed references at most once.
const replaceTail = <T extends ReusableToken>(previous: T[], next: T[]): T[] => {
    const index = previous.length - 1;
    const first = reuseToken(previous[index], next[0]);
    if (next.length === 1 && first === previous[index])
        return previous;
    const result = previous.slice();
    result[index] = first;
    for (let i = 1; i < next.length; i++)
        result.push(next[i]);
    return result;
};

// Does this slice DECLARE any definitions — reference links or footnotes?
// Link defs: block-only pass (they register during block tokenization),
// gated behind a cheap substring probe so def-free tails — nearly all of
// them — never pay it. Footnote defs: a textual line test, because the
// hazard is not the def itself but the maps: a still-streaming def line
// tokenizes as a REF until its colon arrives, hijacking the shared
// refs-map slot, so the def's later in-place mutation lands on that
// discarded transient token instead of the sealed ref. Bailing every
// tick the def sits in the tail keeps sealed refs refreshed by full
// lexes instead (a fence line shaped like a def only costs a fallback).
const FOOTNOTE_DEF_LINE = /(^|\n)[ \t]*\[\^[^\]\n]+\]:/;
const declaresDefs = (src: string, extensions: Extension[]): boolean => {
    if (!src.includes(']:'))
        return false;
    if (FOOTNOTE_DEF_LINE.test(src))
        return true;
    const lexer = new Lexer(getLexOptions(extensions));
    lexer.blockTokens(src, []);
    for (const _ in lexer.tokens.links)
        return true;
    return false;
};
// Mirror of finalizeList's loose branch for standalone-lexed tail items:
// paragraph-wrapped block tokens per item, then the inline pass the outer
// lex() would have run over its queue — seeded like the merge lexer so
// reflinks and footnotes inside loosened items resolve identically. Item
// content goes through markedList's tokenizeListItemContent, the same
// chokepoint finalizeList uses, so the marker-line indented-code rewrite
// cannot depend on which path re-tokenized the item.
const loosenTailItems = (items: ListItemToken[], extensions: Extension[], cache: RowContext): void => {
    const lexer = new Lexer(getLexOptions(extensions));
    installDocumentScope(lexer, cache.scope);
    if (cache.links)
        Object.assign(lexer.tokens.links, cache.links);
    if (cache.footnotes)
        lexer.footnotes = cache.footnotes;
    for (const item of items) {
        item.loose = true;
        tokenizeListItemContent(lexer, item, true);
    }
    // Draining the queue here is what the outer `lex()` would have done for
    // these standalone-lexed items.
    const queue = lexer.inlineQueue;
    for (let i = 0; i < queue.length; i++) {
        const next = queue[i];
        lexer.inlineTokens(next.src, next.tokens);
    }
    addReads(cache, lexer.documentReads);
};
// The keys a tail lex read join the block's, which its cached tokens now hold.
const addReads = (cache: RowContext, reads: Set<string> | null): void => {
    if (!reads || !cache.reads)
        return;
    for (const key of reads)
        cache.reads.add(key);
};

// Measure only the new items, once, when they leave the open tail. A
// completion that changed a sealed line invalidates its source offsets.
export const listTail = (
    token: ListToken,
    source: string,
    completed: string,
    prefix = ''
): ListTail | null => {
    const advance = sealedLengthOf(token);
    if ((advance === 0 && !prefix) || advance >= source.length)
        return null;
    if (advance && completed !== source && !completed.startsWith(source.slice(0, advance)))
        return null;
    return {
        kind: 'list',
        token,
        sealedPrefix: advance ? prefix + source.slice(0, advance) : prefix,
        tailSrc: source.slice(advance)
    };
};

type RowContext = Pick<IncrementalLexCache, 'scope' | 'reads' | 'links' | 'footnotes'>;

export function mergeRows(
    tail: ListTail | TableTail,
    base: string,
    delta: string,
    extensions: Extension[],
    complete: ((markdown: string) => string) | null,
    context: RowContext
): ListTail | TableTail | null {
    return tail.kind === 'table'
        ? mergeTrailingTable(tail, base, delta, extensions, complete, context)
        : mergeTrailingList(tail, delta, extensions, complete, context);
}

const mergeTrailingList = (
    append: ListTail,
    appendDelta: string,
    extensions: Extension[],
    complete: ((markdown: string) => string) | null,
    cache: RowContext
): ListTail | null => {
    const { token: cachedList, sealedPrefix } = append;
    const tailSrc = append.tailSrc + appendDelta;
    const completedTail = complete ? complete(tailSrc) : tailSrc;
    if (declaresDefs(completedTail, extensions))
        return null;
    const result = lexCapture(completedTail, extensions, cache.links, cache.footnotes, cache.scope);
    addReads(cache, result.reads);
    const tailTokens = result.tokens;
    if (tailTokens.length !== 1)
        return null;
    const tail = tailTokens[0];
    if (tail.type !== 'list' ||
        tail.ordered !== cachedList.ordered ||
        tail.listType !== cachedList.listType ||
        tail.tokens.length === 0)
        return null;
    // Tight → loose flip: a list-global rendering change; one full re-lex.
    if (tail.loose && !cachedList.loose)
        return null;
    if (cachedList.loose && !tail.loose)
        loosenTailItems(tail.tokens, extensions, cache);
    // A footnote first tokenized by this tail lex must stay reachable by
    // later ticks (its ref seals; a def arriving afterwards mutates it
    // through these maps). No links carry: the tail declared none.
    if (result.footnotes)
        cache.footnotes = result.footnotes;
    const next = listTail(tail, tailSrc, completedTail, sealedPrefix);
    if (!next)
        return null;
    next.token = {
        ...cachedList,
        raw: sealedPrefix + tail.raw,
        tokens: replaceTail(cachedList.tokens, tail.tokens)
    };
    return next;
};

export const beginTableAppend = (table: TableToken, source: string): TableTail | null => {
    const info = tableAppendInfo(table, source);
    if (!info)
        return null;
    // A provisional rowspan can disappear on the next character. Its
    // mutation of a previous row would already be in the cached tokens.
    const lastRow = source.slice(info.lastRowStart);
    if (maySpanPreviousRow(lastRow))
        return null;
    return {
        kind: 'table',
        token: table,
        header: source.slice(0, info.prefixLen),
        sealedPrefix: source.slice(0, info.lastRowStart),
        lastRow
    };
};

// The table analog: sealed rows are every body row before the last SOURCE
// LINE of the cached document. Without rowspan a row's parse depends only
// on the header (alignment, column count) — the mini-document replays the
// header bytes verbatim over the volatile rows, and its tbody splices
// onto the reference-identical sealed rows. Reference-link definitions
// cannot occur INSIDE a table (a def-shaped line parses as a row), so no
// def machinery here; footnote refs in cells resolve through the shared
// maps exactly as sealed-row reuse requires (a late definition mutates
// the sealed ref token in place).
const mergeTrailingTable = (
    append: TableTail,
    base: string,
    appendDelta: string,
    extensions: Extension[],
    complete: ((markdown: string) => string) | null,
    cache: RowContext
): TableTail | null => {
    const cachedTable = append.token;
    const volatileSrc = append.lastRow + appendDelta;
    const miniSrc = append.header + volatileSrc;
    const completedMini = complete ? complete(miniSrc) : miniSrc;
    const advance = lastLineStartOf(volatileSrc);
    let raw = base;
    if (completedMini !== miniSrc) {
        // A partial link can change the rendered row on every tick. Only
        // accept a completion confined to that row. The next tick must
        // extend the original source, without any synthetic closing text.
        const start = append.header.length + advance;
        if (complete !== parseIncompleteMarkdown || completedMini.length <= start ||
            completedMini.lastIndexOf('\n') !== start - 1 ||
            !completedMini.startsWith(miniSrc.slice(0, start)))
            return null;
        raw = append.sealedPrefix + completedMini.slice(append.header.length);
    }
    const cachedHead = Array.isArray(cachedTable.tokens) ? cachedTable.tokens[0] : null;
    const cachedBody = Array.isArray(cachedTable.tokens) ? cachedTable.tokens[1] : null;
    if (cachedHead?.type !== 'thead' ||
        !Array.isArray(cachedHead.tokens) ||
        cachedBody?.type !== 'tbody' ||
        !Array.isArray(cachedBody.tokens) ||
        !Array.isArray(cachedTable.align))
        return null;
    const tailLexer = new Lexer(getLexOptions(extensions));
    installDocumentScope(tailLexer, cache.scope);
    const mini = tokenizeTableTail(completedMini, tailLexer);
    addReads(cache, tailLexer.documentReads);
    if (!mini || mini.headerRowCount !== cachedHead.tokens.length || mini.align.length !== cachedTable.align.length)
        return null;
    for (let index = 0; index < mini.align.length; index++) {
        if (mini.align[index] !== cachedTable.align[index])
            return null;
    }
    const rows = replaceTail(cachedBody.tokens, mini.rows);
    return {
        kind: 'table',
        token: {
            ...cachedTable,
            raw,
            tokens: rows === cachedBody.tokens
                ? cachedTable.tokens
                : [cachedHead, { ...cachedBody, tokens: rows }]
        },
        header: append.header,
        sealedPrefix: advance ? append.sealedPrefix + volatileSrc.slice(0, advance) : append.sealedPrefix,
        lastRow: volatileSrc.slice(advance)
    };
};

/** A token compared field-by-field by `sameTokenFields`. */
type TokenRecord = Record<string, unknown> & { tokens?: unknown };

/** The shape `reuseUnchangedTokens` walks: a type tag and an optional subtree. */
type ReusableToken = { type: string; tokens?: unknown };
const isReusableTokenArray = (value: unknown): value is ReusableToken[] => Array.isArray(value);
