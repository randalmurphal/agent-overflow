// Finds `<Popover>` uses whose content has no surface to paint on.
//
// `primitives/Popover.svelte` positions a floating wrapper and paints
// nothing unless it is given `panel`. A `Menu` paints its own surface.
// Content that is neither (a form, a message, a field) then renders
// straight over the page behind it. A use is reported when its opening tag
// has no `panel` and its markup holds neither a `<Menu` nor the `shadow-menu`
// class a hand-built surface carries. A `Menu` with `embedded` paints no
// surface, so it is reported outside a `panel` popover.

export interface PopoverUse {
  readonly line: number;
  /** The opening tag, attributes included. */
  readonly tag: string;
  /** The markup between the opening tag and its `</Popover>`. */
  readonly body: string;
}

// The end of the tag that opens at `start`: the index after its `>`,
// skipping `>` inside `{...}` expressions and quoted strings.
function tagEnd(text: string, start: number): number {
  let depth = 0;
  let quote = '';
  for (let i = start; i < text.length; i += 1) {
    const ch = text[i];
    if (quote) {
      if (ch === quote) quote = '';
    } else if (depth === 0 && (ch === '"' || ch === "'")) {
      quote = ch;
    } else if (ch === '{') {
      depth += 1;
    } else if (ch === '}') {
      depth -= 1;
    } else if (ch === '>' && depth === 0) {
      return i + 1;
    }
  }
  return text.length;
}

export function findPopoverUses(text: string): PopoverUse[] {
  const uses: PopoverUse[] = [];
  const open = /<Popover(?=[\s>])/g;
  for (let match = open.exec(text); match; match = open.exec(text)) {
    const end = tagEnd(text, match.index);
    const close = text.indexOf('</Popover>', end);
    uses.push({
      line: text.slice(0, match.index).split('\n').length,
      tag: text.slice(match.index, end),
      body: close < 0 ? '' : text.slice(end, close),
    });
  }
  return uses;
}

function hasPanel(tag: string): boolean {
  return /\spanel(?=[\s>=/])/.test(tag);
}

export function findPopoverSurfaceFindings(text: string): string[] {
  const findings: string[] = [];
  const uses = findPopoverUses(text);
  for (const use of uses) {
    if (hasPanel(use.tag)) continue;
    if (/<Menu[\s>]/.test(use.body) && /<Menu\b[^>]*\sembedded(?=[\s>=/])/.test(use.body)) {
      findings.push(`line ${use.line}: an embedded Menu paints no surface, and its Popover has no panel`);
    } else if (!/<Menu[\s>]|shadow-menu/.test(use.body)) {
      findings.push(`line ${use.line}: a Popover whose content has no surface`);
    }
  }
  return findings;
}
