// A link to a ticket in ticket text. Jira writes a pasted ticket link as
// a card, whose Markdown is the bare address
// (internal/tracker/adf/inline_items.go), and a pasted Linear address is
// text too. On a surface that renders ticket text the tokenizer draws an
// address that is the whole link as a link reading the ticket's key; a
// link with its own words is left as written. The ticket's screen opens a
// link to a ticket of its own tracker in place (`TicketMarkdown.svelte`).

import type { Extension, Token, Tokens, TokensList } from '../markdown';

const JIRA = String.raw`https?://[^\s/<>()\[\]]+/browse/([A-Z][A-Z0-9_]*-\d+)(?:[?#][^\s<>()\[\]]*)?`;
const LINEAR = String.raw`https://linear\.app/[^\s/<>()\[\]]+/issue/([A-Za-z][A-Za-z0-9]*-\d+)(?:/[^\s<>()\[\]?#]*)?`;
const ADDRESS = `(?:${JIRA}|${LINEAR})`;
const WHOLE = new RegExp(`^${ADDRESS}$`);
const BARE = new RegExp(`^${ADDRESS}`);
const ANGLED = new RegExp(`^<(${ADDRESS})>`);

/** The ticket an address names: its key, and the address up to the key,
 * which two tickets of one tracker site share. Null for any other
 * address. */
export function ticketLinkOf(href: string): { readonly key: string; readonly base: string } | null {
  const match = WHOLE.exec(href);
  const key = match?.[1] ?? match?.[2];
  return key ? { key, base: href.slice(0, href.indexOf(key)) } : null;
}

function link(raw: string, href: string): Tokens.Link | undefined {
  const key = ticketLinkOf(href)?.key;
  if (!key) return undefined;
  return { type: 'link', raw, href, title: null, text: key, tokens: [{ type: 'text', raw: key, text: key, escaped: false }] };
}

function lastChar(tokens: Token[] | TokensList | undefined): string {
  const last = tokens?.[tokens.length - 1] as { raw?: string } | undefined;
  return last?.raw?.at(-1) ?? '';
}

/** The extension a ticket text surface adds for a ticket's address. */
export const trackerTicketLinkExtension: Extension = {
  name: 'trackerTicketLink',
  level: 'inline',
  start(src) {
    const at = src.search(/[<[]?https?:\/\//);
    return at < 0 ? undefined : at;
  },
  tokenizer(this: unknown, src, tokens): Tokens.Link | undefined {
    // A link's own words stay as written.
    if ((this as { lexer?: { state?: { inLink?: boolean } } }).lexer?.state?.inLink) return undefined;
    switch (src.charCodeAt(0)) {
      case 60 /* < */: {
        const match = ANGLED.exec(src);
        return match ? link(match[0], match[1]) : undefined;
      }
      case 91 /* [ */: {
        // [address](address): the words are the address.
        const close = src.indexOf('](');
        if (close < 0) return undefined;
        const href = src.slice(1, close);
        const raw = `[${href}](${href})`;
        return src.startsWith(raw) ? link(raw, href) : undefined;
      }
      case 104 /* h */: {
        if (/\w/.test(lastChar(tokens))) return undefined;
        // Punctuation that ends the address ends the sentence.
        const raw = BARE.exec(src)?.[0].replace(/[.,;:!?]+$/, '');
        // An address that runs on is another address.
        return raw && !/^[\w/-]/.test(src.slice(raw.length)) ? link(raw, raw) : undefined;
      }
      default:
        return undefined;
    }
  },
};
