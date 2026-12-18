import { describe, expect, it } from 'vitest';
import lifetimeBaseline from '../../../test/lifetimeRatchetBaseline.json';

const scroll = productionEntries(import.meta.glob<string>('./*.ts', { query: '?raw', import: 'default', eager: true }));
const virtual = productionEntries(import.meta.glob<string>('../virtual/*.ts', { query: '?raw', import: 'default', eager: true }));
const components = productionEntries(import.meta.glob<string>('../../components/**/*.svelte', {
  query: '?raw',
  import: 'default',
  eager: true,
}));

// Components under `components/chat/` that live OUTSIDE the timeline scroll
// container (the outer scroller itself, sidebars, setup panels, and banners).
const NON_TRANSCRIPT_CHAT_COMPONENTS = new Set([
  'MessageTimeline.svelte',
  'PlanSidebar.svelte',
  'ProviderStatusBanner.svelte',
  'WorktreeSetupPanel.svelte',
]);

function productionEntries(files: Record<string, string>) {
  return Object.entries(files)
    .filter(([path]) => !/\.test\.|Harness|testGeometry/.test(path))
    .map(([path, source]) => ({ path, name: path.slice(path.lastIndexOf('/') + 1), code: stripComments(source) }));
}

function stripComments(source: string): string {
  return source
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '');
}

describe('scroll architecture static contracts', () => {
  it('routes scroll and virtualizer writes through the ledger and grid', () => {
    const adapters = components.filter(({ path, code }) =>
      path.startsWith('../../components/virtual/') || /\bstandaloneScrollHost\s*\(/.test(code),
    );
    expect(adapters.length).toBeGreaterThan(0);
    expect(virtual.length).toBeGreaterThan(0);
    for (const { path, code } of [...scroll, ...virtual, ...adapters]) {
      if (path === './grid.ts') continue;
      expect(code, path).not.toMatch(/\.scrollTop\s*[+-]?=(?!=)|\.scroll(?:By|To)?\s*\(/);
      if (path !== './ledger.ts') {
        expect(code, path).not.toMatch(/\b(?:applyScrollDelta|applyRelativePosition|claimScrollPosition)\b/);
      }
    }
  });

  it('keeps reader intent private to the controller', () => {
    const imports = scroll
      .filter(({ code }) => /from ['"]\.\/intent['"]/.test(code.replace(/^import type .*$/gm, '')))
      .map(({ name }) => name);
    expect(imports).toEqual(['index.svelte.ts']);
  });

  it('owns every scroll listener, timer and observer through a lifetime', () => {
    // lifetimeRatchet.test.ts fails a new unowned site; this keeps one from
    // being exempted again by adding its key to the baseline.
    expect(lifetimeBaseline.filter((key) => key.startsWith('lib/utils/scroll/'))).toEqual([]);
  });

  it('connects each controller-backed virtualizer to its controller', () => {
    const controlled = components.filter(({ code }) =>
      code.includes('createUseStickToBottomController(') && /<(?:TimelineVirtualizer|LongListVirtualizer)\b/.test(code));
    expect(controlled.length).toBeGreaterThan(0);
    for (const { path, code } of controlled) {
      expect(code, path).toContain('virtualizerHost');
      expect(code, path).not.toContain('standaloneScrollHost');
    }
  });

  it('registers every scrollable transcript container under components/chat/ with use:nestedScroll (C7)', () => {
    const missing: string[] = [];
    const overflowRe = /\boverflow-(?:y-auto|y-scroll|auto)\b/;
    const entries = components.filter(({ path }) => path.startsWith('../../components/chat/'));
    expect(entries.length).toBeGreaterThan(0);
    for (const { name, code: markup } of entries) {
      if (NON_TRANSCRIPT_CHAT_COMPONENTS.has(name)) continue;
      if (!overflowRe.test(markup)) continue;
      // Verify every opening tag that declares vertical scrollability also carries `use:nestedScroll`.
      const tagRe = /<[a-zA-Z][\w:-]*(?:\s+(?:[^>"'{]|\{[^}]*\}|"[^"]*"|'[^']*')*)?>/g;
      for (const match of markup.matchAll(tagRe)) {
        const tag = match[0];
        if (overflowRe.test(tag) && !tag.includes('use:nestedScroll')) {
          missing.push(`${name}: ${tag.slice(0, 120)}`);
        }
      }
    }
    expect(missing).toEqual([]);
  });
});
