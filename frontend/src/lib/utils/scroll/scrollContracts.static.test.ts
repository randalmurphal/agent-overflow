import { describe, expect, it } from 'vitest';
import lifetimeBaseline from '../../../test/lifetimeRatchetBaseline.json';
import { SCROLL_WRITE_CALLER_META } from './types';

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

/** Body of the first `function name(...) { ... }` in `code`, brace-matched. */
function functionBody(code: string, name: string): string {
  const start = code.search(new RegExp(`function ${name}\\s*\\(`));
  if (start < 0) throw new Error(`function ${name} not found`);
  const open = code.indexOf('{', code.indexOf(')', start));
  let depth = 0;
  for (let i = open; i < code.length; i++) {
    if (code[i] === '{') depth += 1;
    else if (code[i] === '}') {
      depth -= 1;
      if (depth === 0) return code.slice(open, i + 1);
    }
  }
  throw new Error(`function ${name} is unterminated`);
}

function count(code: string, pattern: RegExp): number {
  return code.match(new RegExp(pattern.source, 'g'))?.length ?? 0;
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

  // A reader's escape ends only on proven arrival (intent's restick, which
  // takes an ArrivalProof) or on an explicit return to the bottom (the
  // controller's markAtBottom, behind forceStick, requestBottom 'claim' and the
  // chip). Any other clear is a path that can pull a reader back.
  it('clears reader escape only on proven arrival or an explicit return to the bottom', () => {
    const byName = new Map(productionEntries(scrollSources).map((e) => [e.name, stripComments(e.source)]));
    const intentCode = byName.get('intent.ts')!;
    const controllerCode = byName.get('index.svelte.ts')!;

    expect(count(intentCode, /\bsetEscaped\(false\)/)).toBe(1);
    expect(functionBody(intentCode, 'restickFromUserInput')).toMatch(/\bsetEscaped\(false\)/);
    // Its callers are the three arrival proofs: a down input while clamped, a
    // down gesture's landing, and a custom scrollbar released at the bottom.
    expect(count(intentCode, /\brestickFromUserInput\(/)).toBe(4);
    expect(functionBody(intentCode, 'recordRecentDownIntent')).toMatch(/\brestickFromUserInput\(source, 'clamped'\)/);
    expect(functionBody(intentCode, 'handleScroll')).toMatch(/\brestickFromUserInput\('scroll', landedAtBottom \? 'landed' : 'aimed-end'\)/);
    expect(functionBody(intentCode, 'noteOverlayScrollbarEnd')).toMatch(/\brestickFromUserInput\('scrollbar', 'scrollbar-release'\)/);
    expect(count(intentCode, /\bdeps\.setEscaped\(/)).toBe(2);
    expect(functionBody(intentCode, 'setEscapedFromLock')).toMatch(/\bdeps\.setEscaped\(next\)/);
    const internalCalls = intentCode.match(/\bsetEscapedFromLock\(([^)]*)\)/g) ?? [];
    expect(internalCalls.filter((call) => !/^setEscapedFromLock\((true|next: boolean)\)$/.test(call))).toEqual([]);

    const nonTrueExternalCalls: string[] = [];
    for (const [name, code] of byName) {
      if (name === 'intent.ts') continue;
      for (const call of code.match(/\bsetEscapedFromLock\(([^)]*)\)/g) ?? []) {
        if (!/^setEscapedFromLock\(\s*true\s*\)$/.test(call)) {
          nonTrueExternalCalls.push(`${name}: ${call}`);
        }
      }
    }
    expect(nonTrueExternalCalls).toEqual(['index.svelte.ts: setEscapedFromLock(false)']);
    expect(functionBody(controllerCode, 'markAtBottom')).toMatch(/\bsetEscapedFromLock\(\s*false\s*\)/);
    // The controller's flag is written only by its declaration and intent's setter.
    expect(controllerCode.match(/\bescapedFromLockState\s*=(?!=)[^;]*;/g)).toEqual([
      'escapedFromLockState = false;',
      'escapedFromLockState = next;',
    ]);
  });

  it('keeps proximity out of the immediate re-stick and timers out of scroll classification', () => {
    const intentCode = stripComments(scrollSources['./intent.ts']);
    // A down input re-sticks at once only while clamped at the bottom; the
    // landing band is a per-gesture tolerance chosen outside it.
    expect(functionBody(intentCode, 'recordRecentDownIntent')).not.toMatch(/\bAUTO_FOLLOW_BOTTOM_EPSILON_PX\b/);
    expect(functionBody(intentCode, 'recordRecentDownIntent')).toMatch(/bottomClampTolerancePx\(\)/);
    // Scroll events classify synchronously: no deferred check, raw or
    // through a lifetime's timer.
    expect(functionBody(intentCode, 'handleScroll')).not.toMatch(/\bsetTimeout\b|\bqueueMicrotask\b|\brequestAnimationFrame\b|\.(?:timeout|interval)\s*\(/);
  });

  it('owns every scroll listener, timer and observer through a lifetime', () => {
    // lifetimeRatchet.test.ts fails a new unowned site; this keeps one from
    // being exempted again by adding its key to the baseline.
    expect(lifetimeBaseline.filter((key) => key.startsWith('lib/utils/scroll/'))).toEqual([]);
  });

  it('confines absolute scrollTop = writes to writePlacement and binds follow + calibration to writeRelativeScrollTop', () => {
    const byName = new Map(productionEntries(scrollSources).map((e) => [e.name, stripComments(e.source)]));
    const gridCode = byName.get('grid.ts')!;
    const ledgerCode = byName.get('ledger.ts')!;
    const springCode = byName.get('spring.ts')!;
    const chokepointCode = byName.get('chokepoint.ts')!;
    expect(gridCode).toBeDefined();
    expect(ledgerCode).toBeDefined();
    expect(springCode).toBeDefined();
    expect(chokepointCode).toBeDefined();

    // Exactly one `.scrollTop =` across all of utils/scroll/ (inside writeAbsoluteScrollTop),
    // and no `.scrollTop +=` fallback anywhere.
    expect(count(ledgerCode, /\.scrollTop\s*=(?!=)/)).toBe(1);
    expect(count(ledgerCode, /\.scrollTop\s*[+-]=/)).toBe(0);
    expect(functionBody(ledgerCode, 'writeAbsoluteScrollTop')).toMatch(/\.scrollTop\s*=/);

    // Only commitPlacementWrite (gated by transport === 'relative' ? ... : writeAbsoluteScrollTop)
    // and probeRelativeScrollTop (private offscreen calibration reset) may reach writeAbsoluteScrollTop.
    expect(count(ledgerCode, /\bwriteAbsoluteScrollTop\(/)).toBe(3);
    expect(functionBody(ledgerCode, 'commitPlacementWrite')).toMatch(/\bwriteAbsoluteScrollTop\(/);
    expect(functionBody(ledgerCode, 'commitPlacementWrite')).toMatch(/\bwriteRelativeScrollTop\(/);
    expect(functionBody(ledgerCode, 'probeRelativeScrollTop')).toMatch(/\bwriteAbsoluteScrollTop\(/);

    // Follow writes always pass literal 'relative' and never call writeAbsoluteScrollTop directly.
    expect(functionBody(ledgerCode, 'writeFollow')).toMatch(/\bcommitPlacementWrite\([^)]*'relative'/);
    expect(functionBody(ledgerCode, 'writeFollow')).not.toMatch(/\bwriteAbsoluteScrollTop\(/);

    // Chokepoint reads transport from SCROLL_WRITE_CALLER_META at runtime.
    expect(functionBody(chokepointCode, 'writePlacement')).toMatch(/SCROLL_WRITE_CALLER_META\[caller\]\.transport/);

    // Grid calibration exercises the exact same writeRelativeScrollTop primitive.
    expect(gridCode).toContain('probeRelativeScrollTop(');
    expect(functionBody(ledgerCode, 'probeRelativeScrollTop')).toMatch(/\bwriteRelativeScrollTop\(/);

    // Only the three explicit reader/restore callers have absolute transport in the closed caller table.
    const absoluteCallers = Object.entries(SCROLL_WRITE_CALLER_META)
      .filter(([, meta]) => meta.transport === 'absolute')
      .map(([caller]) => caller)
      .sort();
    expect(absoluteCallers).toEqual(['forceStick', 'overlayScrollbar', 'requestBottom']);

    expect(ledgerCode).not.toMatch(/from\s+['"]\.\/(?:resolver|overlayScrollbar)['"]/);
    expect(springCode).not.toMatch(/\b(?:writeShift|writePlacement|writeRelativeStep|scrollBy)\b/);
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
