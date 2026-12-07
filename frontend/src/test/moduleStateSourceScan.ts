// Finds the module state under lib/stores/ that no createStore() owns, for
// `lib/moduleStateRatchet.test.ts`. Only top-level statements are read
// (class and factory instances are outside this static scan):
//
//   state       a binding initialized with `$state(...)` or `$state.raw(...)`
//   binding     any other `let` or `var`
//   collection  a `const` Map, Set, SvelteMap or SvelteSet made empty, or a
//               Map, Set, SvelteMap, SvelteSet, array or object literal the
//               file mutates
//   reset       an exported `reset...ForTest`, `clear...ForTest` or
//               `teardown...ForTest`
//
// A site's key is `<path>|<kind>|<name>`. Line numbers are not part of it,
// so unrelated edits do not churn the baseline; a rename is a new site.

import ts from 'typescript';

export type ModuleStateKind = 'state' | 'binding' | 'collection' | 'reset';

export interface ModuleStateSite {
  key: string;
  kind: ModuleStateKind;
  path: string;
  line: number;
  name: string;
}

export const MODULE_STATE_POINTER = 'Declare module state through createStore() from lib/utils/store.svelte.ts '
  + '(store.state / store.raw / store.value / store.collection); it resets itself between tests and needs no '
  + 'reset...ForTest export. State another primitive holds resets with store.onReset(). Timers and listeners go on store.lifetime.';

const RESET = /^(?:__)?(?:reset|clear|teardown)\w*ForTest$/;
const COLLECTIONS = new Set(['Map', 'Set', 'SvelteMap', 'SvelteSet']);
const MUTATORS = new Set(['set', 'add', 'delete', 'clear', 'push', 'pop', 'shift', 'unshift', 'splice', 'sort', 'reverse', 'fill']);

/** `expr` without type assertions, `satisfies`, `!` and parentheses. */
function unwrap(expr: ts.Expression): ts.Expression {
  while (
    ts.isAsExpression(expr) || ts.isSatisfiesExpression(expr) || ts.isTypeAssertionExpression(expr)
    || ts.isNonNullExpression(expr) || ts.isParenthesizedExpression(expr)
  ) expr = expr.expression;
  return expr;
}

function isRune(expr: ts.Expression): boolean {
  if (!ts.isCallExpression(expr)) return false;
  const callee = expr.expression;
  if (ts.isIdentifier(callee)) return callee.text === '$state';
  return ts.isPropertyAccessExpression(callee) && ts.isIdentifier(callee.expression)
    && callee.expression.text === '$state' && callee.name.text === 'raw';
}

/** A `new Map|Set|SvelteMap|SvelteSet(...)`, with whether it starts empty. */
function newCollection(expr: ts.Expression): { empty: boolean } | null {
  if (!ts.isNewExpression(expr) || !ts.isIdentifier(expr.expression) || !COLLECTIONS.has(expr.expression.text)) return null;
  return { empty: (expr.arguments?.length ?? 0) === 0 };
}

/** The root identifier of a property or element write target, unwrapping casts and parens. */
function mutatedRoot(expr: ts.Expression): string | null {
  let current = unwrap(expr);
  if (!ts.isPropertyAccessExpression(current) && !ts.isElementAccessExpression(current)) return null;
  while (ts.isPropertyAccessExpression(current) || ts.isElementAccessExpression(current)) {
    current = unwrap(current.expression);
  }
  return ts.isIdentifier(current) ? current.text : null;
}

/** The names `file` mutates in place: mutator calls, property/element assignments, `++`/`--`, and `delete`. */
function mutatedNames(file: ts.SourceFile): Set<string> {
  const names = new Set<string>();
  const visit = (node: ts.Node): void => {
    if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression) && MUTATORS.has(node.expression.name.text)) {
      const target = unwrap(node.expression.expression);
      if (ts.isIdentifier(target)) names.add(target.text);
    } else if (
      ts.isBinaryExpression(node)
      && node.operatorToken.kind >= ts.SyntaxKind.FirstAssignment
      && node.operatorToken.kind <= ts.SyntaxKind.LastAssignment
    ) {
      const root = mutatedRoot(node.left);
      if (root) names.add(root);
    } else if (
      (ts.isPrefixUnaryExpression(node) || ts.isPostfixUnaryExpression(node))
      && (node.operator === ts.SyntaxKind.PlusPlusToken || node.operator === ts.SyntaxKind.MinusMinusToken)
    ) {
      const root = mutatedRoot(node.operand);
      if (root) names.add(root);
    } else if (ts.isDeleteExpression(node)) {
      const root = mutatedRoot(node.expression);
      if (root) names.add(root);
    }
    ts.forEachChild(node, visit);
  };
  visit(file);
  return names;
}

function bindingNames(name: ts.BindingName, out: string[] = []): string[] {
  if (ts.isIdentifier(name)) out.push(name.text);
  else for (const element of name.elements) if (!ts.isOmittedExpression(element)) bindingNames(element.name, out);
  return out;
}

const exported = (node: ts.Node): boolean =>
  ts.canHaveModifiers(node) && (ts.getModifiers(node) ?? []).some((modifier) => modifier.kind === ts.SyntaxKind.ExportKeyword);

/** The unowned module state in one source file, `path` relative to `src/`. */
export function scanModuleState(path: string, source: string): ModuleStateSite[] {
  const file = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const sites: ModuleStateSite[] = [];
  let mutated: Set<string> | null = null;
  const add = (kind: ModuleStateKind, name: string, node: ts.Node): void => {
    sites.push({ key: `${path}|${kind}|${name}`, kind, path, name, line: file.getLineAndCharacterOfPosition(node.getStart(file)).line + 1 });
  };
  for (const statement of file.statements) {
    if (ts.isVariableStatement(statement)) {
      const isConst = (statement.declarationList.flags & ts.NodeFlags.Const) !== 0;
      for (const declaration of statement.declarationList.declarations) {
        const init = declaration.initializer && unwrap(declaration.initializer);
        const names = bindingNames(declaration.name);
        if (init && isRune(init)) {
          for (const name of names) add('state', name, declaration);
        } else if (!isConst) {
          for (const name of names) add('binding', name, declaration);
        } else if (init && ts.isIdentifier(declaration.name)) {
          const made = newCollection(init);
          const mutable = made !== null || ts.isArrayLiteralExpression(init) || ts.isObjectLiteralExpression(init);
          if (mutable && (made?.empty || (mutated ??= mutatedNames(file)).has(declaration.name.text))) {
            add('collection', declaration.name.text, declaration);
          }
        }
        if (exported(statement)) for (const name of names) if (RESET.test(name)) add('reset', name, declaration);
      }
    } else if (ts.isFunctionDeclaration(statement) && statement.name && exported(statement) && RESET.test(statement.name.text)) {
      add('reset', statement.name.text, statement);
    } else if (ts.isExportDeclaration(statement) && !statement.moduleSpecifier && statement.exportClause && ts.isNamedExports(statement.exportClause)) {
      for (const specifier of statement.exportClause.elements) if (RESET.test(specifier.name.text)) add('reset', specifier.name.text, specifier);
    }
  }
  return sites;
}

export function describeModuleState(site: ModuleStateSite): string {
  return `${site.path}:${site.line}: ${site.kind} ${site.name}\n    key: ${site.key}`;
}
