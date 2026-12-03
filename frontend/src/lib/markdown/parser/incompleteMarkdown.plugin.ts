/**
 * The completer contract, and the line scans its handlers share.
 *
 * `IncompleteMarkdownParser` (incompleteMarkdown.ts) runs a list of these
 * plugins over the streaming volatile tail: a `preprocess` pass may rewrite
 * the whole text and publish state, a per-line `handler` rewrites one line,
 * and a `postprocess` pass closes what is still open at the end. Plugin
 * families live in the sibling modules (`.context`, `.structural`); nothing
 * here parses anything itself.
 */
export interface Plugin {
    name: string;
    pattern?: RegExp;
    handler?: (payload: HandlerPayload) => string;
    skipInBlockTypes?: Array<keyof LineContext>;
    preprocess?: (payload: HookPayload) => string | {
        text: string;
        state: Partial<ParseState>;
    };
    postprocess?: (payload: HookPayload) => string;
}
export interface HookPayload {
    text: string;
    state: ParseState;
    setState: (state: Partial<ParseState>) => void;
}
export interface HandlerPayload {
    line: string;
    text: string;
    match: RegExpMatchArray;
    state: ParseState;
    setState: (state: Partial<ParseState>) => void;
}
/** Which blocking constructs a given source line sits inside. */
export interface LineContext {
    code: boolean;
    math: boolean;
}
/**
 * The fence awaiting its closer, as the context-manager plugin records it.
 * (The old hand-written declaration called this a `string`; nothing ever
 * type-checked it, and the plugin has always stored this object.)
 */
export interface FenceInfo {
    prefix: string;
    char: string;
    length: number;
    lineIndex: number;
}
export interface ParseState {
    currentLine: number;
    context: 'normal' | 'list' | 'blockquote' | 'descriptionList';
    blockingContexts: Set<'code' | 'math'>;
    /** Shared line split populated by IncompleteMarkdownParser.parse to avoid repeated splits. */
    lines?: string[];
    lineContexts?: LineContext[];
    fenceInfo?: FenceInfo;
    mdxUnclosedTags?: Array<{
        tagName: string;
        lineIndex: number;
    }>;
    mdxLineStates?: Array<{
        inMdx: boolean;
        incompletePositions: number[];
    }>;
}

// --- Line scans shared by the completer families ---------------------------
export const findEndOfCellOrLineContaining = (text: string, position: number): number => {
    let endPos = position;
    while (endPos < text.length && text[endPos] !== '\n' && text[endPos] !== '|') {
        endPos++;
    }
    return endPos;
};
