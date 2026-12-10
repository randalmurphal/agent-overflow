// oxlint-disable-next-line no-restricted-imports -- builds and reads its own temporary bundle, not a repository file
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import viteConfigSource from '../../vite.config.ts?raw';
import {
  asciiBundlePlugin,
  findNonAsciiJsAssets,
  judgeAsciiJsAssets,
  scanBufferForNonAscii,
  shouldEnforceAsciiBundle,
} from '../../scripts/asciiBundle';

const roots: string[] = [];
afterEach(async () => {
  await Promise.all(roots.splice(0).map((root) => rm(root, { recursive: true, force: true })));
});

async function dist(files: Record<string, string | Buffer>): Promise<string> {
  const root = await mkdtemp(join(tmpdir(), 'ao-ascii-bundle-'));
  roots.push(root);
  for (const [file, content] of Object.entries(files)) {
    await mkdir(join(root, file, '..'), { recursive: true });
    await writeFile(join(root, file), content);
  }
  return root;
}

describe('scanBufferForNonAscii', () => {
  it('returns null for pure 7-bit ASCII including JS unicode escapes', () => {
    const buf = Buffer.from('export const s = "\\u2026 \\u00b7 \\u2192 \\u{1f680}";\n', 'utf8');
    expect(scanBufferForNonAscii(buf)).toBeNull();
  });

  it('detects a UTF-8 BOM (U+FEFF)', () => {
    const buf = Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), Buffer.from('console.log(1);')]);
    expect(scanBufferForNonAscii(buf)).toEqual({
      nonAsciiBytes: 3,
      firstOffset: 0,
      firstCodePoint: 'U+FEFF',
    });
  });

  it('detects raw non-ASCII punctuation and supplementary-plane emoji', () => {
    expect(scanBufferForNonAscii(Buffer.from('const x = "a…b";', 'utf8'))).toEqual({
      nonAsciiBytes: 3,
      firstOffset: 12,
      firstCodePoint: 'U+2026',
    });
    expect(scanBufferForNonAscii(Buffer.from('const e = "🚀";', 'utf8'))).toEqual({
      nonAsciiBytes: 4,
      firstOffset: 11,
      firstCodePoint: 'U+1F680',
    });
  });
});

describe('findNonAsciiJsAssets and judgeAsciiJsAssets', () => {
  it('scans nested JS files and ignores non-JS assets', async () => {
    const root = await dist({
      'assets/index.js': 'export const ok = "\\u2026";',
      'assets/nested/chunk.mjs': 'export const arrow = "\\u2192";',
      'assets/style.css': 'body::after { content: "…"; }',
      'assets/icon.png': Buffer.from([0x89, 0x50, 0x4e, 0x47]),
    });
    const findings = await findNonAsciiJsAssets(root);
    expect(findings).toEqual([]);
    expect(judgeAsciiJsAssets(findings)).toBeNull();
  });

  it('reports every JS chunk containing non-ASCII bytes', async () => {
    const root = await dist({
      'assets/clean.js': 'export const a = 1;',
      'assets/bom.js': Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), Buffer.from('export const b = 2;')]),
      'assets/ellipsis.js': 'export const c = "loading…";',
    });
    const findings = await findNonAsciiJsAssets(root);
    expect(findings).toEqual([
      { path: 'assets/bom.js', nonAsciiBytes: 3, firstOffset: 0, firstCodePoint: 'U+FEFF' },
      { path: 'assets/ellipsis.js', nonAsciiBytes: 3, firstOffset: 25, firstCodePoint: 'U+2026' },
    ]);
    const failure = judgeAsciiJsAssets(findings);
    expect(failure).toContain('6 non-ASCII byte(s) across 2 file(s)');
    expect(failure).toContain('assets/bom.js: 3 non-ASCII byte(s), first U+FEFF at offset 0');
    expect(failure).toContain('assets/ellipsis.js: 3 non-ASCII byte(s), first U+2026 at offset 25');
  });

  it('fails if outDir has no JS files', async () => {
    const root = await dist({ 'index.html': '<!doctype html>' });
    await expect(findNonAsciiJsAssets(root)).rejects.toThrow(/contains no emitted JS assets/);
  });
});

describe('shouldEnforceAsciiBundle', () => {
  it('enforces on minified builds and skips only unminified builds', () => {
    expect(shouldEnforceAsciiBundle({ minify: 'oxc' })).toBeNull();
    expect(shouldEnforceAsciiBundle({ minify: true })).toBeNull();
    expect(shouldEnforceAsciiBundle({ minify: false })).toBe('unminified');
  });
});

describe('asciiBundlePlugin', () => {
  async function run(files: Record<string, string | Buffer>, options: { minify?: boolean | string; error?: Error } = {}): Promise<void> {
    const root = await dist(files);
    const plugin = asciiBundlePlugin();
    plugin.configResolved({ root, build: { outDir: '.', minify: options.minify ?? 'oxc' } });
    await plugin.closeBundle(options.error);
  }

  it('passes pure ASCII JS and fails when a non-ASCII byte slips in', async () => {
    await expect(run({ 'assets/app.js': 'export const s = "\\u2026";' })).resolves.toBeUndefined();
    await expect(run({ 'assets/app.js': 'export const s = "…";' })).rejects.toThrow(/U\+2026/);
  });

  it('leaves failed or unminified builds alone', async () => {
    await expect(run({ 'assets/app.js': '/* — */' }, { error: new Error('boom') })).resolves.toBeUndefined();
    await expect(run({ 'assets/app.js': '/* — */' }, { minify: false })).resolves.toBeUndefined();
  });
});

it('configures Rolldown ASCII charset and installs asciiBundlePlugin in vite.config.ts', () => {
  expect(viteConfigSource).toMatch(/charset:\s*["']ascii["']/);
  expect(viteConfigSource).toContain('asciiBundlePlugin()');
});
