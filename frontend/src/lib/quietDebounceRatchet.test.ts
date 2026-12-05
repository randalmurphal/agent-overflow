import { describe, expect, it } from 'vitest';
import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { repoPath, scannedSources } from '../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/lib/**/*.{ts,svelte}', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts'],
  { query: '?raw', import: 'default', eager: true },
));

const forbidden = new Set(['debounce' + 'Timer', 'debounce' + 'Handle', 'clear' + 'Debounce']);

describe('quiet-edge debounce ratchet', () => {
  it('does not declare hand-rolled debounce state', () => {
    const offenders: string[] = [];
    for (const file of sources.files(/\.(?:ts|svelte)$/)) {
      const source = sources.text(file);
      if (![...forbidden].some((name) => source.includes(name))) continue;
      const scripts = file.endsWith('.svelte')
        ? (() => {
            const ast = parse(source);
            return [ast.instance, ast.module].flatMap((script) => script ? [source.slice(script.content.start, script.content.end)] : []);
          })()
        : [source];
      for (const script of scripts) {
        const ast = ts.createSourceFile(file + '.ts', script, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
        function visit(node: ts.Node): void {
          if ((ts.isVariableDeclaration(node) || ts.isFunctionDeclaration(node))
            && node.name && ts.isIdentifier(node.name) && forbidden.has(node.name.text)) {
            offenders.push(`${repoPath(file)}: ${node.name.text}`);
          }
          ts.forEachChild(node, visit);
        }
        visit(ast);
      }
    }
    expect(offenders).toEqual([]);
  });
});
