// The startup payload budget: the bytes of every asset `dist/index.html`
// loads before the app can paint (the entry script, its modulepreload links
// and its stylesheets), checked at the end of each production build.
//
// The budget is a band, not a ceiling. A build fails above
// `maxEagerBytes` in `eagerBudget.json`, so growth is a reviewed edit of
// that number, and fails more than `2 * EAGER_BUDGET_HEADROOM_BYTES` below
// it, so a saving is locked in by lowering the number instead of becoming
// room for the next regression. The failure prints the value to write.
//
// Raw bytes (the local loopback webview serves `dist` uncompressed; remote
// peers receive gzip-compressed assets). Lazy chunks are outside the budget;
// `src/lib/architecture.test.ts` (Rules 4d and 4e) keeps them lazy at the
// source.

import { readFile, stat } from 'node:fs/promises';
import * as path from 'node:path';

/** Half the band: a tightened budget sits this far above the build. */
export const EAGER_BUDGET_HEADROOM_BYTES = 32 * 1024;

/** Chunk names that load with their feature and never at startup. */
export const FORBIDDEN_EAGER_CHUNKS = ['terminal-vendor', 'mermaid', 'katex'] as const;

export interface EagerAsset {
  readonly path: string;
  readonly bytes: number;
}

export interface EagerMeasurement {
  readonly totalBytes: number;
  /** Largest first. */
  readonly assets: readonly EagerAsset[];
}

export interface EagerBudgetBuildConfig {
  readonly mode: string;
  readonly minify: boolean | string;
  readonly env: Readonly<Record<string, string | undefined>>;
}

const TAG = /<(script|link)\b([^>]*)>/gi;
const ATTRIBUTE = /([\w:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))/g;
const EAGER_LINK_RELS = new Set(['modulepreload', 'stylesheet']);
const EXTERNAL_URL = /^(?:[a-z][a-z\d+.-]*:|\/\/)/i;

/** The `dist`-relative paths of the assets `html` loads at startup, each once. */
export function eagerAssetPaths(html: string): string[] {
  const paths = new Set<string>();
  for (const tag of html.matchAll(TAG)) {
    const attributes = new Map<string, string>();
    for (const attribute of tag[2]!.matchAll(ATTRIBUTE)) {
      attributes.set(attribute[1]!.toLowerCase(), attribute[2] ?? attribute[3] ?? attribute[4]!);
    }
    const url = tag[1]!.toLowerCase() === 'script'
      ? attributes.get('src')
      : (attributes.get('rel') ?? '').toLowerCase().split(/\s+/).some((rel) => EAGER_LINK_RELS.has(rel))
        ? attributes.get('href')
        : undefined;
    if (url === undefined || EXTERNAL_URL.test(url)) continue;
    const local = path.posix.normalize(url.replace(/[?#].*$/, '').replace(/^\/+/, ''));
    if (local === '.' || local === '..' || local.startsWith('../')) {
      throw new Error(`index.html loads ${JSON.stringify(url)}, which is not a file inside dist`);
    }
    paths.add(local);
  }
  return [...paths];
}

/** Measure the startup assets of the build in `outDir`. */
export async function measureEagerBytes(outDir: string): Promise<EagerMeasurement> {
  const html = await readFile(path.join(outDir, 'index.html'), 'utf8');
  const paths = eagerAssetPaths(html);
  if (paths.length === 0) throw new Error(`${outDir}/index.html loads no local script or stylesheet`);
  const assets = await Promise.all(paths.map(async (asset) => ({
    path: asset,
    bytes: (await stat(path.join(outDir, asset))).size,
  })));
  assets.sort((a, b) => b.bytes - a.bytes || a.path.localeCompare(b.path));
  return { totalBytes: assets.reduce((sum, asset) => sum + asset.bytes, 0), assets };
}

/** Null when `measurement` is inside the band below `maxEagerBytes`, else why not. */
export function judgeEagerBudget(measurement: EagerMeasurement, maxEagerBytes: number): string | null {
  const band = 2 * EAGER_BUDGET_HEADROOM_BYTES;
  if (!Number.isSafeInteger(maxEagerBytes) || maxEagerBytes <= band) {
    return `maxEagerBytes must be an integer above ${band}, got ${JSON.stringify(maxEagerBytes)}`;
  }
  const forbidden = measurement.assets.filter((asset) =>
    FORBIDDEN_EAGER_CHUNKS.some((name) => path.posix.basename(asset.path).includes(name)));
  if (forbidden.length > 0) {
    return `index.html loads ${forbidden.map((asset) => asset.path).join(', ')} at startup. `
      + 'These chunks load with their feature; find the static import that pulled one in '
      + '(src/lib/architecture.test.ts Rules 4d and 4e name most).';
  }
  const total = measurement.totalBytes;
  if (total > maxEagerBytes) {
    const largest = measurement.assets.slice(0, 10).map((asset) => `  ${asset.bytes} B  ${asset.path}`).join('\n');
    return `Startup assets are ${total} B, ${total - maxEagerBytes} B over maxEagerBytes (${maxEagerBytes}) `
      + 'in scripts/eagerBudget.json. Load the new code lazily, or raise the budget in a reviewed change '
      + `if first paint needs it. Largest startup assets:\n${largest}`;
  }
  if (total < maxEagerBytes - band) {
    return `Startup assets are ${total} B, more than ${band} B under maxEagerBytes (${maxEagerBytes}). `
      + `Lock in the saving: set maxEagerBytes in scripts/eagerBudget.json to ${total + EAGER_BUDGET_HEADROOM_BYTES}.`;
  }
  return null;
}

/**
 * Null when the build is a shipping build, else why it is not checked: a
 * development or unminified build, or one with a `VITE_*` variable set,
 * which compiles diagnostics in. An empty value is unset (the harness
 * build passes `VITE_AGENT_OVERFLOW_UI_TRACE=` when tracing is off).
 */
export function shouldEnforceEagerBudget(config: EagerBudgetBuildConfig): string | null {
  if (config.mode !== 'production') return `mode ${config.mode}`;
  if (config.minify === false) return 'unminified';
  const variants = Object.entries(config.env).filter(([name, value]) => name.startsWith('VITE_') && value);
  if (variants.length > 0) return `${variants.map(([name]) => name).join(', ')} set`;
  return null;
}

/**
 * The Vite plugin. `closeBundle`, so every asset is on disk, and a build
 * that already failed is left to report its own error.
 */
export function eagerBudgetPlugin(budgetPath: string): {
  name: string;
  apply: 'build';
  configResolved: (config: { mode: string; root: string; build: { outDir: string; minify: boolean | string } }) => void;
  closeBundle: (error?: Error) => Promise<void>;
} {
  let outDir = '';
  let skip: string | null = null;
  return {
    name: 'agent-overflow:eager-budget',
    apply: 'build',
    configResolved(config) {
      outDir = path.resolve(config.root, config.build.outDir);
      skip = shouldEnforceEagerBudget({ mode: config.mode, minify: config.build.minify, env: process.env });
    },
    async closeBundle(error) {
      if (error) return;
      if (skip !== null) {
        console.info(`eager startup budget not checked: ${skip}`);
        return;
      }
      const { maxEagerBytes } = JSON.parse(await readFile(budgetPath, 'utf8')) as { maxEagerBytes: number };
      const failure = judgeEagerBudget(await measureEagerBytes(outDir), maxEagerBytes);
      if (failure !== null) throw new Error(failure);
    },
  };
}
