import ts from 'typescript';
import { expect, it } from 'vitest';

const tests = import.meta.glob<string>('/src/**/*.test.ts', { query: '?raw', import: 'default', eager: true });

it('does not mock the runtime platform or frontend diagnostic capture', () => {
  const findings: string[] = [];
  expect(Object.keys(tests).length).toBeGreaterThan(0);
  for (const [file, text] of Object.entries(tests)) {
    if (!text.includes('frontendErrorCapture') && !text.includes('platform')) continue;
    if (!text.includes('mock') && !text.includes('doMock')) continue;
    const tree = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true);
    const visit = (node: ts.Node): void => {
      if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression)
        && node.expression.expression.getText(tree) === 'vi'
        && (node.expression.name.text === 'mock' || node.expression.name.text === 'doMock')) {
        const argument = node.arguments[0];
        const target = argument && ts.isCallExpression(argument)
          && argument.expression.kind === ts.SyntaxKind.ImportKeyword ? argument.arguments[0] : argument;
        if (target && ts.isStringLiteralLike(target)) {
          const specifier = target.text.endsWith('.ts') ? target.text.slice(0, -3) : target.text;
          if (specifier.endsWith('/native/platform') || (specifier === './platform' && file.includes('/native/'))
            || specifier.endsWith('/frontendErrorCapture')) {
            findings.push(`${file}:${tree.getLineAndCharacterOfPosition(node.getStart(tree)).line + 1}`);
          }
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(tree);
  }
  expect(findings).toEqual([]);
});
