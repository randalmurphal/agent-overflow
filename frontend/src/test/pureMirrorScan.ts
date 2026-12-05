import { parse } from 'svelte/compiler';
import ts from 'typescript';

// Only flag expressions whose evaluation is visibly free of calls and writes.
// A call can acquire a resource or start a read even when its result is assigned.
function pureExpression(node: ts.Node): boolean {
  if (ts.isCallExpression(node) || ts.isNewExpression(node) || ts.isAwaitExpression(node)
    || ts.isPostfixUnaryExpression(node) || ts.isPrefixUnaryExpression(node) && (node.operator === ts.SyntaxKind.PlusPlusToken || node.operator === ts.SyntaxKind.MinusMinusToken)
    || ts.isBinaryExpression(node) && node.operatorToken.kind >= ts.SyntaxKind.FirstAssignment && node.operatorToken.kind <= ts.SyntaxKind.LastAssignment) return false;
  return ts.forEachChild(node, (child) => pureExpression(child) ? undefined : false) !== false;
}

export function findPureEffectMirrors(source: string): string[] {
  if (!source.includes('$effect') || !source.includes('$state')) return [];
  const component = parse(source, { modern: true });
  if (!component.instance) return [];
  const script = component.instance.content as unknown as { start: number; end: number };
  const file = ts.createSourceFile('component.ts', source.slice(script.start, script.end), ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const states = new Set<string>();
  const writes = new Map<string, number>();
  const candidates: string[] = [];
  const write = (name: string): void => { writes.set(name, (writes.get(name) ?? 0) + 1); };
  function visit(node: ts.Node): void {
    if (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name) && node.initializer && ts.isCallExpression(node.initializer)
      && (node.initializer.expression.getText(file) === '$state' || node.initializer.expression.getText(file) === '$state.raw')) states.add(node.name.text);
    if (ts.isBinaryExpression(node) && node.operatorToken.kind >= ts.SyntaxKind.FirstAssignment && node.operatorToken.kind <= ts.SyntaxKind.LastAssignment && ts.isIdentifier(node.left)) write(node.left.text);
    if ((ts.isPrefixUnaryExpression(node) || ts.isPostfixUnaryExpression(node)) && (node.operator === ts.SyntaxKind.PlusPlusToken || node.operator === ts.SyntaxKind.MinusMinusToken) && ts.isIdentifier(node.operand)) write(node.operand.text);
    if (ts.isCallExpression(node) && node.expression.getText(file) === '$effect' && node.arguments.length === 1) {
      const fn = node.arguments[0];
      if (ts.isArrowFunction(fn) && ts.isBlock(fn.body) && fn.body.statements.length === 1) {
        const stmt = fn.body.statements[0];
        if (ts.isExpressionStatement(stmt) && ts.isBinaryExpression(stmt.expression)
          && stmt.expression.operatorToken.kind === ts.SyntaxKind.EqualsToken && ts.isIdentifier(stmt.expression.left)
          && pureExpression(stmt.expression.right)) candidates.push(stmt.expression.left.text);
      }
    }
    ts.forEachChild(node, visit);
  }
  visit(file);

  // Template event handlers and bind directives can also mutate local state.
  // The compiler supplies ESTree expressions, so comments and nested syntax
  // cannot be mistaken for writes.
  function template(node: unknown): void {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) { for (const child of node) template(child); return; }
    const n = node as Record<string, unknown>;
    const target = (n.type === 'AssignmentExpression' ? n.left : n.type === 'UpdateExpression' ? n.argument : n.type === 'BindDirective' ? n.expression : null) as { type?: string; name?: string } | null;
    if (target?.type === 'Identifier' && target.name) write(target.name);
    for (const value of Object.values(n)) template(value);
  }
  template(component.fragment);
  return candidates.filter((name) => states.has(name) && writes.get(name) === 1);
}
