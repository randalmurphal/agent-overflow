import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,js,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}'],
  { query: '?raw', import: 'default', eager: true },
), { includeManual: true });

const errorSources = import.meta.glob<string>(
  '/src/**/*.{ts,js,svelte}',
  { query: '?raw', import: 'default', eager: true },
);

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

function findErrorTernaries(file: string, source: string): number {
  if (!source.includes('instanceof')) return 0;
  let count = 0;
  const scan = (text: string): void => {
    const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      if (ts.isConditionalExpression(node)) {
        const condition = unwrapExpression(node.condition);
        const yes = unwrapExpression(node.whenTrue);
        const no = unwrapExpression(node.whenFalse);
        if (ts.isBinaryExpression(condition) && condition.operatorToken.kind === ts.SyntaxKind.InstanceOfKeyword &&
          ts.isPropertyAccessExpression(yes) && yes.name.text === 'message' &&
          ts.isCallExpression(no) && no.arguments.length === 1) {
          const left = unwrapExpression(condition.left);
          const right = unwrapExpression(condition.right);
          const receiver = unwrapExpression(yes.expression);
          const callee = unwrapExpression(no.expression);
          const arg = unwrapExpression(no.arguments[0]);
          if (ts.isIdentifier(left) && ts.isIdentifier(right) && right.text === 'Error' &&
            ts.isIdentifier(receiver) && ts.isIdentifier(callee) && callee.text === 'String' &&
            ts.isIdentifier(arg) && left.text === receiver.text && left.text === arg.text) count++;
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  };
  if (file.endsWith('.svelte')) {
    const ast = parse(source, { modern: true });
    for (const script of [ast.instance, ast.module]) {
      if (script) {
        const content = script.content as unknown as { start: number; end: number };
        scan(source.slice(content.start, content.end));
      }
    }
    const visit = (value: unknown): void => {
      if (!value || typeof value !== 'object') return;
      if (Array.isArray(value)) {
        for (const child of value) visit(child);
        return;
      }
      const node = value as Record<string, unknown>;
      if (node.type === 'ConditionalExpression' && typeof node.start === 'number' && typeof node.end === 'number') {
        scan(`(${source.slice(node.start, node.end)})`);
        return;
      }
      for (const child of Object.values(node)) visit(child);
    };
    visit(ast.fragment);
  } else {
    scan(source);
  }
  return count;
}

describe('shared error formatting', () => {
  it.each([
    ['sample.ts', 'const m = (err instanceof Error) ? (err.message) : (String(err));'],
    ['sample.ts', 'const m = (err) instanceof (Error) ? (err).message : (String)((err));'],
    ['sample.js', 'const m = error instanceof Error ? error.message : String(error);'],
    ['sample.svelte', '<script lang="ts">const m = err instanceof Error ? err.message : String(err);</script>'],
    ['sample.svelte', '<script lang="ts" generics="T extends Record<string, unknown>">const m = err instanceof Error ? err.message : String(err);</script>'],
    ['sample.svelte', '<p>{err instanceof Error ? err.message : String(err)}</p>'],
    ['sample.svelte', '<p>{`Failed: ${err instanceof Error ? err.message : String(err)}`}</p>'],
  ])('recognizes the duplicate in %s', (file, source) => {
    expect(findErrorTernaries(file, source)).toBe(1);
  });

  it('does not flag distinct expressions', () => {
    expect(findErrorTernaries('sample.ts', 'const m = err instanceof Error ? err.message : String(other);')).toBe(0);
    expect(findErrorTernaries('sample.svelte', '<p>{err instanceof Error ? err.message : "fallback"}</p>')).toBe(0);
  });

  it('uses errString from lib/utils/errors.ts instead of hand-rolled formatting', () => {
    const offenders = Object.entries(errorSources)
      .filter(([file, source]) => file !== '/src/lib/utils/errors.ts' && findErrorTernaries(file, source))
      .map(([file]) => file.slice('/src/'.length));
    expect(offenders, 'Use errString from lib/utils/errors.ts').toEqual([]);
  });
});
