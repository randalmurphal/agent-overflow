// A person named in ticket text. A Jira mention reaches the Markdown as
// `@[Name]`, its brackets and backslashes escaped
// (internal/tracker/adf/inline_items.go), the form the write path reads
// back, so the editor keeps it as written. On a surface that renders
// ticket text the tokenizer draws it as a chip reading `@Name`: a label
// chip in the neutral colors with nowhere to go, which every renderer
// already draws.

import type { Extension, LabelChipToken } from '../markdown';

const MENTION = /^@\[((?:\\[\\[\]]|[^\\[\]\n])+)\]/;
const ESCAPED = /\\([\\[\]])/g;

/** The extension a ticket text surface adds for `@[Name]`. */
export const trackerMentionExtension: Extension = {
  name: 'trackerMention',
  level: 'inline',
  start(src) {
    const at = src.indexOf('@[');
    return at < 0 ? undefined : at;
  },
  tokenizer(src): LabelChipToken | undefined {
    if (src.charCodeAt(0) !== 64 /* @ */ || src.charCodeAt(1) !== 91 /* [ */) return undefined;
    const match = MENTION.exec(src);
    if (!match) return undefined;
    const name = match[1].replace(ESCAPED, '$1').trim();
    if (name === '') return undefined;
    const text = `@${name}`;
    return { type: 'labelChip', raw: match[0], text, scope: null, name: text, href: '', title: null, color: null, textColor: null };
  },
};
