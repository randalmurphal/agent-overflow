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
        if (target && ts.isStringLiteralLike(target)
          && (target.text.endsWith('/native/platform') || (target.text === './platform' && file.includes('/native/'))
            || target.text.endsWith('/frontendErrorCapture'))) {
          findings.push(`${file}:${tree.getLineAndCharacterOfPosition(node.getStart(tree)).line + 1}`);
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(tree);
  }
  expect(findings).toEqual([]);
});
