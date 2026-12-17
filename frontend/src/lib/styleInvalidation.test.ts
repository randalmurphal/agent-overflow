// Style-invalidation tripwire for the global stylesheets.
//
// Blink builds invalidation sets from selector FEATURES (classes, ids, tags,
// attributes). A compound that has none, such as a bare structural pseudo like
// `:last-child` or `*` on the right side of a sibling combinator, lands in
// the UNIVERSAL sets, and from then on every matching DOM mutation anywhere
// in the document schedules that rule's invalidation, with
// `allDescendantsMightBeInvalid` when the rightmost compound is featureless.
// Relational `:has()` and tag-keyed sibling compounds can still make every old
// element of that tag a candidate. Global styles therefore require narrow
// class or attribute keys for those shapes too.
//
// Measured 2026-08-25 during two-pane streaming (soak rig, frames probe +
// invalidationTracking): `.markdown-body > :first-child > :first-child` and
// `.run-map-spine > * + *::before` produced 175 whole-subtree invalidations
// per 15s — 1,091-element document-wide style recalc passes every streaming
// beat, firing on sidebar nodes that have nothing to do with markdown, and
// the run-map rule taxed the app with its overlay CLOSED. Both were
// rewritten to carry narrow classes in every compound (`.md-blk`,
// `.run-map-node`, and parser-owned Markdown markers). This test keeps the
// shape from coming back.
//
// Scope: the global stylesheets only. Svelte component styles are scoped
// with a generated class per compound, so they cannot produce featureless
// compounds.
//
// The check is a heuristic over compound TEXT, not a CSS parser: it flags a
// structural pseudo or universal star only when its compound carries no
// class/id/tag/attribute alongside it. `:is(...)` / `:where(...)` /
// `:not(...)` count as featured only when their arguments contain a feature.

import { describe, expect, it } from 'vitest';

import threadRowSource from './components/sidebar/ThreadRow.svelte?raw';
import threadRowPinButtonSource from './components/sidebar/ThreadRowPinButton.svelte?raw';

const SHEETS = ['app.css', 'styles/tokens.css', 'styles/syntax.css'];
const SHEET_SOURCES = import.meta.glob<string>(['../app.css', '../styles/tokens.css', '../styles/syntax.css'], { query: '?raw', import: 'default', eager: true });

function sheetSource(sheet: string): string {
  const text = SHEET_SOURCES[`../${sheet}`];
  if (text === undefined) throw new Error(`${sheet} is not imported by this test`);
  return text;
}

const STRUCTURAL_PSEUDO =
  /:(first-child|last-child|only-child|first-of-type|last-of-type|only-of-type|nth-[a-z-]+(\([^)]*\))?|empty)/;

/** Strip comments and extract every selector prelude (text before `{`),
 *  skipping at-rule preludes and declaration blocks. */
function selectorPreludes(css: string): string[] {
  const noComments = css.replace(/\/\*[\s\S]*?\*\//g, ' ');
  const preludes: string[] = [];
  let buf = '';
  let depth = 0;
  let inBlock = false;
  for (const ch of noComments) {
    if (ch === '{') {
      const text = buf.trim();
      if (text.startsWith('@')) {
        // At-rule opening a nested scope (@media, @layer, @supports):
        // selectors inside still get collected on their own braces.
        depth++;
      } else if (text.length > 0) {
        preludes.push(text);
        inBlock = true;
      }
      buf = '';
      continue;
    }
    if (ch === '}') {
      if (inBlock) inBlock = false;
      else if (depth > 0) depth--;
      buf = '';
      continue;
    }
    if (!inBlock) buf += ch;
  }
  return preludes;
}

/** Split one prelude into selectors, each into compounds (on combinators). */
function compoundsOf(selector: string): string[] {
  return selector
    .split(',')
    .flatMap((sel) => sel.split(/\s+|(?=[>+~])/g))
    .map((part) => part.replace(/^[>+~]/, '').trim())
    .filter((part) => part.length > 0);
}

/** Whether a compound carries at least one real feature. Functional
 *  pseudos contribute their arguments' features. Pseudo-elements
 *  (`::before`) are not features — they ride whatever the compound has. */
function hasFeature(compound: string): boolean {
  // Class, id, or attribute selector anywhere in the compound.
  if (/[.#[]/.test(compound)) return true;
  // Features inside :is()/:where()/:not()/:has() arguments already
  // matched above via class/attr. A tag counts when it starts an argument;
  // a pseudo-class argument (`:not(:last-child)`) carries none.
  for (const inner of compound.matchAll(/:(?:is|where|not|has)\(([^)]*)\)/g)) {
    if (inner[1].split(',').some((arg) => /^[\s>+~]*[a-zA-Z]/.test(arg))) return true;
  }
  // Leading type selector (a tag name), e.g. `li:first-child`, `tr:nth-child(even)`.
  return /^[a-zA-Z][a-zA-Z0-9-]*/.test(compound);
}

// Featureless structural compounds kept on purpose. Each is the direct child
// of a class-keyed parent, so a sibling change is checked through that
// parent's child-affected flags rather than document-wide. A new entry needs
// the same shape and a reason a class key cannot replace it.
const PARENT_LOCAL_STRUCTURAL = new Map([
  // The settings pages' section rule: its children are sections, paragraphs,
  // lists and components across every page, with no shared class.
  ['.settings-sections > :not(:first-child)', ':not(:first-child)'],
]);

// A universal subject under keyed ancestors (`.a[x] .b *`) makes every
// change to an ancestor's key restyle its whole subtree. Kept on purpose
// only where no ancestor key changes after the subtree is built.
const UNIVERSAL_SUBJECT = new Set([
  // Mermaid's rendered SVG is replaced whole; its attributes never change.
  'svg[data-mermaid-svg] [data-look="neo"] *',
]);

/** Whether a selector's subject is a featureless universal under an ancestor. */
function universalSubject(selector: string): boolean {
  const compounds = compoundsOf(selector);
  const subject = compounds.at(-1) ?? '';
  return compounds.length > 1 && subject.startsWith('*') && !hasFeature(subject);
}

describe('compound features', () => {
  it.each([
    ['li:first-child', true],
    ['.row:last-child', true],
    [':is(li, .row):first-child', true],
    [':where(p):last-child', true],
    [':last-child', false],
    [':not(:last-child)', false],
    [':is(:first-child, :last-child)', false],
    [':not(:first-child):is(:last-child)', false],
  ])('%s has a feature: %s', (compound, featured) => {
    expect(hasFeature(compound)).toBe(featured);
  });

  it.each([
    ['.layout-compact[data-compact-screen="thread"] .compact-screen-list *', true],
    ['.panel > *', true],
    ['.panel *::before', true],
    ['*', false],
    ['.panel .row', false],
    ['.panel :is(.a, .b)', false],
  ])('%s has a universal subject: %s', (selector, universal) => {
    expect(universalSubject(selector)).toBe(universal);
  });
});

describe('global stylesheets avoid universal invalidation sets', () => {
  for (const sheet of SHEETS) {
    it(`${sheet} has no featureless structural-pseudo, universal-subject or universal-sibling compound`, () => {
      const css = sheetSource(sheet);
      const offenders: string[] = [];
      for (const prelude of selectorPreludes(css)) {
        for (const sel of prelude.split(',')) {
          const trimmed = sel.trim();
          if (trimmed.length === 0) continue;
          // Blink's relational invalidation is descendant-wide even when the
          // :has() compound carries a tag/class feature. A task-list selector
          // matching `li:has(> input)` made every code-island retirement
          // restyle every prior list item in every visible Markdown pane.
          if (trimmed.includes(':has(')) {
            offenders.push(`${sheet}: "${trimmed}" — relational :has()`);
          }
          // (a) structural pseudo in a featureless compound
          for (const compound of compoundsOf(trimmed)) {
            if (PARENT_LOCAL_STRUCTURAL.get(trimmed) === compound) continue;
            if (STRUCTURAL_PSEUDO.test(compound) && !hasFeature(compound)) {
              offenders.push(`${sheet}: "${trimmed}" — featureless compound "${compound}"`);
            }
          }
          if (universalSubject(trimmed) && !UNIVERSAL_SUBJECT.has(trimmed)) {
            offenders.push(`${sheet}: "${trimmed}" — universal subject`);
          }
          // (b) universal compound on the right of a sibling combinator
          if (/[+~]\s*\*/.test(trimmed)) {
            offenders.push(`${sheet}: "${trimmed}" — universal sibling`);
          }
          // A tag is a feature, but still a document-wide one. Blink matched
          // every Markdown `li` for a workflow-only `li + li` rule and every
          // Markdown `p` for `p + p` during completed code retirement.
          if (/[+~]\s*[a-zA-Z][a-zA-Z0-9-]*/.test(trimmed)) {
            offenders.push(`${sheet}: "${trimmed}" — tag-keyed sibling`);
          }
        }
      }
      expect(offenders).toEqual([]);
    });
  }

  it('uses explicit Markdown edge markers instead of structural pseudos', () => {
    const css = sheetSource('app.css');
    const selectors = selectorPreludes(css).join('\n');
    expect(selectors).not.toMatch(/\.md-blk:(?:first|last)-child/);
    expect(selectors).not.toContain('> p:first-child');
    expect(selectors).not.toContain('li:has(> input[type="checkbox"])');
    expect(selectors).not.toContain('.markdown-body p + p');
    expect(selectors).not.toContain('.run-map-spine > li + li');
    expect(css).toContain('[data-sd-trim-first-block]');
    expect(css).toContain('[data-sd-trim-last-block]');
    expect(css).toContain('> p[data-sd-first-block]');
    expect(css).toContain('li.md-task-list-item');
    expect(css).toContain('.sd-paragraph-gap');
    expect(css).toContain('.run-map-node + .run-map-node');
  });

  it('avoids relational :has() utilities in high-frequency sidebar ThreadRow components', () => {
    const stripComments = (src: string) =>
      src.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\/[^\n]*/g, '').replace(/\/\*[\s\S]*?\*\//g, '');
    const rowCode = stripComments(threadRowSource);
    const pinCode = stripComments(threadRowPinButtonSource);
    expect(rowCode).not.toContain('group-has-[');
    expect(rowCode).not.toContain(':has(');
    expect(pinCode).not.toContain('group-has-[');
    expect(pinCode).not.toContain(':has(');
  });
});
