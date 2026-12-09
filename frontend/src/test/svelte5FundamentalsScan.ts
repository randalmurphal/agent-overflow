// Finds the Svelte 5 reactivity anti-patterns `lib/svelte5Fundamentals.static.test.ts`
// freezes, in .ts files, in both Svelte scripts and in Svelte markup.
//
// A site's key is `<path>|<enclosing symbol>|<rule>|<signature>`, with `#n` on
// the nth identical site inside one symbol, the same line-independent shape as
// `lifetimeSourceScan.ts`, whose script extraction and comparison this reuses.

import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { enclosingSymbol, scriptsOf, type Script } from './lifetimeSourceScan';

export type Rule =
  | 'noTickInEffect'
  | 'deepStatePayload'
  | 'noEffectStateSync'
  | 'noBindThisEffect'
  | 'coarseReactivity'
  | 'templateAlloc';

export interface Site {
  key: string;
  rule: Rule;
  path: string;
  line: number;
  symbol: string;
  signature: string;
}

export const RULE_POINTERS: Record<Rule, string> = {
  noTickInEffect:
    'Do not await tick() inside $effect: an effect already runs after the DOM update. Move DOM work into an {@attach} or the effect body itself.',
  deepStatePayload:
    'Hold arrays, records and typed arrays in $state.raw (or store.raw) and replace them wholesale, or use SvelteMap/SvelteSet for keyed mutation; deep $state proxies every element.',
  noEffectStateSync:
    'Do not copy state into local $state from an effect. Use $derived, or a writable $derived when the value also takes local edits.',
  noBindThisEffect:
    'Do not read a bind:this element from an effect. Use {@attach} on the element, which runs with the node and cleans up with it.',
  coarseReactivity:
    'Do not subscribe through a version counter or a bare reactive read. Track the key that changed with createKeyedSignalRegistry (lib/stores/keyedSignalRegistry.svelte.ts), SvelteMap/SvelteSet, or a $derived of the value itself.',
  templateAlloc:
    'Do not allocate in markup: derive the collection once with $derived (or a module constant) and read it in the template.',
};

// The one primitive that owns a version counter on purpose.
const COUNTER_OWNERS = new Set(['lib/stores/keyedSignalRegistry.svelte.ts']);

const MENTIONS = /\$effect|\$state|store\.(?:state|raw)|\bvoid\b|new\s+(?:Set|Map)\b|\.\.\.|\.(?:filter|map|sort)\s*\(|=\{\s*[[{]/;
const MARKUP_MENTIONS = /new\s+(?:Set|Map)\b|\.\.\.|\.(?:filter|map|sort)\s*\(/;
const TYPED_ARRAYS = new Set([
  'Int8Array', 'Uint8Array', 'Uint8ClampedArray', 'Int16Array', 'Uint16Array', 'Int32Array', 'Uint32Array',
  'Float32Array', 'Float64Array', 'BigInt64Array', 'BigUint64Array',
]);
const DEEP_TYPE_NAMES = new Set(['Array', 'ReadonlyArray', 'Record', ...TYPED_ARRAYS]);
// `slice` is left out: on a string it is how markup shortens text.
const ALLOCATING_METHODS = new Set(['filter', 'map', 'sort']);
// A `props` bag is handed whole to a component a host loads or picks.
const PASS_THROUGH_PROP = 'props';
const LAYOUT_READ = /^(?:offset|client|scroll)/;
const MEASURE_READ = /^(?:offset|client|scroll|inner|outer)[A-Z]/;
const MEASURE_CALLS = new Set(['getBoundingClientRect', 'getClientRects', 'getComputedStyle', 'matchMedia']);
const COMPONENT_NODES = new Set(['Component', 'SvelteComponent', 'SvelteSelf']);
const ELEMENT_NODES = new Set(['RegularElement', 'SvelteElement']);

const text = (node: ts.Node): string => node.getText().replace(/\s+/g, ' ');
const clip = (value: string, max = 48): string => (value.length > max ? `${value.slice(0, max - 1)}…` : value);

function unwrap(expr: ts.Expression): ts.Expression {
  let current = expr;
  while (ts.isParenthesizedExpression(current) || ts.isAsExpression(current) || ts.isSatisfiesExpression(current) || ts.isNonNullExpression(current)) {
    current = current.expression;
  }
  return current;
}

const isFunction = (node: ts.Node): node is ts.ArrowFunction | ts.FunctionExpression =>
  ts.isArrowFunction(node) || ts.isFunctionExpression(node);

/** `$effect` or `$effect.pre` when `fn` is the callback of that call. */
function effectRune(fn: ts.Node): string | null {
  const call = fn.parent;
  if (!call || !ts.isCallExpression(call) || call.arguments[0] !== fn) return null;
  const callee = text(call.expression);
  return callee === '$effect' || callee === '$effect.pre' ? callee : null;
}

function isUntrackCallback(fn: ts.Node): boolean {
  const call = fn.parent;
  return !!call && ts.isCallExpression(call) && call.arguments[0] === fn
    && ts.isIdentifier(call.expression) && call.expression.text === 'untrack';
}

/** The effect callback `node` runs in synchronously (through `untrack` callbacks only), if any. */
function syncEffect(node: ts.Node): ts.Node | null {
  for (let current = node.parent; current; current = current.parent) {
    if (!ts.isFunctionLike(current)) continue;
    if (isFunction(current) && effectRune(current)) return current;
    if (!isUntrackCallback(current)) return null;
  }
  return null;
}

/** Calls `visit` on each node `effect` runs synchronously: its body and its `untrack` callbacks. */
function walkSync(effect: ts.Node, visit: (node: ts.Node) => void): void {
  const step = (node: ts.Node): void => {
    if (node !== effect && isFunction(node) && !isUntrackCallback(node)) return;
    visit(node);
    ts.forEachChild(node, step);
  };
  step(effect);
}

/**
 * Whether an effect owns work a derived cannot: it returns a cleanup, calls
 * something for its effect (a load, a listener, focus, a scheduler), or
 * measures the DOM. Its local writes record that work.
 */
const owningWork = new WeakMap<ts.Node, boolean>();
function ownsWork(effect: ts.ArrowFunction | ts.FunctionExpression): boolean {
  let work = owningWork.get(effect);
  if (work === undefined) {
    work = findsWork(effect);
    owningWork.set(effect, work);
  }
  return work;
}

function findsWork(effect: ts.ArrowFunction | ts.FunctionExpression): boolean {
  if (!ts.isBlock(effect.body)) return !(ts.isBinaryExpression(effect.body) && isAssignmentOperator(effect.body.operatorToken.kind));
  let work = false;
  walkSync(effect, (node) => {
    if (work) return;
    if (ts.isReturnStatement(node) && node.expression) work = true;
    else if (ts.isExpressionStatement(node)) {
      let expr = unwrap(node.expression);
      if (ts.isVoidExpression(expr) || ts.isAwaitExpression(expr)) expr = unwrap(expr.expression);
      work = ts.isCallExpression(expr) && !(ts.isIdentifier(expr.expression) && expr.expression.text === 'untrack');
    } else if (ts.isCallExpression(node)) {
      const callee = node.expression;
      const name = ts.isPropertyAccessExpression(callee) ? callee.name.text : ts.isIdentifier(callee) ? callee.text : '';
      work = MEASURE_CALLS.has(name);
    } else if (ts.isPropertyAccessExpression(node)) {
      work = MEASURE_READ.test(node.name.text);
    }
  });
  return work;
}

/** Whether `write` sets a variable from its own value, a clamp or prune a derived would undo. */
function normalizes(write: ts.Node, name: string): boolean {
  if (!ts.isBinaryExpression(write)) return false;
  let found = false;
  walk(write.right, (node) => {
    if (ts.isIdentifier(node) && node.text === name && !(ts.isPropertyAccessExpression(node.parent) && node.parent.name === node)) found = true;
  });
  return found;
}

/** Whether any enclosing function is an effect callback. */
function anyEffect(node: ts.Node): boolean {
  for (let current = node.parent; current; current = current.parent) {
    if (isFunction(current) && effectRune(current)) return true;
  }
  return false;
}

function isDeepType(type: ts.TypeNode | undefined): boolean {
  if (!type) return false;
  if (ts.isArrayTypeNode(type) || ts.isTupleTypeNode(type)) return true;
  if (ts.isTypeReferenceNode(type)) return DEEP_TYPE_NAMES.has(type.typeName.getText());
  if (ts.isTypeLiteralNode(type)) return type.members.some(ts.isIndexSignatureDeclaration);
  if (ts.isUnionTypeNode(type) || ts.isIntersectionTypeNode(type)) return type.types.some(isDeepType);
  if (ts.isParenthesizedTypeNode(type) || ts.isTypeOperatorNode(type)) return isDeepType(type.type);
  return false;
}

function isDeepInit(init: ts.Expression | undefined): boolean {
  if (!init) return false;
  let current = init;
  while (ts.isParenthesizedExpression(current) || ts.isAsExpression(current) || ts.isSatisfiesExpression(current)) {
    if ((ts.isAsExpression(current) || ts.isSatisfiesExpression(current)) && isDeepType(current.type)) return true;
    current = current.expression;
  }
  if (ts.isArrayLiteralExpression(current)) return true;
  if (ts.isNewExpression(current)) return ts.isIdentifier(current.expression) && (current.expression.text === 'Array' || TYPED_ARRAYS.has(current.expression.text));
  if (ts.isCallExpression(current)) {
    const callee = text(current.expression);
    return callee === 'Array' || callee === 'Array.from' || callee === 'Array.of';
  }
  return false;
}

/** The deep-state payload of a `$state(...)` / `store.state(...)` call, or null. */
function deepState(call: ts.CallExpression): string | null {
  const callee = text(call.expression);
  let init: ts.Expression | undefined;
  if (callee === '$state') {
    init = call.arguments[0];
  } else if (callee === 'store.state') {
    const factory = call.arguments[0];
    init = factory && ts.isArrowFunction(factory) && !ts.isBlock(factory.body) ? factory.body : undefined;
  } else {
    return null;
  }
  const declared = ts.isVariableDeclaration(call.parent) || ts.isPropertyDeclaration(call.parent) ? call.parent.type : undefined;
  const typeArg = call.typeArguments?.[0];
  if (!isDeepType(typeArg) && !isDeepType(declared) && !isDeepInit(init)) return null;
  const type = typeArg ?? declared;
  return `${callee}${type ? `<${clip(text(type))}>` : ''}(${init ? clip(text(init)) : ''})`;
}

/** `a`, `a.b`, `a.b.c`: a read with no call in it. */
function isPlainRead(expr: ts.Expression): boolean {
  if (ts.isIdentifier(expr)) return true;
  return ts.isPropertyAccessExpression(expr) && isPlainRead(expr.expression);
}

/** The names a binding pattern (or a plain name) declares. */
function boundNames(name: ts.BindingName): string[] {
  if (ts.isIdentifier(name)) return [name.text];
  return name.elements.flatMap((element) => (ts.isOmittedExpression(element) ? [] : boundNames(element.name)));
}

/** The declaration `name` resolves to in the scopes enclosing `from`, if this file declares it. */
function declarationOf(name: string, from: ts.Node): ts.Node | null {
  for (let current = from.parent; current; current = current.parent) {
    if (ts.isFunctionLike(current)) {
      const param = current.parameters.find((p) => boundNames(p.name).includes(name));
      if (param) return param;
    }
    if (!ts.isBlock(current) && !ts.isSourceFile(current)) continue;
    for (const statement of current.statements) {
      if (ts.isVariableStatement(statement)) {
        const declaration = statement.declarationList.declarations.find((d) => boundNames(d.name).includes(name));
        if (declaration) return declaration;
      } else if ((ts.isFunctionDeclaration(statement) || ts.isClassDeclaration(statement)) && statement.name?.text === name) {
        return statement;
      } else if (ts.isImportDeclaration(statement) && statement.importClause) {
        const clause = statement.importClause;
        const named = clause.namedBindings;
        if (clause.name?.text === name
          || (named && ts.isNamespaceImport(named) && named.name.text === name)
          || (named && ts.isNamedImports(named) && named.elements.some((element) => element.name.text === name))) return statement;
      }
    }
  }
  return null;
}

const SIGNAL_DECLARATIONS = new Set(['$state', '$state.raw', '$derived', '$derived.by', '$props', 'store.state', 'store.raw']);

/** Whether `declaration`'s name is read anywhere in `scope` besides `except` and the declaration itself. */
function readElsewhere(name: string, scope: ts.Node, declaration: ts.VariableDeclaration, except: ts.Identifier): boolean {
  let found = false;
  walk(scope, (node) => {
    if (found || node === except || !ts.isIdentifier(node) || node.text !== name) return;
    if (declarationOf(name, node) !== declaration) return;
    const parent = node.parent;
    if (ts.isPropertyAccessExpression(parent) && parent.name === node) return;
    if (ts.isPropertyAssignment(parent) && parent.name === node) return;
    if (ts.isBindingElement(parent) && parent.propertyName === node) return;
    let owner: ts.Node = node;
    while (ts.isBindingElement(owner.parent) || ts.isObjectBindingPattern(owner.parent) || ts.isArrayBindingPattern(owner.parent)) owner = owner.parent;
    if (owner.parent === declaration && declaration.name === owner) return;
    found = true;
  });
  return found;
}

/**
 * Whether `id` names a plain binding: a parameter, an import, or a variable
 * no rune or store cell declares that is used besides this read. Reading one
 * bare subscribes to nothing, so `void reason;` that names an unused
 * parameter is not a tracking read. A local computed only to be discarded
 * (`const deps = [a.b, c]; void deps;`) is the tracking read moved into an
 * initializer, and a name this file does not declare stays suspect.
 */
function plainBinding(id: ts.Identifier): boolean {
  const declaration = declarationOf(id.text, id);
  if (!declaration) return false;
  if (!ts.isVariableDeclaration(declaration)) return true;
  const init = declaration.initializer ? unwrap(declaration.initializer) : undefined;
  if (init && ts.isCallExpression(init) && SIGNAL_DECLARATIONS.has(text(init.expression))) return false;
  return readElsewhere(id.text, declaration.parent.parent.parent, declaration, id);
}

function isAssignmentOperator(kind: ts.SyntaxKind): boolean {
  return kind >= ts.SyntaxKind.FirstAssignment && kind <= ts.SyntaxKind.LastAssignment;
}

function isIncrement(node: ts.Node): boolean {
  if (ts.isPrefixUnaryExpression(node) || ts.isPostfixUnaryExpression(node)) return node.operator === ts.SyntaxKind.PlusPlusToken;
  return ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.PlusEqualsToken
    && ts.isNumericLiteral(node.right) && node.right.text === '1';
}

/** The expression a write targets, for assignments and `++` / `--`. */
function writeTarget(node: ts.Node): ts.Expression | null {
  if (ts.isBinaryExpression(node) && isAssignmentOperator(node.operatorToken.kind)) return node.left;
  if ((ts.isPrefixUnaryExpression(node) || ts.isPostfixUnaryExpression(node))
    && (node.operator === ts.SyntaxKind.PlusPlusToken || node.operator === ts.SyntaxKind.MinusMinusToken)) {
    return node.operand;
  }
  return null;
}

interface Parsed {
  file: ts.SourceFile;
  script: Script;
}

interface Found {
  rule: Rule;
  node: ts.Node;
  signature: string;
  parsed: Parsed;
}

interface MarkupFound {
  rule: Rule;
  start: number;
  signature: string;
}

function walk(node: ts.Node, visit: (node: ts.Node) => void): void {
  visit(node);
  ts.forEachChild(node, (child) => walk(child, visit));
}

/** Names element `bind:this={name}` binds, and the props given non-constant literals, from Svelte markup. */
function scanMarkup(source: string): { bound: Set<string>; literalProps: MarkupFound[] } {
  const ast = parse(source, { modern: true });
  const bound = new Set<string>();
  const literalProps: MarkupFound[] = [];
  const isConstant = (expr: Record<string, unknown>): boolean => {
    if (expr.type === 'Literal') return true;
    if (expr.type === 'ArrayExpression') return (expr.elements as Array<Record<string, unknown> | null>).every((element) => element !== null && isConstant(element));
    if (expr.type === 'ObjectExpression') {
      return (expr.properties as Array<Record<string, unknown>>).every((property) =>
        property.type === 'Property' && !property.computed && isConstant(property.value as Record<string, unknown>));
    }
    return false;
  };
  const visit = (node: unknown): void => {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) {
      for (const child of node) visit(child);
      return;
    }
    const record = node as Record<string, unknown>;
    // Elements only: `{@attach}` cannot replace a component instance binding.
    if (ELEMENT_NODES.has(record.type as string)) {
      for (const attribute of record.attributes as Array<Record<string, unknown>>) {
        const expression = attribute.expression as Record<string, unknown> | undefined;
        if (attribute.type === 'BindDirective' && attribute.name === 'this' && expression?.type === 'Identifier') bound.add(expression.name as string);
      }
    }
    if (COMPONENT_NODES.has(record.type as string)) {
      for (const attribute of record.attributes as Array<Record<string, unknown>>) {
        const value = attribute.value as Record<string, unknown> | undefined;
        if (attribute.type !== 'Attribute' || attribute.name === PASS_THROUGH_PROP || !value || Array.isArray(value) || value.type !== 'ExpressionTag') continue;
        const expression = value.expression as Record<string, unknown>;
        if ((expression.type === 'ObjectExpression' || expression.type === 'ArrayExpression') && !isConstant(expression)) {
          const literal = source.slice(expression.start as number, expression.end as number).replace(/\s+/g, ' ');
          literalProps.push({ rule: 'templateAlloc', start: expression.start as number, signature: `prop ${attribute.name as string}=${clip(literal, 32)}` });
        }
      }
    }
    for (const [key, value] of Object.entries(record)) {
      if (key !== 'metadata' && key !== 'instance' && key !== 'module') visit(value);
    }
  };
  visit(ast.fragment);
  return { bound, literalProps };
}

function scanScripts(path: string, parsed: Parsed[], bound: Set<string>): Found[] {
  const found: Found[] = [];
  const tickNames = new Set<string>();
  const stateVars = new Set<string>();
  const counters = new Map<string, { node: ts.Node; parsed: Parsed; cell: boolean }>();
  const writes = new Map<string, ts.Node[]>();

  for (const entry of parsed) {
    if (entry.script.prefix === 'markup:') continue;
    walk(entry.file, (node) => {
      if (ts.isImportDeclaration(node) && ts.isStringLiteral(node.moduleSpecifier) && node.moduleSpecifier.text === 'svelte') {
        const named = node.importClause?.namedBindings;
        if (named && ts.isNamedImports(named)) {
          for (const element of named.elements) {
            if ((element.propertyName ?? element.name).text === 'tick') tickNames.add(element.name.text);
          }
        }
      }
      if (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name) && node.initializer && ts.isCallExpression(node.initializer)) {
        const call = node.initializer;
        const callee = text(call.expression);
        if (callee === '$state' || callee === '$state.raw') stateVars.add(node.name.text);
        const arg = call.arguments[0];
        const zero = (expr: ts.Node | undefined) => !!expr && ts.isNumericLiteral(expr) && expr.text === '0';
        if (callee === '$state' && zero(arg)) counters.set(node.name.text, { node, parsed: entry, cell: false });
        if ((callee === 'store.state' || callee === 'store.raw') && arg && ts.isArrowFunction(arg) && zero(arg.body)) {
          counters.set(node.name.text, { node, parsed: entry, cell: true });
        }
      }
    });
  }

  for (const entry of parsed) {
    const markup = entry.script.prefix === 'markup:';
    const boundReads = new Set<string>();
    walk(entry.file, (node) => {
      const target = writeTarget(node);
      if (target) {
        const name = ts.isIdentifier(target)
          ? target.text
          : ts.isPropertyAccessExpression(target) && target.name.text === 'current' && ts.isIdentifier(target.expression)
            ? `${target.expression.text}.current`
            : null;
        if (name) writes.set(name, [...(writes.get(name) ?? []), node]);
        const effect = !markup && ts.isIdentifier(target) && stateVars.has(target.text) ? syncEffect(node) : null;
        if (effect && isFunction(effect) && ts.isIdentifier(target) && !ownsWork(effect) && !normalizes(node, target.text)) {
          const operator = ts.isBinaryExpression(node) ? node.operatorToken.getText() : '++/--';
          found.push({ rule: 'noEffectStateSync', node, signature: `${target.text} ${operator}`, parsed: entry });
        }
      }
      if (markup) return;
      if (ts.isCallExpression(node)) {
        if (ts.isIdentifier(node.expression) && tickNames.has(node.expression.text) && anyEffect(node)) {
          found.push({ rule: 'noTickInEffect', node, signature: `${node.expression.text}()`, parsed: entry });
        }
        const deep = deepState(node);
        if (deep) found.push({ rule: 'deepStatePayload', node, signature: deep, parsed: entry });
      }
      if (ts.isExpressionStatement(node)) {
        const expr = node.expression;
        if (ts.isVoidExpression(expr) && isPlainRead(unwrap(expr.expression))) {
          const read = unwrap(expr.expression);
          if (!(ts.isPropertyAccessExpression(read) && LAYOUT_READ.test(read.name.text)) && !(ts.isIdentifier(read) && plainBinding(read))) {
            found.push({ rule: 'coarseReactivity', node, signature: `void ${text(read)}`, parsed: entry });
          }
        } else if (ts.isIdentifier(expr) && !plainBinding(expr)) {
          found.push({ rule: 'coarseReactivity', node, signature: `${expr.text};`, parsed: entry });
        }
      }
      if (ts.isIdentifier(node) && bound.has(node.text)) {
        const parent = node.parent;
        const isRead = !(ts.isPropertyAccessExpression(parent) && parent.name === node)
          && !(ts.isVariableDeclaration(parent) && parent.name === node)
          && !(ts.isBinaryExpression(parent) && parent.left === node && isAssignmentOperator(parent.operatorToken.kind));
        const effect = isRead ? syncEffect(node) : null;
        if (effect) {
          const rune = effectRune(effect) ?? '$effect';
          const dedupe = `${effect.pos}:${node.text}`;
          if (!boundReads.has(dedupe)) {
            boundReads.add(dedupe);
            found.push({ rule: 'noBindThisEffect', node, signature: `bind:this ${node.text} in ${rune}`, parsed: entry });
          }
        }
      }
    });
  }

  if (!COUNTER_OWNERS.has(path)) {
    for (const [name, counter] of counters) {
      const counted = writes.get(counter.cell ? `${name}.current` : name) ?? [];
      if (counted.length > 0 && counted.every(isIncrement)) {
        found.push({ rule: 'coarseReactivity', node: counter.node, signature: `counter ${name}`, parsed: counter.parsed });
      }
    }
  }

  for (const entry of parsed) {
    if (entry.script.prefix !== 'markup:') continue;
    const statement = entry.file.statements[0];
    const root = statement && ts.isExpressionStatement(statement) ? unwrap(statement.expression) : null;
    if (!root) continue;
    const visit = (node: ts.Node): void => {
      if (isFunction(node)) return;
      if (ts.isNewExpression(node) && ts.isIdentifier(node.expression) && (node.expression.text === 'Set' || node.expression.text === 'Map')) {
        found.push({ rule: 'templateAlloc', node, signature: `new ${node.expression.text}(…)`, parsed: entry });
      } else if (ts.isArrayLiteralExpression(node) && node.elements.some(ts.isSpreadElement)) {
        found.push({ rule: 'templateAlloc', node, signature: clip(text(node)), parsed: entry });
      } else if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression) && ALLOCATING_METHODS.has(node.expression.name.text)) {
        found.push({ rule: 'templateAlloc', node, signature: `${clip(text(node.expression.expression))}.${node.expression.name.text}()`, parsed: entry });
      }
      ts.forEachChild(node, visit);
    };
    visit(root);
  }
  return found;
}

/** The Svelte 5 anti-pattern sites in one source file, `path` relative to `src/`. */
export function scanSource(path: string, source: string): Site[] {
  if (!MENTIONS.test(source)) return [];
  const svelte = path.endsWith('.svelte');
  const markup = svelte ? scanMarkup(source) : { bound: new Set<string>(), literalProps: [] };
  const parsed: Parsed[] = scriptsOf(path, source, MARKUP_MENTIONS).map((script) => ({
    script,
    file: ts.createSourceFile(path, script.code, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS),
  }));
  const located = scanScripts(path, parsed, markup.bound).map((site) => ({
    rule: site.rule,
    signature: site.signature,
    symbol: site.parsed.script.prefix + enclosingSymbol(site.node),
    line: site.parsed.script.lineOffset + site.parsed.file.getLineAndCharacterOfPosition(site.node.getStart(site.parsed.file)).line + 1,
  }));
  for (const prop of markup.literalProps) {
    located.push({ rule: prop.rule, signature: prop.signature, symbol: 'markup:<top>', line: source.slice(0, prop.start).split('\n').length });
  }
  located.sort((a, b) => a.line - b.line);

  const seen = new Map<string, number>();
  return located.map((site) => {
    const base = `${path}|${site.symbol}|${site.rule}|${site.signature}`;
    const n = (seen.get(base) ?? 0) + 1;
    seen.set(base, n);
    return { key: n === 1 ? base : `${base}#${n}`, path, ...site };
  });
}

export function describeSite(site: Site): string {
  return `${site.path}:${site.line} in ${site.symbol}: ${site.signature}\n    key: ${site.key}\n    ${RULE_POINTERS[site.rule]}`;
}
