import { describe, expect, it } from 'vitest';

const scrollSources = import.meta.glob<string>('./*.ts', {
  query: '?raw',
  import: 'default',
  eager: true,
});

const virtualComponentSources = import.meta.glob<string>('../../components/virtual/*.svelte', {
  query: '?raw',
  import: 'default',
  eager: true,
});

const virtualUtilSources = import.meta.glob<string>('../virtual/*.ts', {
  query: '?raw',
  import: 'default',
  eager: true,
});

const componentSources = import.meta.glob<string>('../../components/**/*.svelte', {
  query: '?raw',
  import: 'default',
  eager: true,
});

const chatComponentSources = import.meta.glob<string>('../../components/chat/*.svelte', {
  query: '?raw',
  import: 'default',
  eager: true,
});

// Components under `components/chat/` that live OUTSIDE the timeline scroll
// container (the outer scroller itself, sidebars, setup panels, and banners).
const NON_TRANSCRIPT_CHAT_COMPONENTS = new Set([
  'MessageTimeline.svelte',
  'PlanSidebar.svelte',
  'ProviderStatusBanner.svelte',
  'WorktreeSetupPanel.svelte',
]);

function basename(path: string): string {
  const slash = path.lastIndexOf('/');
  return slash >= 0 ? path.slice(slash + 1) : path;
}

function productionEntries(globMap: Record<string, string>): { name: string; source: string }[] {
  return Object.entries(globMap)
    .map(([path, source]) => ({ name: basename(path), source }))
    .filter(({ name }) => !name.includes('.test.') && !name.includes('Harness') && !name.includes('testGeometry'))
    .sort((a, b) => a.name.localeCompare(b.name));
}

function stripComments(source: string): string {
  return source
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '');
}

describe('scroll architecture static contracts', () => {
  it('confines DOM scrollTop and scrollBy writes inside utils/scroll/ to ledger.ts', () => {
    const offenders: string[] = [];
    const allowed = new Set(['ledger.ts']);
    const entries = productionEntries(scrollSources);
    expect(entries.length).toBeGreaterThan(0);
    for (const { name, source } of entries) {
      if (allowed.has(name)) continue;
      const code = stripComments(source);
      if (/\.scrollTop\s*[+-]?=/.test(code) || /\.scrollBy\s*\(/.test(code)) {
        offenders.push(name);
      }
    }
    expect(offenders).toEqual([]);
  });

  it('keeps grid calibration and spring motion bound to writeCalibratedScrollTop and off scrollBy/writeShift', () => {
    const byName = new Map(productionEntries(scrollSources).map((e) => [e.name, stripComments(e.source)]));
    const gridCode = byName.get('grid.ts');
    const ledgerCode = byName.get('ledger.ts');
    const springCode = byName.get('spring.ts');
    const chokepointCode = byName.get('chokepoint.ts');
    expect(gridCode).toBeDefined();
    expect(ledgerCode).toBeDefined();
    expect(springCode).toBeDefined();
    expect(chokepointCode).toBeDefined();

    expect(gridCode).toContain('writeCalibratedScrollTop(');
    expect(ledgerCode).toMatch(/function writePlacement[\s\S]*?writeCalibratedScrollTop\(/);
    expect(ledgerCode).toMatch(/function writeFollow[\s\S]*?writePlacement\(/);
    expect(ledgerCode).not.toMatch(/from\s+['"]\.\/(?:resolver|overlayScrollbar)['"]/);
    expect(springCode).not.toMatch(/\b(?:writeShift|writeRelativeStep|scrollBy)\b/);
    expect(chokepointCode).not.toMatch(/\bwriteRelativeStep\b/);
  });

  it('forbids direct scrollTop and scrollBy writes in the virtualizer components and utils/virtual/', () => {
    const offenders: string[] = [];
    const components = productionEntries(virtualComponentSources);
    const utils = productionEntries(virtualUtilSources);
    expect(components.length).toBeGreaterThan(0);
    expect(utils.map((entry) => entry.name)).toEqual(
      expect.arrayContaining(['indexScrollConvergence.ts', 'scrollEndSynthesis.ts']),
    );
    for (const { name, source } of [...components, ...utils]) {
      const code = stripComments(source);
      if (/\.scrollTop\s*[+-]?=/.test(code) || /\.scrollBy\s*\(/.test(code)) {
        offenders.push(name);
      }
    }
    expect(offenders).toEqual([]);
  });

  it('wires controller-backed virtualizers through virtualizerHost, never a standalone host', () => {
    const offenders: string[] = [];
    let controllerBacked = 0;
    for (const [path, source] of Object.entries(componentSources)) {
      const name = basename(path);
      if (name.includes('.test.') || name.includes('Harness')) continue;
      const code = stripComments(source);
      if (!code.includes('createUseStickToBottomController(')) continue;
      if (!/<(?:TimelineVirtualizer|LongListVirtualizer)\b/.test(code)) continue;
      controllerBacked += 1;
      if (!code.includes('virtualizerHost') || code.includes('standaloneScrollHost')) {
        offenders.push(name);
      }
    }
    // MessageTimeline, SubagentBodyClip and ReviewCILogView today.
    expect(controllerBacked).toBeGreaterThanOrEqual(3);
    expect(offenders).toEqual([]);
  });

  it('registers every scrollable transcript container under components/chat/ with use:nestedScroll (C7)', () => {
    const missing: string[] = [];
    const overflowRe = /\boverflow-(?:y-auto|y-scroll|auto)\b/;
    const entries = productionEntries(chatComponentSources);
    expect(entries.length).toBeGreaterThan(0);
    for (const { name, source } of entries) {
      if (NON_TRANSCRIPT_CHAT_COMPONENTS.has(name)) continue;
      const markup = stripComments(source);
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
