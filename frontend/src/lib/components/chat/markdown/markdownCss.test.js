import { describe, expect, it } from 'vitest';
import { SHORT_CODESPAN_CLASS } from '../../../markdown/render/codespan';
import appCss from '../../../../app.css?raw';

describe('markdown CSS', () => {
  it('wraps markdown code spans and code blocks instead of scrolling horizontally', () => {
    expect(appCss).toMatch(/\.markdown-body\s+code\s*\{[^}]*display:\s*inline;/s);
    expect(appCss).toMatch(/\.markdown-body\s+code\s*\{[^}]*white-space:\s*pre-wrap;/s);
    expect(appCss).toMatch(/\.markdown-body\s+code\s*\{[^}]*overflow-wrap:\s*anywhere;/s);
    expect(appCss).toMatch(/\.markdown-body\s+code\s*\{[^}]*overflow-x:\s*visible;/s);
    expect(appCss).toMatch(/\.markdown-body\s+pre\s*\{[^}]*white-space:\s*pre-wrap;/s);
    expect(appCss).toMatch(/\.markdown-body\s+pre\s*\{[^}]*overflow-wrap:\s*anywhere;/s);
    expect(appCss).toMatch(/\.markdown-body\s+pre\s*\{[^}]*overflow-x:\s*visible;/s);
  });

  it('pans wide blocks inside their own box instead of clipping them', () => {
    // One rule owns the scroller for every block that can be wider than its
    // column: the table wrapper, an unwrapped code pre, and `.pan-x` hosts
    // (inline diff bodies). `overflow-x: auto` is inert until content
    // overflows, so nothing changes for a block that fits.
    const panRule = /\.pan-x,\s*\n\.markdown-body\s+\[data-streamdown-table\],\s*\n\.markdown-body\s+\.streamdown-code-host\[data-code-unwrapped\]\s+pre\s*\{([^}]*)\}/s;
    expect(appCss).toMatch(panRule);
    const body = appCss.match(panRule)[1];
    expect(body).toMatch(/overflow-x:\s*auto;/);
    expect(body).toMatch(/scrollbar-width:\s*thin;/);
    // Neither `mask-image` nor `overscroll-behavior-x` may apply to
    // non-overflowing blocks: WebKit promotes `mask-image` into a full-table
    // masked IOSurface, and Blink promotes `overflow-x: auto` +
    // `overscroll-behavior-x: contain` into a composited OverflowScrolling
    // layer even when the block fits. `overscroll-behavior-x: contain` stays
    // gated on `[data-pan-x-fade]`, and the edge fade uses `.pan-x-frame`
    // overlay strips instead of `mask-image`.
    expect(body).not.toMatch(/overscroll-behavior-x:/);
    expect(body).not.toMatch(/mask-image:/);
    expect(body).not.toMatch(/animation-timeline:/);
    const supportsStart = appCss.indexOf('@supports (animation-timeline: scroll(self x))');
    expect(supportsStart).toBeGreaterThanOrEqual(0);
    const openBrace = appCss.indexOf('{', supportsStart);
    let depth = 1;
    let pos = openBrace + 1;
    while (pos < appCss.length && depth > 0) {
      if (appCss[pos] === '{') depth += 1;
      else if (appCss[pos] === '}') depth -= 1;
      pos += 1;
    }
    const supportsBody = appCss.slice(openBrace + 1, pos - 1);
    const scrollerGateRule =
      /:is\(\.pan-x,\s*\.markdown-body\s+\[data-streamdown-table\],\s*\.markdown-body\s+\.streamdown-code-host\[data-code-unwrapped\]\s+pre\)\[data-pan-x-fade\]\s*\{([^}]*)\}/s;
    expect(supportsBody).toMatch(scrollerGateRule);
    const fadeBody = supportsBody.match(scrollerGateRule)[1];
    expect(fadeBody).toMatch(/overscroll-behavior-x:\s*contain;/);
    expect(fadeBody).not.toMatch(/mask-image:/);
    expect(supportsBody).not.toMatch(/mask-image:/);
    expect(supportsBody).toMatch(/\.pan-x-frame\[data-pan-x-fade-start\]::before\s*\{[^}]*var\(--pan-x-fade-start\) \* 1\.5rem/s);
    expect(supportsBody).toMatch(/\.pan-x-frame\[data-pan-x-fade-end\]::after\s*\{[^}]*var\(--pan-x-fade-end\) \* 1\.5rem/s);
    expect(supportsBody).not.toMatch(/animation/);
    // Engines without `animation-timeline: scroll(self x)` never run
    // panXFade.ts, so they keep unconditional horizontal overscroll
    // containment without any mask.
    const fallbackOverscrollRule =
      /@supports\s+not\s*\(animation-timeline:\s*scroll\(self x\)\)\s*\{\s*:is\(\.pan-x,\s*\.markdown-body\s+\[data-streamdown-table\],\s*\.markdown-body\s+\.streamdown-code-host\[data-code-unwrapped\]\s+pre\)\s*\{([^}]*)\}\s*\}/s;
    expect(appCss).toMatch(fallbackOverscrollRule);
    const fallbackBody = appCss.match(fallbackOverscrollRule)[1];
    expect(fallbackBody).toMatch(/overscroll-behavior-x:\s*contain;/);
    expect(fallbackBody).not.toMatch(/mask-image:/);
    // Unwrapped code keeps line layout: no wrapping of any kind, on the pre
    // AND on the inner code element (which otherwise inherits the inline
    // code wrap rules).
    const unwrapRule = /\.markdown-body\s+\.streamdown-code-host\[data-code-unwrapped\]\s+pre,\s*\n\.markdown-body\s+\.streamdown-code-host\[data-code-unwrapped\]\s+pre code\s*\{([^}]*)\}/s;
    expect(appCss).toMatch(unwrapRule);
    const unwrapBody = appCss.match(unwrapRule)[1];
    expect(unwrapBody).toMatch(/white-space:\s*pre;/);
    expect(unwrapBody).toMatch(/overflow-wrap:\s*normal;/);
    expect(unwrapBody).toMatch(/word-break:\s*normal;/);
  });

  it('sizes Streamdown tables to their content within the markdown width', () => {
    expect(appCss).toMatch(/\.markdown-body\s+\[data-streamdown-table\]\s*\{[^}]*max-width:\s*100%;/s);
    expect(appCss).not.toMatch(/\.markdown-body\s+\[data-streamdown-table\]\s*\{[^}]*overflow-x:\s*visible;/s);
    expect(appCss).toMatch(/\.markdown-body\s+\[data-streamdown-table\]\s+table\s*\{[^}]*display:\s*table;/s);
    expect(appCss).toMatch(/\.markdown-body\s+\[data-streamdown-table\]\s+table\s*\{[^}]*overflow:\s*visible;/s);
    expect(appCss).toMatch(/\.markdown-body\s+\[data-streamdown-table\]\s+table\s*\{[^}]*margin:\s*0;/s);
    expect(appCss).toMatch(/\.markdown-body\s+table\s*\{[^}]*table-layout:\s*auto;/s);
    // No declared width on either table rule: `auto` gives a table that fits
    // its content width and still holds a wider one to the column. A
    // `width: 100%` stretches every column of a small table across the pane.
    expect(appCss).not.toMatch(/\.markdown-body\s+table\s*\{[^}]*(?<![-\w])width:/s);
    expect(appCss).not.toMatch(/\.markdown-body\s+\[data-streamdown-table\]\s+table\s*\{[^}]*(?<![-\w])width:/s);
    // Short inline code keeps its column open. The selector is built from the
    // renderers' constant so the rule and the marker cannot drift apart.
    expect(appCss).toMatch(
      new RegExp(
        String.raw`\.markdown-body\s+:is\(td, th\)\s+code\.${SHORT_CODESPAN_CLASS}\s*\{[^}]*white-space:\s*pre;`,
        's',
      ),
    );
    // Cells use break-word, NOT anywhere. With table-layout:auto the browser
    // sizes each column from its cell's min-content width; `anywhere` collapses
    // that to ~1ch and starves narrow columns (#, Sev), splitting short values
    // mid-token. `break-word` sizes columns from real word widths while still
    // wrapping truly overlong tokens. The negative guard keeps anyone from
    // regressing it back to `anywhere`. See the table block in app.css.
    expect(appCss).toMatch(/\.markdown-body\s+th,\s*\n\.markdown-body\s+td\s*\{[^}]*overflow-wrap:\s*break-word;/s);
    expect(appCss).not.toMatch(/\.markdown-body\s+th,\s*\n\.markdown-body\s+td\s*\{[^}]*overflow-wrap:\s*anywhere;/s);
  });

  it('consumes every markdown prose token, with the precedence carve-outs', () => {
    // The --md-* tokens resolve and paint nothing unless these rules exist;
    // the theme suites can only prove the tokens RESOLVE. A regex pin per
    // consumption keeps a refactor from silently dropping one — the failure
    // mode is invisible (prose falls back to inherited color and every
    // other test stays green).
    expect(appCss).toMatch(/\.markdown-body\s+h6\s*\{[^}]*color:\s*var\(--md-heading\);/s);
    expect(appCss).toMatch(/\.markdown-body\s+strong\s*\{[^}]*color:\s*var\(--md-bold\);/s);
    expect(appCss).toMatch(/\.markdown-body\s+a\s*\{[^}]*color:\s*var\(--md-link\);/s);
    expect(appCss).toMatch(/\.markdown-body\s+code\s*\{[^}]*color:\s*var\(--md-inline-code\);/s);
    expect(appCss).toMatch(/\.markdown-body\s+blockquote\s*\{[^}]*color:\s*var\(--md-blockquote\);/s);
    expect(appCss).toMatch(/\.markdown-body\s+li::marker\s*\{[^}]*color:\s*var\(--md-marker\);/s);
    // Carve-outs: bold inherits inside headings, links and quotes; code
    // inherits inside links (live and blocked); pre code stays on the
    // block's own text so syntax spans keep sole ownership.
    expect(appCss).toMatch(
      /\.markdown-body\s+:is\(h1, h2, h3, h4, h5, h6, a, blockquote\)\s+strong,\s*\n\.markdown-body\s+a\s+code,\s*\n\.markdown-body\s+\[data-streamdown-link-blocked\]\s+code\s*\{\s*color:\s*inherit;/s,
    );
    expect(appCss).toMatch(/\.markdown-body\s+pre\s+code\s*\{[^}]*color:\s*inherit;/s);
  });
});
