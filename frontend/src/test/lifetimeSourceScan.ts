// Finds the timer, listener, observer and monotonic-clock sites that no
// Lifetime or nowMs() owns, for `lib/lifetimeRatchet.test.ts`: in .ts files,
// in both Svelte scripts and in the script expressions of Svelte markup.
//
// A site's key is `<path>|<enclosing symbol>|<kind>|<signature>`, with `#n`
// on the nth identical site inside one symbol. Line numbers are not part of
// it, so unrelated edits do not churn the baseline, but a site that changes
// event type, delay, receiver or enclosing function is a different site.

import ts from 'typescript';
import { parse } from 'svelte/compiler';

export type SiteKind = 'timer' | 'listener' | 'observer' | 'clock';

export interface Site {
  key: string;
  kind: SiteKind;
  path: string;
  line: number;
  symbol: string;
  signature: string;
}

export const SITE_POINTERS: Record<SiteKind, string> = {
  timer: 'Own the timer with life.timeout() / life.interval() from lib/utils/lifetime.ts (or use utils/debounce.ts, utils/refreshScheduler.ts, stores/minuteClock.svelte.ts).',
  listener: 'Own the listener with life.listen() from lib/utils/lifetime.ts (a page-lifetime listener in a startup function that owns a Lifetime, like stores/idleMemoryTrim.ts#startIdleMemoryTrim), or use a declarative Svelte handler or <svelte:window>.',
  observer: 'Own the observer with life.observe(new XObserver(...), target) from lib/utils/lifetime.ts.',
  clock: 'Read monotonic time with nowMs() from lib/utils/clock.ts.',
};

// The primitives own the raw APIs they wrap.
const OWNERS: Record<string, SiteKind[]> = {
  'lib/utils/lifetime.ts': ['timer', 'listener', 'observer'],
  'lib/utils/clock.ts': ['clock'],
  'lib/utils/debounce.ts': ['timer'],
  'lib/utils/refreshScheduler.ts': ['timer'],
};

const MENTIONS = /setTimeout|setInterval|addEventListener|Observer|performance/;
const TIMERS = new Set(['setTimeout', 'setInterval']);
const OBSERVERS = new Set(['ResizeObserver', 'IntersectionObserver', 'MutationObserver', 'PerformanceObserver']);
const GLOBALS = new Set(['window', 'globalThis', 'self']);

const text = (node: ts.Node): string => node.getText().replace(/\s+/g, ' ');

/** `name` or `window.name` / `globalThis.name` / `self.name`. */
function globalName(expr: ts.Expression): string | null {
  if (ts.isIdentifier(expr)) return expr.text;
  if (ts.isPropertyAccessExpression(expr) && ts.isIdentifier(expr.expression) && GLOBALS.has(expr.expression.text)) {
    return expr.name.text;
  }
  return null;
}

function declaredName(node: ts.Node): string | null {
  if (ts.isConstructorDeclaration(node)) return 'constructor';
  if (
    ts.isFunctionDeclaration(node) || ts.isFunctionExpression(node) || ts.isClassDeclaration(node)
    || ts.isMethodDeclaration(node) || ts.isGetAccessorDeclaration(node) || ts.isSetAccessorDeclaration(node)
    || ts.isPropertyDeclaration(node) || ts.isVariableDeclaration(node) || ts.isPropertyAssignment(node)
  ) {
    const name = node.name;
    if (name && (ts.isIdentifier(name) || ts.isStringLiteral(name) || ts.isPrivateIdentifier(name))) return name.text;
  }
  return null;
}

export function enclosingSymbol(node: ts.Node): string {
  const names: string[] = [];
  for (let current = node.parent; current; current = current.parent) {
    const name = declaredName(current);
    if (name) names.push(name);
  }
  return names.reverse().join('.') || '<top>';
}

/** Whether `node` is the observer argument of an `x.observe(node, ...)` call. */
function ownedObserver(node: ts.NewExpression): boolean {
  const parent = node.parent;
  return ts.isCallExpression(parent) && parent.arguments[0] === node
    && ts.isPropertyAccessExpression(parent.expression) && parent.expression.name.text === 'observe';
}

function classify(node: ts.Node): { kind: SiteKind; signature: string } | null {
  if (ts.isCallExpression(node)) {
    const callee = node.expression;
    const name = globalName(callee);
    if (name !== null && TIMERS.has(name)) {
      const delay = node.arguments[1];
      return { kind: 'timer', signature: `${text(callee)}(…${delay ? `, ${text(delay)}` : ''})` };
    }
    if (ts.isPropertyAccessExpression(callee)) {
      if (callee.name.text === 'addEventListener') {
        const type = node.arguments[0];
        if (type && ts.isStringLiteralLike(type) && type.text === 'abort') return null;
        return { kind: 'listener', signature: `${text(callee.expression)}.addEventListener(${type ? text(type) : ''})` };
      }
      if (callee.name.text === 'now' && globalName(callee.expression) === 'performance') {
        return { kind: 'clock', signature: `${text(callee)}()` };
      }
    }
  }
  if (ts.isNewExpression(node)) {
    const name = globalName(node.expression);
    if (name !== null && OBSERVERS.has(name) && !ownedObserver(node)) {
      return { kind: 'observer', signature: `new ${text(node.expression)}` };
    }
  }
  if (ts.isBinaryExpression(node)) {
    const typeofPerformance = [node.left, node.right].some((side) =>
      ts.isTypeOfExpression(side) && ts.isIdentifier(side.expression) && side.expression.text === 'performance');
    if (typeofPerformance) return { kind: 'clock', signature: text(node) };
  }
  return null;
}

export interface Script {
  code: string;
  /** Lines before the script in the file. */
  lineOffset: number;
  /** Symbol prefix that keeps `<script module>` and markup apart from the instance script. */
  prefix: string;
}

const linesBefore = (source: string, offset: number): number => source.slice(0, offset).split('\n').length - 1;

/**
 * The script expressions in Svelte markup: attribute values, `{@attach}`,
 * block tests and the like. Svelte parses them as JavaScript nodes, which
 * carry `loc`; markup nodes do not.
 */
function markupExpressions(node: unknown, found: Array<{ start: number; end: number }>): void {
  if (!node || typeof node !== 'object') return;
  if (Array.isArray(node)) {
    for (const child of node) markupExpressions(child, found);
    return;
  }
  const record = node as Record<string, unknown>;
  if ('loc' in record && typeof record.start === 'number' && typeof record.end === 'number') {
    found.push({ start: record.start, end: record.end });
    return;
  }
  for (const [key, value] of Object.entries(record)) {
    if (key !== 'metadata') markupExpressions(value, found);
  }
}

/**
 * The TypeScript a scanner reads from one file: the whole file for `.ts`, and
 * for `.svelte` both scripts plus each markup expression that `mentions`
 * matches, wrapped as an expression statement.
 */
export function scriptsOf(path: string, source: string, mentions: RegExp = MENTIONS): Script[] {
  if (!path.endsWith('.svelte')) return [{ code: source, lineOffset: 0, prefix: '' }];
  const ast = parse(source, { modern: true });
  const scripts: Script[] = [];
  for (const [script, prefix] of [[ast.module, 'module:'], [ast.instance, '']] as const) {
    if (!script) continue;
    const { start, end } = script.content as unknown as { start: number; end: number };
    scripts.push({ code: source.slice(start, end), lineOffset: linesBefore(source, start), prefix });
  }
  const expressions: Array<{ start: number; end: number }> = [];
  markupExpressions(ast.fragment, expressions);
  for (const { start, end } of expressions) {
    const code = source.slice(start, end);
    if (mentions.test(code)) scripts.push({ code: `(${code});`, lineOffset: linesBefore(source, start), prefix: 'markup:' });
  }
  return scripts;
}

/** The unowned sites in one source file, `path` relative to `src/`. */
export function scanSource(path: string, source: string): Site[] {
  if (!MENTIONS.test(source)) return [];
  const exempt = new Set(OWNERS[path] ?? []);
  const sites: Site[] = [];
  const seen = new Map<string, number>();
  for (const { code, lineOffset, prefix } of scriptsOf(path, source)) {
    const file = ts.createSourceFile(path, code, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      const found = classify(node);
      if (found && !exempt.has(found.kind)) {
        const symbol = prefix + enclosingSymbol(node);
        const base = `${path}|${symbol}|${found.kind}|${found.signature}`;
        const n = (seen.get(base) ?? 0) + 1;
        seen.set(base, n);
        sites.push({
          key: n === 1 ? base : `${base}#${n}`,
          kind: found.kind,
          path,
          line: lineOffset + file.getLineAndCharacterOfPosition(node.getStart(file)).line + 1,
          symbol,
          signature: found.signature,
        });
      }
      ts.forEachChild(node, visit);
    };
    visit(file);
  }
  return sites;
}

/** Sites missing from the baseline, and baseline keys no site has any more. */
export function compareToBaseline<T extends { key: string }>(sites: T[], baseline: readonly string[]): { unexpected: T[]; stale: string[] } {
  const known = new Set(baseline);
  const found = new Set(sites.map((site) => site.key));
  return {
    unexpected: sites.filter((site) => !known.has(site.key)),
    stale: baseline.filter((key) => !found.has(key)),
  };
}

export function describeSite(site: Site): string {
  return `${site.path}:${site.line} in ${site.symbol}: ${site.signature}\n    key: ${site.key}\n    ${SITE_POINTERS[site.kind]}`;
}
