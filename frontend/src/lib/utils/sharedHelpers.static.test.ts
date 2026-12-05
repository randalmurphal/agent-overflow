import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,js,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}'],
  { query: '?raw', import: 'default', eager: true },
), { includeManual: true });

const ESCAPE_HTML_DECLARATION = /\b(?:function\s+escapeHtml\s*\(|const\s+escapeHtml\s*(?:=|:))/;
const THREE_ARGUMENT_CLAMP = /\b(?:function\s+clamp\s*\(|const\s+clamp\s*(?::\s*(?:\([^()]*\)\s*=>\s*[^=;\n]+|[^=;\n]+))?\s*=\s*(?:function\s*)?\()\s*[^(),]*,[^(),]*,\s*[A-Za-z_$][^(),]*,?(?:\s|\/\/[^\r\n]*|\/\*[\s\S]*?\*\/)*\)/s;

describe('shared helper declarations', () => {
  it.each([
    'function clamp(a: number, b: number, c: number) {}',
    'function clamp(\n  a: number,\n  b: number,\n  c: number,\n) {}',
    'function clamp(\n  a: number,\n  b: number,\n  c: number, // upper bound\n) {}',
    'function clamp(a: number, b: number, c: number, /* upper bound */) {}',
    'const clamp = (a: number, b: number, c: number) => a;',
    'const clamp: (value: number, min: number, max: number) => number = (value, min, max) => value;',
    'const clamp: Clamp = (value, min, max) => value;',
    'const clamp: (\n value: number,\n min: number,\n max: number,\n) => number = (\n value,\n min,\n max,\n) => value;',
    'const clamp = (\n  a: number,\n  b: number,\n  c: number,\n) => a;',
    'const clamp = (\n  a: number,\n  b: number,\n  c: number, // upper bound\n) => a;',
  ])('recognizes a three-argument declaration: %s', (source) => {
    expect(THREE_ARGUMENT_CLAMP.test(source)).toBe(true);
  });

  it.each([
    'function clamp(px: number) {}',
    'function clamp(px: number, bounds: Bounds) {}',
    'function clamp(px: number, bounds: Bounds,) {}',
    'function clamp(\n  px: number,\n  bounds: Bounds, // upper bound\n) {}',
    'function clamp(px: number, bounds: Bounds, /* upper bound */) {}',
    'const clamp: (px: number, bounds: Bounds) => number = (px, bounds) => px;',
    'const clamp: Clamp = (px, bounds) => px;',
    'const clamp = (\n  px: number,\n  bounds: Bounds, // upper bound\n) => px;',
  ])('permits domain wrappers: %s', (source) => {
    expect(THREE_ARGUMENT_CLAMP.test(source)).toBe(false);
  });

  it.each([
    'function escapeHtml(value: string) {}',
    'const escapeHtml = (value: string) => value;',
    'const escapeHtml: (value: unknown) => string = (value) => String(value);',
    'const escapeHtml: Escaper = (value) => value;',
  ])('recognizes an escapeHtml declaration: %s', (source) => {
    expect(ESCAPE_HTML_DECLARATION.test(source)).toBe(true);
  });

  it('keeps HTML escaping and three-argument clamps in their canonical modules', () => {
    const offenders: string[] = [];
    for (const file of sources.files(/\.(?:ts|js|svelte)$/)) {
      const path = repoPath(file);
      const source = sources.text(file);
      if (path !== 'lib/utils/html.ts' && ESCAPE_HTML_DECLARATION.test(source)) {
        offenders.push(`${path}: escapeHtml`);
      }
      if (path !== 'lib/utils/math.ts' && THREE_ARGUMENT_CLAMP.test(source)) {
        offenders.push(`${path}: three-argument clamp`);
      }
    }
    expect(offenders).toEqual([]);
  });
});
