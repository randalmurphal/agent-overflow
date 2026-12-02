import { getContext, setContext } from 'svelte';
import { bind } from './bind';
import type { Component, Snippet } from 'svelte';
import type { Theme } from './theme';
import type { MermaidConfig } from 'mermaid';
import type { KatexOptions } from 'katex';
import type { Alignment, DocumentContext, DocumentReading, DocumentScope, ProvenAppend } from '../parser/index';
import type { ColorScheme } from '../parser/extensions/themedImages';
// The class below assigns these props at runtime (`bind`); the interface types them.
// eslint-disable-next-line typescript/no-unsafe-declaration-merging
export interface StreamdownContext extends Omit<StreamdownProps, keyof Snippets | 'class' | 'theme'> {
    snippets: Snippets;
    theme: Theme;
}

/** The props half of a context construction, sans the snippet keys it folds in. */
type StreamdownContextProps = Omit<StreamdownProps, keyof Snippets | 'class'> & { snippets: Snippets };

export class StreamdownContext {
    footnotes: { refs: Map<string, FootnoteRef>; footnotes: Map<string, Footnote> } = {
        refs: new Map(),
        footnotes: new Map()
    };
    // Count of async resources currently in-flight: katex module import,
    // mermaid module import / render, host-owned code highlighting. Each call to
    // `registerAsyncResource()` increments and returns a one-shot resolve
    // function that decrements. Reactive so consumers (Streamdown.svelte's
    // onsettled wiring, embedding apps) can subscribe via $effect.
    pendingAsyncCount = $state(0);
    staticRetryGeneration = 0;
    staticRetryListeners = new Set<() => void>();
    registerAsyncResource(): () => void {
        this.pendingAsyncCount += 1;
        let done = false;
        return () => {
            if (done)
                return;
            done = true;
            this.pendingAsyncCount -= 1;
        };
    }
    requestStaticRetry(): void {
        this.staticRetryGeneration += 1;
        for (const listener of this.staticRetryListeners)
            listener();
    }
    registerStaticRetry(listener: () => void): () => void {
        this.staticRetryListeners.add(listener);
        if (this.staticRetryGeneration > 0)
            listener();
        let released = false;
        return () => {
            if (released)
                return;
            released = true;
            this.staticRetryListeners.delete(listener);
        };
    }
    constructor(props: StreamdownContextProps) {
        bind(this, props);
        setContext('streamdown', this);
    }
}
const BLOCK_SCOPE = Symbol('streamdown-block-scope');
const NO_BLOCK_SCOPE = (): DocumentScope | null => null;

/** Gives the elements a Block renders its document scope, for what they
 * read when they render (an html token's text). */
export const setBlockScope = (scope: () => DocumentScope | null): void => {
    setContext(BLOCK_SCOPE, scope);
};

/** The document scope of the Block rendering this element; null outside one. */
export const useBlockScope = (): (() => DocumentScope | null) =>
    getContext<(() => DocumentScope | null) | undefined>(BLOCK_SCOPE) ?? NO_BLOCK_SCOPE;

export const useStreamdown = (): StreamdownContext => {
    const context = getContext<StreamdownContext | undefined>('streamdown');
    if (!context) {
        throw new Error('Streamdown context not found');
    }
    return context;
};

import type { AlertToken, MathToken, SubSupToken, TableToken, THead, TBody, TFoot, THeadRow, TRow, TD, TH, Extension, GenericToken, CitationToken, MdxToken } from '../parser/index';
import type { Tokens } from '../parser/engine';
import type { ListItemToken, ListToken } from '../parser/extensions/list';
import type { Footnote, FootnoteRef } from '../parser/extensions/footnotes';
import type { DescriptionDetailToken, DescriptionListToken, DescriptionTermToken, DescriptionToken } from '../parser/extensions/dl';
type TokenSnippet = {
    heading: Tokens.Heading;
    paragraph: Tokens.Paragraph;
    blockquote: Tokens.Blockquote;
    code: Tokens.Code;
    codespan: Tokens.Codespan;
    ul: ListToken;
    ol: ListToken;
    li: ListItemToken;
    table: TableToken;
    thead: THead;
    tbody: TBody;
    tfoot: TFoot;
    tr: THeadRow | TRow;
    td: TD;
    th: TH;
    image: Tokens.Image;
    link: Tokens.Link;
    strong: Tokens.Strong;
    em: Tokens.Em;
    del: Tokens.Del;
    hr: Tokens.Hr;
    br: Tokens.Br;
    math: MathToken;
    alert: AlertToken;
    mermaid: Tokens.Code;
    footnoteRef: FootnoteRef;
    sup: SubSupToken;
    sub: SubSupToken;
    descriptionList: DescriptionListToken;
    description: DescriptionToken;
    descriptionTerm: DescriptionTermToken;
    descriptionDetail: DescriptionDetailToken;
    inlineCitation: CitationToken;
    mdx: MdxToken;
    html: Tokens.HTML | Tokens.Tag;
};
type PredefinedElements = keyof TokenSnippet;
export type Snippets = {
    [K in PredefinedElements]?: Snippet<[
        {
            children: Snippet;
            token: TokenSnippet[K];
        } & (K extends 'mdx' ? {
            props: Record<string, number | string | boolean | null | undefined>;
        } : {}) & (K extends 'image' ? {
            /** The transformUrl-approved src; the snippet renders no other. */
            src: string;
        } : {}) & (K extends 'html' ? {
            /** The `renderHtml` output this snippet injects; the snippet
             *  renders no other HTML for the token. */
            content: string;
        } : {})
    ]>;
};
export type StreamdownProps = {
    streamdown?: StreamdownContext;
    static?: boolean;
    /** Install source-preserving runtime diagnostics on rendered roots. */
    diagnostics?: boolean;
    /** Render synchronous completed blocks as escaped fixed HTML without Svelte token anchors. */
    compactStaticHtml?: boolean;
    /** Mark the first direct md-blk for host-owned outer-margin trimming. */
    trimFirstBlockMargin?: boolean;
    /** Mark the last direct md-blk for host-owned outer-margin trimming. */
    trimLastBlockMargin?: boolean;
    /** Host-owned serializers for completed custom components. Returning null keeps the component mounted. */
    staticRenderers?: {
        code?: (token: Tokens.Code, id: string, streamdown: StreamdownContext) => string | null;
    };
    /** Host frame coordinator used to amortize completed component retirement. */
    staticWorkScheduler?: {
        request(callback: FrameRequestCallback): number;
        cancel(handle: number): void;
    };
    element?: HTMLElement;
    content: string;
    /** Opaque proof that content extends the previous value. */
    contentAppend?: ProvenAppend;
    /** The `[center]`/`[right]` alignment in force before content (parser/extensions/align.ts). */
    alignStart?: Alignment;
    class?: string;
    parseIncompleteMarkdown?: boolean;
    /** Host proof that content is an isolated volatile tail, permitting one render lex. */
    isolatedVolatileTail?: boolean;
    allowedLinkPrefixes?: string[];
    allowedImagePrefixes?: string[];
    /** The reader's color scheme, which a theme-specific image answers
     *  (parser/extensions/themedImages.ts). Read by the image element alone,
     *  so a change repaints those images and rebuilds no block. Unset:
     *  every image paints its own src. */
    colorScheme?: ColorScheme;
    theme: Theme;
    mermaidConfig?: MermaidConfig;
    katexConfig?: KatexOptions | ((inline: boolean) => KatexOptions);
    translations?: {
        alert?: {
            note?: string;
            tip?: string;
            warning?: string;
            caution?: string;
            important?: string;
        };
    };
    /** `reading` is the block's (parser/documentScope.ts#readingFor): what
     * the render reads of its scope is recorded there. Pass a sanitizer
     * function to opt into HTML rendering; `false` or omitted disables it. */
    renderHtml?: false | ((token: Tokens.HTML | Tokens.Tag, reading?: DocumentReading | null) => string);
    icons?: {
        fullscreen?: Snippet;
        note?: Snippet;
        tip?: Snippet;
        warning?: Snippet;
        caution?: Snippet;
        important?: Snippet;
    };
    extensions?: Extension[];
    /** What the whole document defines, for each block's lex
     * (parser/documentContext.ts); none when null or absent. */
    document?: DocumentContext | null;
    children?: Snippet<[{
        streamdown: StreamdownContext;
        token: GenericToken;
        children: Snippet;
    }]>;
    mdxComponents?: Record<string, Component<{
        token: MdxToken;
        children: Snippet;
        props: any;
    }, any, any>>;
    /**
     * Host-owned renderers for the three async element kinds. The library
     * ships none: without a component the block renders its source text.
     */
    components?: {
        code?: Component<{
            token: Tokens.Code;
            id: string;
            textAppend?: ProvenAppend;
        }, any, any>;
        mermaid?: Component<{
            token: Tokens.Code;
            id: string;
        }, any, any>;
        math?: Component<{
            token: MathToken;
            id: string;
        }, any, any>;
    };
    onsettled?: () => void;
} & Partial<Snippets>;
