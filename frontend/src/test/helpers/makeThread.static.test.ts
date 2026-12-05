import ts from 'typescript';
import { describe, expect, it } from 'vitest';

const sources = import.meta.glob<string>(
  ['/src/**/*.test.{ts,js}', '/src/test/**/*.{ts,js}', '!/src/test/helpers/makeThread.static.test.ts'],
  { query: '?raw', import: 'default', eager: true },
);

function declarations(file: string, source: string): number[] {
  if (!source.includes('makeThread')) return [];
  const parsed = ts.createSourceFile(file, source, ts.ScriptTarget.Latest, true);
  const lines: number[] = [];
  function visit(node: ts.Node): void {
    if ((ts.isFunctionDeclaration(node) && node.name?.text === 'makeThread') ||
      (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name) && node.name.text === 'makeThread' &&
        node.initializer && ts.isVariableDeclarationList(node.parent) && (node.parent.flags & ts.NodeFlags.Const))) {
      lines.push(parsed.getLineAndCharacterOfPosition(node.getStart(parsed)).line + 1);
    }
    ts.forEachChild(node, visit);
  }
  visit(parsed);
  return lines;
}

describe('shared makeThread helper', () => {
  it.each([
    'function makeThread(\n overrides: object = {},\n) {}',
    'const makeThread: Builder = (overrides) => overrides;',
    'const other = 1, makeThread = () => ({});',
  ])('recognizes declarations: %s', (source) => {
    expect(declarations('sample.ts', source)).toEqual([1]);
  });

  it('ignores imports, calls, comments and other names', () => {
    expect(declarations('sample.ts', "import { makeThread } from './chat'; // function makeThread() {}\nmakeThread(); function makeFixtureThread() {}")).toEqual([]);
  });

  it('keeps makeThread declarations in the shared helper', () => {
    expect(Object.keys(sources)).toContain('/src/test/integration/_helpers.ts');
    const offenders = Object.entries(sources).flatMap(([file, source]) =>
      file === '/src/test/helpers/chat.ts' ? [] : declarations(file, source).map((line) => `${file}:${line}`),
    );
    expect(offenders, "Import { makeThread } from '.../test/helpers/chat' instead of declaring it locally").toEqual([]);
  });
});
