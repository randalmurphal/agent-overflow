// Freezes the Svelte 5 reactivity anti-patterns that remain in the tree and
// keeps the Svelte 4 APIs banned. New code follows the pointer printed under a
// site; a fixed site leaves the baseline in the same change.

import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../test/sourceScan';
import { compareToBaseline } from '../test/lifetimeSourceScan';
import { describeSite, RULE_POINTERS, scanSource, type Rule, type Site } from '../test/svelte5FundamentalsScan';
import baseline from '../test/svelte5FundamentalsBaseline.json';
import oxlintConfigText from '../../.oxlintrc.json?raw';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts', '!**/*.d.ts'],
  { query: '?raw', import: 'default', eager: true },
));

const keys = (sites: Site[]) => sites.map((site) => site.key);
const signatures = (sites: Site[], rule: Rule) => sites.filter((site) => site.rule === rule).map((site) => site.signature);

const component = (script: string, markup = '') => `<script lang="ts">\n${script}\n</script>\n${markup}`;

describe('svelte 5 fundamentals scan', () => {
  it('noTickInEffect: flags tick() under an effect, alias-aware, not member calls', () => {
    const sites = scanSource('lib/Sample.svelte', component(`
      import { tick as settle } from 'svelte';
      $effect(() => { void settle().then(focus); });
      $effect.pre(() => { queueMicrotask(() => settle()); });
      $effect(() => { timer.tick(); });
      function later() { return settle(); }
    `));
    expect(signatures(sites, 'noTickInEffect')).toEqual(['settle()', 'settle()']);
    expect(scanSource('lib/x.svelte.ts', `function tick() {}\n$effect(() => { tick(); });`)).toEqual([]);
  });

  it('deepStatePayload: flags arrays, records and typed arrays, permits raw, scalars and fixed objects', () => {
    const sites = scanSource('lib/x.svelte.ts', `
      let a = $state<Row[]>([]);
      let b: Record<string, number> = $state({});
      let c = $state(new Uint8Array(4));
      let d = $state({} as { [k: string]: boolean });
      const e = store.state(() => [] as string[]);
      let f = $state<Array<number> | null>(null);
      let ok1 = $state.raw<Row[]>([]);
      let ok2 = $state(0);
      let ok3 = $state({ open: false, label: '' });
      const ok4 = store.raw(() => [] as string[]);
    `);
    expect(signatures(sites, 'deepStatePayload')).toEqual([
      '$state<Row[]>([])',
      '$state<Record<string, number>>({})',
      '$state(new Uint8Array(4))',
      '$state({} as { [k: string]: boolean })',
      'store.state([] as string[])',
      '$state<Array<number> | null>(null)',
    ]);
  });

  it('noEffectStateSync: flags synchronous local state writes in effects, including untrack', () => {
    const sites = scanSource('lib/Sample.svelte', component(`
      let draft = $state('');
      let open = $state(false);
      let plain = '';
      $effect(() => { draft = source; });
      $effect.pre(() => { untrack(() => { open = false; }); });
      $effect(() => { const n = rows.map(f).length; if (n) draft = String(n); });
      $effect(() => { draft = row.draft; });
      $effect(() => {
        plain = source;
        el.addEventListener('x', () => { open = true; });
        const t = setTimeout(() => { draft = ''; });
        void load().then(() => { open = true; });
        return () => { open = false; };
      });
      function onclick() { draft = ''; }
    `));
    expect(signatures(sites, 'noEffectStateSync')).toEqual(['draft =', 'open =', 'draft =', 'draft =']);
  });

  it('noEffectStateSync: permits writes that record work a derived cannot do, and self-normalizing writes', () => {
    const sites = scanSource('lib/Sample.svelte', component(`
      let view = $state.raw(null);
      let loading = $state(false);
      let height = $state(0);
      let picked = $state.raw(new Set());
      $effect(() => { const v = open(id); view = v; return () => v.dispose(); });
      $effect(() => { loading = true; scheduler.request(); });
      $effect(() => { loading = true; void load(id).then(done); });
      $effect(() => { untrack(() => { loading = false; refresh(); }); });
      $effect(() => { const r = el.getBoundingClientRect(); height = r.height; });
      $effect(() => { height = window.innerHeight - top; });
      $effect.pre(() => { if (picked.size) picked = new Set([...picked].filter((id) => listed.has(id))); });
    `));
    expect(signatures(sites, 'noEffectStateSync')).toEqual([]);
  });

  it('noBindThisEffect: flags a bound element read synchronously in an effect, once per effect', () => {
    const sites = scanSource('lib/Sample.svelte', component(`
      let el: HTMLElement | undefined = $state();
      let anchor: HTMLElement | undefined = $state();
      $effect(() => { if (el) el.focus(); el?.scrollIntoView(); });
      $effect(() => { const off = () => anchor?.blur(); return off; });
      function show() { anchor?.focus(); }
    `, '<div bind:this={el}></div><button bind:this={anchor}></button>'));
    expect(signatures(sites, 'noBindThisEffect')).toEqual(['bind:this el in $effect']);
  });

  it('noBindThisEffect: skips component instances and reads in nested methods and functions', () => {
    const sites = scanSource('lib/Sample.svelte', component(`
      let list: Handle | undefined = $state();
      let el: HTMLElement | undefined = $state();
      $effect(() => list?.subscribe(f));
      $effect(() => register({ act() { el?.focus(); } }));
      $effect(() => { function later() { el?.focus(); } register(later); });
    `, '<List bind:this={list} /><svelte:element this="div" bind:this={el}></svelte:element>'));
    expect(signatures(sites, 'noBindThisEffect')).toEqual([]);
    expect(signatures(scanSource('lib/Sample.svelte', component('let el = $state();\n$effect(() => el?.focus());', '<svelte:element this="div" bind:this={el}></svelte:element>')), 'noBindThisEffect'))
      .toEqual(['bind:this el in $effect']);
  });

  it('coarseReactivity: flags bare reads and increment-only counters, not layout reads or the registry', () => {
    const source = `
      let generation = $state(0);
      let count = $state(0);
      const version = store.state(() => 0);
      const total = store.state(() => 0);
      export function bump() { generation += 1; version.current++; count = count * 2; total.current = 5; }
      export function read() { void generation; version; void el.offsetHeight; void load(); }
    `;
    const sites = scanSource('lib/x.svelte.ts', source);
    expect(signatures(sites, 'coarseReactivity')).toEqual(['counter generation', 'counter version', 'void generation', 'version;']);
    expect(signatures(scanSource('lib/stores/keyedSignalRegistry.svelte.ts', source), 'coarseReactivity'))
      .toEqual(['void generation', 'version;']);
  });

  it('coarseReactivity: flags a bare read of a signal binding, not of a parameter, import or plain local', () => {
    const sites = scanSource('lib/x.svelte.ts', `
      import { shared } from './y';
      let generation = $state(0);
      const doubled = $derived(generation * 2);
      const cell = store.raw(() => 0);
      const plain = new Map();
      export function noted(reason: string, { node }: { node: Element }) { void reason; void node; void shared; void plain; plain.clear(); }
      export function shadowed(generation: number) { void generation; generation; }
      export function tracked() { void generation; void doubled; cell; void unknown; }
      export function laundered() { const deps = [doubled, cell.current]; void deps; const { id: key } = row; void key; }
      export function used() { const seen = generation; void seen; return seen; }
    `);
    expect(signatures(sites, 'coarseReactivity')).toEqual(['void generation', 'void doubled', 'cell;', 'void unknown', 'void deps', 'void key']);
    const props = scanSource('lib/Sample.svelte', component(`
      let { open, label = '' }: Props = $props();
      const fixed = 'x';
      $effect(() => { void open; void label; void fixed; sync(fixed); });
    `));
    expect(signatures(props, 'coarseReactivity')).toEqual(['void open', 'void label']);
    expect(scanSource('lib/utils/plain.ts', 'export function enter(node: Element) { void node; return {}; }')).toEqual([]);
    const shadowed = scanSource('lib/Sample.svelte', component(`
      $effect(() => {
        const revision = pane.timelineRevision;
        void revision;
        return () => { const revision = later(); use(revision); };
      });
    `));
    expect(signatures(shadowed, 'coarseReactivity')).toEqual(['void revision']);
  });

  it('templateAlloc: flags markup allocations and literal props, not handlers, scripts or constants', () => {
    const sites = scanSource('lib/Sample.svelte', component(
      'const all = rows.filter(Boolean);',
      [
        '<Child checked={new Set()} items={[a, b]} opts={{ id }} fixed={{ size: 2 }} onpick={() => rows.map(f)} />',
        '<Child onpick={enabled ? () => rows.map(f) : undefined} />',
        '{#each rows.filter(keep) as row (row.id)}<i>{row.name.slice(0, 2) + row.tags.map(f).join()}</i>{/each}',
        '<Host props={{ open, onClose }} />',
        '<p title={[...tags].join()}>rows.map(f)</p>',
        '<!-- {new Map()} -->',
      ].join('\n'),
    ));
    expect(signatures(sites, 'templateAlloc')).toEqual([
      'new Set(…)',
      'prop items=[a, b]',
      'prop opts={ id }',
      'rows.filter()',
      'row.tags.map()',
      '[...tags]',
    ]);
  });

  it('templateAlloc: finds markup allocations spelled across whitespace', () => {
    const sites = scanSource('lib/Sample.svelte', '<Child checked={new\n  Set()} />\n{#each rows.filter (keep) as row}{/each}');
    expect(signatures(sites, 'templateAlloc')).toEqual(['new Set(…)', 'rows.filter()']);
  });

  it('keys sites by path, symbol, rule and signature, numbering repeats', () => {
    const sites = scanSource('lib/x.svelte.ts', 'export function f() { void a; void a; }');
    expect(keys(sites)).toEqual(['lib/x.svelte.ts|f|coarseReactivity|void a', 'lib/x.svelte.ts|f|coarseReactivity|void a#2']);
    expect(describeSite(sites[0])).toBe(`lib/x.svelte.ts:1 in f: void a\n    key: ${sites[0].key}\n    ${RULE_POINTERS.coarseReactivity}`);
  });
});

describe('svelte 5 fundamentals ratchet', () => {
  const sites = sources.files(/\.(?:ts|svelte)$/).flatMap((file) => scanSource(repoPath(file), sources.text(file)));
  const { unexpected, stale } = compareToBaseline(sites, baseline);

  it('adds no Svelte 5 anti-pattern site', () => {
    expect(
      unexpected.map(describeSite),
      'New anti-pattern sites. Follow the pointer under each site. A site that only moved or changed keeps its '
        + 'exemption by replacing its old key in src/test/svelte5FundamentalsBaseline.json with the key printed here.',
    ).toEqual([]);
  });

  it('keeps no baseline entry for a site that is gone', () => {
    expect(stale, 'Delete these keys from src/test/svelte5FundamentalsBaseline.json; the baseline only shrinks.').toEqual([]);
  });

  // Fully drained rules stay at zero: a new site cannot enter with its own
  // baseline entry.
  it.each(['noTickInEffect', 'deepStatePayload', 'noEffectStateSync', 'noBindThisEffect', 'templateAlloc'] as const)('holds %s at zero sites and zero baseline entries', (rule) => {
    expect(sites.filter((site) => site.rule === rule).map(describeSite)).toEqual([]);
    expect(baseline.filter((key) => key.split('|')[2] === rule)).toEqual([]);
  });

  it('keeps the baseline sorted and unique', () => {
    expect(baseline).toEqual([...new Set(baseline)].sort());
  });
});

describe('svelte 4 API bans', () => {
  const BANNED: Array<{ name: string; importNames?: string[] }> = [
    { name: 'svelte/store' },
    { name: 'svelte/legacy' },
    { name: 'svelte', importNames: ['createEventDispatcher', 'beforeUpdate', 'afterUpdate'] },
  ];
  type Paths = Array<{ name: string; importNames?: string[] }>;
  type RuleConfig = [string, { paths: Paths }];
  const config = JSON.parse(oxlintConfigText) as {
    rules: Record<string, RuleConfig>;
    overrides: Array<{ files: string[]; rules: Record<string, RuleConfig> }>;
  };

  // oxlint overrides replace a rule's options instead of merging them, so
  // every block that configures no-restricted-imports must repeat the bans.
  it('repeats every ban in each no-restricted-imports block of .oxlintrc.json', () => {
    const blocks = [
      { where: 'rules', rule: config.rules['no-restricted-imports'] },
      ...config.overrides.map((override) => ({ where: override.files.join(', '), rule: override.rules['no-restricted-imports'] })),
    ].filter((block) => block.rule !== undefined);
    expect(blocks.length).toBe(3);
    for (const { where, rule } of blocks) {
      const paths = rule[1].paths;
      for (const ban of BANNED) {
        const entry = paths.find((path) => path.name === ban.name && (ban.importNames === undefined) === (path.importNames === undefined));
        expect(entry, `${where}: missing the ${ban.name} ban`).toBeDefined();
        expect(entry?.importNames ?? []).toEqual(expect.arrayContaining(ban.importNames ?? []));
      }
    }
  });
});
