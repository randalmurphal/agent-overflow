/**
 * A streaming block whose shape is a list or a table defeats the
 * block-level incrementality of `parseBlocks` at the LEX layer too: the whole
 * construct is one marked block, so every appended word re-lexed every
 * item/row (block-tokenize each, then the inline pass walks them all) and
 * minted fresh token objects throughout — which also forced the Svelte
 * side to re-evaluate every subtree, because nothing kept its reference.
 * Measured: ~27ms per re-lex at a 120KB list, linear in size, on the
 * hottest path the app has (a reveal tick).
 *
 * The unit of reuse is the completed list item (or table source row).
 * Append-only growth can only touch the LAST one — extend it, or add more
 * after it — so the merge re-lexes from its offset and splices the fresh
 * tail onto the cached, reference-identical sealed tokens. A consumer
 * diffing by reference (Svelte's prop equality) then skips every sealed
 * subtree. Blockquotes are deliberately NOT given the same treatment: an
 * exact seal would have to replicate marked's per-line marker strip and
 * lazy-continuation rules (appended bytes can reinterpret earlier inner
 * content), and agent prose does not produce blockquotes at sizes where
 * the full re-lex matters. They take the fallback, correct by
 * construction, like every other unhandled shape.
 *
 * Looseness is the one list-global property: a blank line arriving anywhere
 * flips every item to paragraph-wrapped rendering. It is monotonic under
 * append-only growth (a blank line cannot be unwritten), so the merge only
 * detects the tight→loose flip and falls back to one full re-lex; a tail
 * lexed standalone under an already-loose list comes back tight and its
 * items are re-tokenized loose (loosenTailItems), mirroring finalizeList.
 * The table-global properties are the header block, alignment row, footer
 * detection, and rowspan chains — the merge verifies the first two are
 * byte-stable and declines both of the last two.
 *
 * Reference-link definitions are the one cross-item dependency: marked
 * collects them per-Lexer (`tokens.links`, first definition wins) and
 * resolves every reflink usage against that table when the inline queue
 * drains. Two rules keep the merge exact:
 *   - The tail lexer is SEEDED with the links captured by the last full
 *     lex, so a definition inside a sealed item still resolves usages in
 *     the live tail (a fresh full parse would see the same table — no
 *     definition can have been added since without tripping the bail).
 *   - A definition DECLARED in the tail bails to a full re-lex, every
 *     tick it remains there. Seeding cannot express it: first-wins would
 *     freeze the value a still-growing definition line had at the last
 *     full lex. The bail keeps the table current instead; the window is
 *     the definition's own item, and definitions inside list items are
 *     rare (a def after a paragraph line is paragraph continuation, so
 *     only the blank-line-in-loose-item form reaches the lexer at all).
 * Footnote definitions bail the same way (see declaresDefs for why the
 * extension's mutate-the-ref mechanism cannot survive a still-streaming
 * def line), while footnote USAGE only needs the maps carried: a sealed
 * definition resolves a ref arriving in the tail through the seeded
 * maps' footnotes lookup, exactly as one full-document lexer would.
 * Definitions in other blocks arrive through the `DocumentScope`
 * (documentScope.ts), which the tail lexer inherits like a full lex; these
 * mechanisms only close the divergence WITHIN the trailing block.
 *
 * Keep append geometry in the original source. A completed inline link
 * can be longer or shorter than the source that the next tick extends.
 *
 * Tests check `cache.lastPath` so descent coverage cannot regress to
 * silent full re-lexes.
 */
import type { Tokens } from './engine';
import { createProvenAppend, matchesProvenAppend } from './provenAppend';
import type { ProvenAppend } from './provenAppend';
import { lexCapture } from './lexer';
import { sameScopeReads, scopeIsPositional } from './documentScope';
import type { DocumentScope } from './documentScope';
import type { Extension, StreamdownToken } from './lexer';
import {
    openFenceInfo,
    scanFenceBody
} from './geometry';
import type { OpenFence } from './geometry';
import { commitLexSource, trimBlock } from './incrementalLex.cache';
import type { AppendTail, CodeTail, IncrementalLexCache } from './incrementalLex.cache';
import { beginTableAppend, listTail, mergeRows, reuseUnchangedTokens } from './incrementalLex.merge';
import { parseIncompleteMarkdown as defaultIncompleteMarkdown } from './incompleteMarkdown';

const openFenceSourceEnd = (base: string, fence: OpenFence, complete: ((markdown: string) => string) | null): number => {
    // The fence grammar consumes a final newline outside the code text.
    if (complete === null && fence.state.lineStart === base.length)
        return Math.max(fence.bodyStart, base.length - 1);
    let sourceEnd = base.length;
    if (complete === defaultIncompleteMarkdown &&
        fence.state.phase === 'run' &&
        fence.state.run > 0 &&
        fence.state.run < fence.length) {
        // The incomplete-markdown pass withholds a trailing partial closer,
        // including its preceding newline.
        sourceEnd = Math.max(0, fence.state.lineStart - 1);
    }
    return sourceEnd;
};
const renderOpenFenceRaw = (base: string, fence: OpenFence, complete: ((markdown: string) => string) | null, sourceEnd: number): string => {
    if (complete !== defaultIncompleteMarkdown)
        return base;
    const visibleSource = sourceEnd === base.length
        ? base
        : base.slice(0, sourceEnd);
    return visibleSource + '\n' + fence.char.repeat(fence.length);
};
const renderOpenFenceToken = (base: string, fence: OpenFence, complete: ((markdown: string) => string) | null): { raw: string; text: string } => {
    const sourceEnd = openFenceSourceEnd(base, fence, complete);
    const text = base.slice(fence.bodyStart, sourceEnd);
    return {
        raw: renderOpenFenceRaw(base, fence, complete, sourceEnd),
        text
    };
};
const openFenceLexRecord = (base: string, token: Tokens.Code, complete: ((markdown: string) => string) | null): OpenFence | null => {
    if (complete !== null && complete !== defaultIncompleteMarkdown)
        return null;
    const fence = openFenceInfo(base);
    // The lexer removes the opener's indentation from later body lines
    // of an indented backtick fence, even if the first line was flush left.
    if (!fence || (fence.char === '`' && base.startsWith(' ')))
        return null;
    const rendered = renderOpenFenceToken(base, fence, complete);
    // This equality is the semantic guard for marked version changes,
    // custom extensions, newline normalization, and completion changes.
    // The fast path is armed only after the real lexer proves our compact
    // representation byte-identical on the current source.
    return token.raw === rendered.raw && token.text === rendered.text
        ? fence
        : null;
};
const mergeOpenFence = (
    tail: CodeTail,
    base: string,
    appendDelta: string,
    complete: ((markdown: string) => string) | null,
    cache: IncrementalLexCache
): CodeTail | null => {
    const { token: head, fence } = tail;
    const deltaStart = base.length - appendDelta.length;
    const scan = scanFenceBody(
        appendDelta,
        0,
        fence.char,
        fence.length,
        fence.state,
        deltaStart
    );
    if (scan.closed)
        return null;
    const nextFence = { ...fence, state: scan.state };
    const sourceEnd = openFenceSourceEnd(base, nextFence, complete);
    const nextTextLength = Math.max(0, sourceEnd - nextFence.bodyStart);
    let text: string;
    let textAppend: ProvenAppend | undefined;
    if (nextTextLength >= head.text.length) {
        // Even a short slice of base can flatten the entire growing string.
        // Only revisit it when a previously withheld closer or newline
        // becomes part of the code.
        const start = nextFence.bodyStart + head.text.length;
        const textDelta = start === deltaStart
            ? appendDelta.slice(0, nextTextLength - head.text.length)
            : base.slice(start, sourceEnd);
        textAppend = textDelta.length > 0
            ? createProvenAppend(head.text, textDelta)
            : undefined;
        text = textAppend?.next ?? head.text;
    }
    else {
        // A newly arrived partial closer is withheld by the incomplete-
        // markdown pass, so the rendered code text can temporarily shrink.
        // This rare transition is a replacement, not an append proof.
        text = base.slice(nextFence.bodyStart, sourceEnd);
    }
    cache.lastCodeTextAppend = textAppend;
    return {
        kind: 'code',
        token: {
            ...head,
            raw: renderOpenFenceRaw(base, nextFence, complete, sourceEnd),
            text
        },
        fence: nextFence
    };
};
const beginTail = (
    tokens: StreamdownToken[],
    base: string,
    completed: string,
    complete: ((markdown: string) => string) | null
): AppendTail | null => {
    if (tokens.length !== 1)
        return null;
    const head = tokens[0];
    // Lexer.lex normalizes CR and CRLF after completion. Offsets in those
    // tokens cannot be used to split the original source.
    switch (head.type) {
        case 'list':
            return base.includes('\r') ? null : listTail(head, base, completed);
        case 'table':
            return completed !== base || base.includes('\r') ? null : beginTableAppend(head, base);
        case 'code': {
            const fence = openFenceLexRecord(base, head, complete);
            return fence ? { kind: 'code', token: head, fence } : null;
        }
    }
    return null;
};

// The live lexer can move on to the next paragraph before the renderer
// commits this block. Keep only the evidence for its last painted rows.
export function snapshotRows(cache: IncrementalLexCache) {
    const { tail, src, extKey, scope, reads, tokens } = cache;
    if (!tokens || cache.links || cache.footnotes ||
        (cache.completeKey && cache.completeKey !== defaultIncompleteMarkdown) || scopeIsPositional(scope))
        return;
    const reusable = !cache.leadingTrim && tail && tail.kind !== 'code' ? tail : null;
    return { tokens, src, extKey, scope, reads, tail: reusable };
}

export type RowSnapshot = NonNullable<ReturnType<typeof snapshotRows>>;

export function lexCommittedBlock(
    block: string,
    extensions: Extension[] = [],
    scope: DocumentScope | null,
    previous?: RowSnapshot
): { tokens: StreamdownToken[]; reads: Set<string> | null } {
    if (!previous || previous.extKey !== (extensions.length ? extensions : null) ||
        extensions.some(extension => extension.reopensSealedBlocks) ||
        scopeIsPositional(scope))
        return lexCapture(block, extensions, null, null, scope);

    // Only the completed, materialized block pays for a prefix comparison.
    // Parse its open row verbatim, even when no bytes arrived: a streaming
    // link or emphasis closer was provisional. The ordinary merge checks
    // list looseness, table spans and the other cross-row dependencies.
    if (previous.tail && sameScopeReads(previous.scope, scope, previous.reads) && block.startsWith(previous.src)) {
        const delta = block.slice(previous.src.length);
        if (!delta.includes('\r')) {
            const context = { scope, reads: previous.reads && new Set(previous.reads), links: null, footnotes: null };
            const merged = mergeRows(previous.tail, block, delta, extensions, null, context);
            if (merged) return { tokens: [merged.token], reads: context.reads };
        }
    }
    // A changed reference, a correction or normalized whitespace can
    // force a full parse. Share only rows with identical fields throughout.
    const { tokens, reads } = lexCapture(block, extensions, null, null, scope);
    return { tokens: reuseUnchangedTokens(previous.tokens, tokens), reads };
}

// Drop-in replacement for `lex` on streaming content: same output. An
// append-only list/table re-lexes only from the last cached item/source row;
// an open fence updates its code token from closer state. Everything else —
// first call, non-append update, other shapes, any merge surprise —
// is a full `lex`, so correctness never depends on the fast path.
// `complete` (the incomplete-markdown pass) runs inside so the fast path
// can scope it to the re-lexed slice; pass null to lex the input verbatim.
export const incrementalLex = (
    block: string,
    extensions: Extension[] | undefined = [],
    cache: IncrementalLexCache,
    complete: ((markdown: string) => string) | null = null,
    provenAppend?: ProvenAppend,
    scope: DocumentScope | null = null
): StreamdownToken[] => {
    cache.lastCodeTextAppend = undefined;
    // A new document scope keeps the tokens when every key they read
    // resolves as before; otherwise they are lexed afresh.
    let scopeHolds = true;
    if (cache.scope !== scope) {
        scopeHolds = sameScopeReads(cache.scope, scope, cache.reads);
        cache.scope = scope;
    }
    const appendIsProven = matchesProvenAppend(provenAppend, cache.input, block);
    // Derive trim bounds from the proven suffix. String#trim flattened and
    // copied the whole active block on every revealed word.
    const trim = trimBlock(block, cache, complete, appendIsProven, provenAppend?.delta);
    const base = trim.value;
    const extKey = extensions.length > 0 ? extensions : null;
    const previousTokens = cache.extKey === extKey && cache.completeKey === complete && scopeHolds
        ? cache.tokens
        : null;
    if (previousTokens) {
        if (base === cache.src) {
            commitLexSource(cache, block, trim);
            return previousTokens;
        }
        const appendDelta = base.length > cache.src.length
            ? appendIsProven
                ? trim.append
                : base.startsWith(cache.src)
                    ? base.slice(cache.src.length)
                    : null
            : null;
        // A tail lex cannot know where a positional scope's headings and
        // footnote references fall in the block.
        const tail = cache.tail;
        if (tail && appendDelta !== null && !scopeIsPositional(scope) && !appendDelta.includes('\r')) {
            const merged = tail.kind === 'code'
                ? mergeOpenFence(tail, base, appendDelta, complete, cache)
                : mergeRows(tail, base, appendDelta, extensions, complete, cache);
            if (merged) {
                commitLexSource(cache, block, trim);
                cache.tokens = [merged.token];
                cache.tail = merged;
                cache.lastPath = `${tail.kind}-append`;
                cache.observeLex?.(cache.lastPath, appendDelta.length);
                return cache.tokens;
            }
        }
    }
    commitLexSource(cache, block, trim);
    cache.extKey = extKey;
    cache.completeKey = complete;
    const completedBase = complete ? complete(base) : base;
    cache.observeLex?.('full', completedBase.length);
    const result = lexCapture(completedBase, extensions, null, null, scope);
    cache.generation++;
    cache.reads = result.reads;
    cache.tokens = previousTokens
        ? reuseUnchangedTokens(previousTokens, result.tokens)
        : result.tokens;
    cache.tail = beginTail(cache.tokens, base, completedBase, complete);
    cache.links = null;
    for (const _ in result.links) {
        cache.links = result.links;
        break;
    }
    cache.footnotes = result.footnotes;
    cache.lastPath = 'full';
    return cache.tokens;
};
