// Freezes the timers, listeners, observers and monotonic-clock reads that no
// Lifetime (utils/lifetime.ts) or nowMs() (utils/clock.ts) owns. New code
// uses the primitives; a migrated site leaves the baseline in the same change.

import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../test/sourceScan';
import { compareToBaseline, describeSite, scanSource, SITE_POINTERS, type Site } from '../test/lifetimeSourceScan';
import baseline from '../test/lifetimeRatchetBaseline.json';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts', '!**/*.d.ts'],
  { query: '?raw', import: 'default', eager: true },
));

const keys = (sites: Site[]) => sites.map((site) => site.key);

describe('lifetime source scan', () => {
  it('finds each unowned kind and points at its primitive', () => {
    const sites = scanSource('lib/sample.ts', `
      export function arm(el: HTMLElement) {
        setTimeout(tick, 100);
        window.setInterval(tick, 1_000);
        el.addEventListener('click', onClick);
        new ResizeObserver(refit).observe(el);
        const t = performance.now();
        const u = typeof performance !== 'undefined' ? globalThis.performance.now() : Date.now();
      }
    `);
    expect(keys(sites)).toEqual([
      'lib/sample.ts|arm|timer|setTimeout(…, 100)',
      'lib/sample.ts|arm|timer|window.setInterval(…, 1_000)',
      "lib/sample.ts|arm|listener|el.addEventListener('click')",
      'lib/sample.ts|arm|observer|new ResizeObserver',
      'lib/sample.ts|arm.t|clock|performance.now()',
      "lib/sample.ts|arm.u|clock|typeof performance !== 'undefined'",
      'lib/sample.ts|arm.u|clock|globalThis.performance.now()',
    ]);
    expect(sites.map((site) => site.line)).toEqual([3, 4, 5, 6, 7, 8, 8]);
    expect(SITE_POINTERS.timer).toContain('lib/utils/lifetime.ts');
    expect(SITE_POINTERS.listener).toContain('life.listen()');
    expect(SITE_POINTERS.observer).toContain('life.observe(');
    expect(SITE_POINTERS.clock).toContain('lib/utils/clock.ts');
    expect(describeSite(sites[0])).toBe(`lib/sample.ts:3 in arm: setTimeout(…, 100)\n    key: ${sites[0].key}\n    ${SITE_POINTERS.timer}`);
  });

  it('ignores comments, strings and owned sites', () => {
    expect(scanSource('lib/sample.ts', `
      // setTimeout(tick, 1); el.addEventListener('click', f);
      /* new ResizeObserver(f); performance.now() */
      const doc = "window.addEventListener('resize', f)";
      life.timeout(tick, 1);
      life.listen(window, 'resize', refit);
      life.observe(new ResizeObserver(refit), el);
      signal.addEventListener('abort', onAbort, { once: true });
      const t = nowMs();
    `)).toEqual([]);
  });

  it('exempts only the primitive that owns a kind', () => {
    const source = 'setTimeout(f, 1); el.addEventListener("x", f); new MutationObserver(f); performance.now();';
    expect(keys(scanSource('lib/utils/lifetime.ts', source))).toEqual(['lib/utils/lifetime.ts|<top>|clock|performance.now()']);
    expect(scanSource('lib/utils/clock.ts', source).map((site) => site.kind)).toEqual(['timer', 'listener', 'observer']);
  });

  it('reads both Svelte scripts and the expressions in markup, not its text', () => {
    const sites = scanSource('lib/Sample.svelte', [
      '<script module>',
      '  const started = performance.now();',
      '</script>',
      '<script lang="ts">',
      '  $effect(() => {',
      "    window.addEventListener('resize', refit);",
      '  });',
      '</script>',
      '<p title="setTimeout(close, 10)">setTimeout(close, 10) new ResizeObserver(f)</p>',
      '<!-- window.addEventListener("x", f) -->',
      '<button onclick={() => setTimeout(close, 10)}>x</button>',
      "<div {@attach (node) => node.addEventListener('wheel', onWheel)}></div>",
      '{#if performance.now() > 0}<i></i>{/if}',
    ].join('\n'));
    expect(keys(sites)).toEqual([
      'lib/Sample.svelte|module:started|clock|performance.now()',
      "lib/Sample.svelte|<top>|listener|window.addEventListener('resize')",
      'lib/Sample.svelte|markup:<top>|timer|setTimeout(…, 10)',
      "lib/Sample.svelte|markup:<top>|listener|node.addEventListener('wheel')",
      'lib/Sample.svelte|markup:<top>|clock|performance.now()',
    ]);
    expect(sites.map((site) => site.line)).toEqual([2, 6, 11, 12, 13]);
  });

  it('numbers identical sites within one symbol', () => {
    const sites = scanSource('lib/sample.ts', 'function f() { el.addEventListener("x", a); el.addEventListener("x", b); }');
    expect(keys(sites)).toEqual([
      'lib/sample.ts|f|listener|el.addEventListener("x")',
      'lib/sample.ts|f|listener|el.addEventListener("x")#2',
    ]);
  });

  it('fails a new site, a swapped site and a moved site, and a stale baseline entry', () => {
    const before = scanSource('lib/sample.ts', 'function a() { el.addEventListener("x", f); }');
    const frozen = keys(before);
    expect(compareToBaseline(before, frozen)).toEqual({ unexpected: [], stale: [] });

    const added = scanSource('lib/sample.ts', 'function a() { el.addEventListener("x", f); el.addEventListener("x", g); }');
    expect(keys(compareToBaseline(added, frozen).unexpected)).toEqual(['lib/sample.ts|a|listener|el.addEventListener("x")#2']);

    const swapped = scanSource('lib/sample.ts', 'function a() { el.addEventListener("y", f); }');
    expect(compareToBaseline(swapped, frozen)).toEqual({ unexpected: swapped, stale: frozen });

    const moved = scanSource('lib/sample.ts', 'function b() { el.addEventListener("x", f); }');
    expect(compareToBaseline(moved, frozen)).toEqual({ unexpected: moved, stale: frozen });

    expect(compareToBaseline([], frozen)).toEqual({ unexpected: [], stale: frozen });
  });
});

describe('lifetime ratchet', () => {
  const sites = sources.files(/\.(?:ts|svelte)$/).flatMap((file) => scanSource(repoPath(file), sources.text(file)));
  const { unexpected, stale } = compareToBaseline(sites, baseline);

  it('adds no unowned timer, listener, observer or clock site', () => {
    expect(
      unexpected.map(describeSite),
      'New unowned sites. Use the primitive named under each site. A site that only moved or changed keeps its '
        + 'exemption by replacing its old key in src/test/lifetimeRatchetBaseline.json with the key printed here.',
    ).toEqual([]);
  });

  it('keeps no baseline entry for a site that is gone', () => {
    expect(stale, 'Delete these keys from src/test/lifetimeRatchetBaseline.json; the baseline only shrinks.').toEqual([]);
  });

  it('keeps the baseline sorted and unique', () => {
    expect(baseline).toEqual([...new Set(baseline)].sort());
  });
});
