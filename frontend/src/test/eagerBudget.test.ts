// oxlint-disable-next-line no-restricted-imports -- builds and reads its own temporary bundle, not a repository file
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
// Imported, so `vitest --changed` selects this file when the budget changes.
import budget from '../../scripts/eagerBudget.json';
import {
  EAGER_BUDGET_HEADROOM_BYTES,
  eagerAssetPaths,
  eagerBudgetPlugin,
  judgeEagerBudget,
  measureEagerBytes,
  shouldEnforceEagerBudget,
  type EagerMeasurement,
} from '../../scripts/eagerBudget';

const BAND = 2 * EAGER_BUDGET_HEADROOM_BYTES;
const MAX = 1_000_000;

const roots: string[] = [];
afterEach(async () => {
  await Promise.all(roots.splice(0).map((root) => rm(root, { recursive: true, force: true })));
});

/** A built `dist` with `html` as its index and `files` (path → size) beside it. */
async function dist(html: string | null, files: Record<string, number> = {}): Promise<string> {
  const root = await mkdtemp(join(tmpdir(), 'ao-eager-budget-'));
  roots.push(root);
  if (html !== null) await writeFile(join(root, 'index.html'), html);
  for (const [file, size] of Object.entries(files)) {
    await mkdir(join(root, file, '..'), { recursive: true });
    await writeFile(join(root, file), Buffer.alloc(size));
  }
  return root;
}

function measurement(totalBytes: number, paths = ['assets/index.js']): EagerMeasurement {
  return { totalBytes, assets: paths.map((path, at) => ({ path, bytes: at === 0 ? totalBytes : 0 })) };
}

describe('eagerAssetPaths', () => {
  it('reads the entry script, modulepreload and stylesheet links, each once', () => {
    expect(eagerAssetPaths(`<!doctype html><html><head>
      <script type="module" crossorigin src="/assets/index-a.js"></script>
      <link rel="modulepreload" crossorigin href="/assets/panes-b.js">
      <link href='./assets/vendor-c.js' rel='modulepreload'>
      <link rel=stylesheet href=/assets/index-d.css?v=1>
      <link rel="modulepreload" href="/assets/panes-b.js">
      <link rel="icon" href="/favicon.svg">
      <link rel="preconnect" href="https://fonts.example">
      <script src="https://cdn.example/x.js"></script>
      <script src="//cdn.example/y.js"></script>
      <link rel="stylesheet" href="data:text/css,a{}">
      <script>window.inline = true;</script>
    </head><body><div id="app"></div></body></html>`)).toEqual([
      'assets/index-a.js',
      'assets/panes-b.js',
      'assets/vendor-c.js',
      'assets/index-d.css',
    ]);
  });

  it('refuses a path outside dist', () => {
    expect(() => eagerAssetPaths('<script src="../secret.js"></script>')).toThrow(/not a file inside dist/);
    expect(() => eagerAssetPaths('<script src="/assets/../../secret.js"></script>')).toThrow(/not a file inside dist/);
    expect(() => eagerAssetPaths('<script src=""></script>')).toThrow(/not a file inside dist/);
  });
});

describe('measureEagerBytes', () => {
  it('sums the startup assets, largest first', async () => {
    const root = await dist(
      '<script src="/assets/a.js"></script><link rel="stylesheet" href="/assets/b.css"><link rel="modulepreload" href="/assets/c.js">',
      { 'assets/a.js': 10, 'assets/b.css': 30, 'assets/c.js': 20, 'assets/lazy.js': 1000 },
    );
    expect(await measureEagerBytes(root)).toEqual({
      totalBytes: 60,
      assets: [
        { path: 'assets/b.css', bytes: 30 },
        { path: 'assets/c.js', bytes: 20 },
        { path: 'assets/a.js', bytes: 10 },
      ],
    });
  });

  it('fails without an index, without a startup asset, or with a missing one', async () => {
    await expect(measureEagerBytes(await dist(null))).rejects.toThrow(/index\.html/);
    await expect(measureEagerBytes(await dist('<div id="app"></div>'))).rejects.toThrow(/loads no local script/);
    await expect(measureEagerBytes(await dist('<script src="/assets/gone.js"></script>'))).rejects.toThrow(/gone\.js/);
  });
});

describe('judgeEagerBudget', () => {
  it('passes inside the band below the budget', () => {
    expect(judgeEagerBudget(measurement(MAX), MAX)).toBeNull();
    expect(judgeEagerBudget(measurement(MAX - BAND), MAX)).toBeNull();
  });

  it('fails over the budget, naming the excess and the largest assets', () => {
    const failure = judgeEagerBudget(measurement(MAX + 1, ['assets/index.js', 'assets/b.js']), MAX);
    expect(failure).toContain('1 B over maxEagerBytes (1000000)');
    expect(failure).toContain(`${MAX + 1} B  assets/index.js`);
  });

  it('fails under the band, naming the budget to write', () => {
    expect(judgeEagerBudget(measurement(MAX - BAND - 1), MAX))
      .toContain(`set maxEagerBytes in scripts/eagerBudget.json to ${MAX - BAND - 1 + EAGER_BUDGET_HEADROOM_BYTES}`);
  });

  it('fails on a chunk that loads with its feature', () => {
    for (const chunk of ['assets/terminal-vendor-x.js', 'assets/mermaid.core-y.js', 'assets/katex-z.css']) {
      expect(judgeEagerBudget(measurement(MAX, ['assets/index.js', chunk]), MAX)).toContain(`loads ${chunk} at startup`);
    }
  });

  it('refuses a budget that is not an integer above the band', () => {
    for (const max of [BAND, 1.5 * BAND + 0.5, Number.NaN]) {
      expect(judgeEagerBudget(measurement(MAX), max)).toContain('maxEagerBytes must be an integer');
    }
  });
});

describe('shouldEnforceEagerBudget', () => {
  const production = { mode: 'production', minify: 'oxc', env: {} };

  it('checks a shipping build', () => {
    expect(shouldEnforceEagerBudget(production)).toBeNull();
    expect(shouldEnforceEagerBudget({ ...production, minify: true })).toBeNull();
    expect(shouldEnforceEagerBudget({ ...production, env: { AO_SOURCEMAP: '1', AO_RELEASE_BUILD: '1' } })).toBeNull();
    // The harness build passes the trace switches empty when they are off.
    expect(shouldEnforceEagerBudget({
      ...production,
      env: { VITE_AGENT_OVERFLOW_UI_TRACE: '', VITE_AGENT_OVERFLOW_UI_ORACLES: '' },
    })).toBeNull();
  });

  it('skips a development, unminified or diagnostic build', () => {
    expect(shouldEnforceEagerBudget({ ...production, mode: 'development' })).toBe('mode development');
    expect(shouldEnforceEagerBudget({ ...production, minify: false })).toBe('unminified');
    expect(shouldEnforceEagerBudget({ ...production, env: { VITE_AGENT_OVERFLOW_UI_TRACE: '1' } }))
      .toBe('VITE_AGENT_OVERFLOW_UI_TRACE set');
  });
});

describe('eagerBudgetPlugin', () => {
  async function run(maxEagerBytes: number, options: { mode?: string; error?: Error } = {}): Promise<void> {
    const root = await dist('<script src="/assets/a.js"></script>', { 'assets/a.js': MAX });
    await writeFile(join(root, 'budget.json'), JSON.stringify({ maxEagerBytes }));
    const plugin = eagerBudgetPlugin(join(root, 'budget.json'));
    plugin.configResolved({ mode: options.mode ?? 'production', root, build: { outDir: '.', minify: 'oxc' } });
    await plugin.closeBundle(options.error);
  }

  it('fails the build outside the band and passes inside it', async () => {
    vi.stubEnv('VITE_AGENT_OVERFLOW_UI_TRACE', '');
    await expect(run(MAX)).resolves.toBeUndefined();
    await expect(run(MAX - 1)).rejects.toThrow(/1 B over maxEagerBytes/);
    await expect(run(MAX + BAND + 1)).rejects.toThrow(/Lock in the saving/);
  });

  it('leaves a failed or diagnostic build alone', async () => {
    await expect(run(MAX - 1, { error: new Error('boom') })).resolves.toBeUndefined();
    const info = vi.spyOn(console, 'info').mockImplementation(() => {});
    await expect(run(MAX - 1, { mode: 'development' })).resolves.toBeUndefined();
    expect(info).toHaveBeenCalledWith('eager startup budget not checked: mode development');
    vi.stubEnv('VITE_AGENT_OVERFLOW_UI_TRACE', '1');
    await expect(run(MAX - 1)).resolves.toBeUndefined();
  });
});

it('commits a budget the build can be judged against', () => {
  expect(Object.keys(budget)).toEqual(['maxEagerBytes']);
  expect(judgeEagerBudget(measurement(budget.maxEagerBytes), budget.maxEagerBytes)).toBeNull();
});
