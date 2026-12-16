import type { Extension } from '../index';
export const markedCitations: Extension = {
    name: 'citations',
    level: 'inline',
    start(src) {
        return src.indexOf('[');
    },
    tokenizer(src) {
        if (src.charCodeAt(0) !== 91)
            return undefined;
        // A bracket that names a reference definition anywhere in the
        // document is a link. A forge surface has no citations
        // (`markedForgeGrammar`).
        const lexer = this.lexer;
        if (lexer.tokenizer.reflinkDefinition(src, lexer.tokens.links))
            return undefined;
        const match = /^\[[^\][]+\](?:\s+\[[^\][]+\])*/.exec(src);
        if (!match)
            return undefined;
        const raw = match[0];
        // Adjacent labels and a following destination belong to link syntax.
        if (src[src.indexOf(']') + 1] === '[' || /^\s*\(/.test(src.slice(raw.length)))
            return undefined;
        // A citation shows its source. Leave emphasis, links and other
        // inline syntax to the ordinary tokenizer, along with task boxes.
        let citation = false;
        for (const segment of raw.matchAll(/\[([^\][]+)\]/g)) {
            const content = segment[1];
            if (lexer.inlineTokens(content).some(token => token.type !== 'text'))
                return undefined;
            const key = content.trim();
            if (key && key !== 'x' && key !== 'X') citation = true;
        }
        if (citation) return { type: 'inline-citations', text: raw, raw };
    }
};

export type CitationToken = {
    type: 'inline-citations';
    text: string;
    raw: string;
};
