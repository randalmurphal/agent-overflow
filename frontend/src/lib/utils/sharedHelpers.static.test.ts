import ts from 'typescript';
import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,js,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}'],
  { query: '?raw', import: 'default', eager: true },
), { includeManual: true });

const SCRIPT_BLOCK_RE = /<script\b[^>]*>([\s\S]*?)<\/script>/gi;

function scriptBlocksOf(file: string, source: string): string[] {
  if (!file.endsWith('.svelte')) return [source];
  const blocks: string[] = [];
  for (const match of source.matchAll(SCRIPT_BLOCK_RE)) {
    blocks.push(match[1]);
  }
  return blocks;
}

function unwrapExpression(expr: ts.Expression): ts.Expression {
  let current = expr;
  while (true) {
    if (ts.isParenthesizedExpression(current) || ts.isAsExpression(current) || ts.isSatisfiesExpression(current)) {
      current = current.expression;
    } else {
      return current;
    }
  }
}

const HELPER_NAME_RE = /\b(?:escapeHtml|clamp)\b/;

function findHelperDeclarations(file: string, source: string): string[] {
  if (!HELPER_NAME_RE.test(source)) return [];
  const found: string[] = [];
  for (const block of scriptBlocksOf(file, source)) {
    const sf = ts.createSourceFile(file, block, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      if (ts.isFunctionDeclaration(node) && node.name) {
        if (node.name.text === 'escapeHtml') found.push('escapeHtml');
        if (node.name.text === 'clamp' && node.parameters.length === 3) found.push('three-argument clamp');
      } else if (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name)) {
        if (node.name.text === 'escapeHtml') {
          found.push('escapeHtml');
        } else if (node.name.text === 'clamp' && node.initializer) {
          const init = unwrapExpression(node.initializer);
          if ((ts.isArrowFunction(init) || ts.isFunctionExpression(init)) && init.parameters.length === 3) {
            found.push('three-argument clamp');
          }
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  }
  return found;
}

describe('shared helper declarations', () => {
  it.each([
    'function clamp(a: number, b: number, c: number) {}',
    'function clamp(\n  a: number,\n  b: number,\n  c: number,\n) {}',
    'function clamp(\n  a: number, /* mid */\n  b: number,\n  c: number, // upper bound\n) {}',
    'function clamp(a: number, /* , */ b: number, c: number, /* upper bound */) {}',
    'const clamp = (a: number, b: number, c: number) => a;',
    'const clamp: (value: number, min: number, max: number) => number = (value, min, max) => value;',
    'const clamp: Clamp = (value, min, max) => value;',
    'const clamp: (\n value: number,\n min: number,\n max: number,\n) => number = (\n value,\n min,\n max,\n) => value;',
    'const clamp = (\n  a: number,\n  b: number,\n  c: number,\n) => a;',
    'const clamp = (\n  a: number,\n  b: number,\n  c: number, // upper bound\n) => a;',
    'const clamp = function (a: number, b: number, c: number) { return a; };',
  ])('recognizes a three-argument declaration: %s', (source) => {
    expect(findHelperDeclarations('sample.ts', source)).toContain('three-argument clamp');
  });

  it.each([
    'function clamp(px: number) {}',
    'function clamp(px: number, bounds: Bounds) {}',
    'function clamp(px: number, bounds: Bounds,) {}',
    'function clamp(\n  px: number, /* , */\n  bounds: Bounds, // upper bound\n) {}',
    'function clamp(px: number, bounds: Bounds, /* upper bound */) {}',
    'const clamp: (px: number, bounds: Bounds) => number = (px, bounds) => px;',
    'const clamp: Clamp = (px, bounds) => px;',
    'const clamp = (\n  px: number,\n  bounds: Bounds, // upper bound\n) => px;',
  ])('permits domain wrappers: %s', (source) => {
    expect(findHelperDeclarations('sample.ts', source)).toEqual([]);
  });

  it.each([
    'function escapeHtml(value: string) {}',
    'const escapeHtml = (value: string) => value;',
    'const escapeHtml: (value: unknown) => string = (value) => String(value);',
    'const escapeHtml: Escaper = (value) => value;',
  ])('recognizes an escapeHtml declaration: %s', (source) => {
    expect(findHelperDeclarations('sample.ts', source)).toContain('escapeHtml');
  });

  it('keeps HTML escaping and three-argument clamps in their canonical modules', () => {
    const offenders: string[] = [];
    for (const file of sources.files(/\.(?:ts|js|svelte)$/)) {
      const path = repoPath(file);
      const found = findHelperDeclarations(file, sources.text(file));
      for (const kind of found) {
        if (kind === 'escapeHtml' && path === 'lib/utils/html.ts') continue;
        if (kind === 'three-argument clamp' && path === 'lib/utils/math.ts') continue;
        offenders.push(`${path}: ${kind}`);
      }
    }
    expect(offenders).toEqual([]);
  });
});
