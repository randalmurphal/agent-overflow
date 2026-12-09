// Freezes the wall-clock sleeps left in Vitest tests and their helpers. A
// test waits for its condition (`vi.waitFor`, a resolver the code under test
// settles, `tick()`), or drives the product's timer on a fake clock and reads
// the product's constant (frontend/AGENTS.md, "A unit test never waits on the
// wall clock"). A sleep holds the test for a guessed time: too short under
// load, wasted otherwise.
//
// A sleep is a `new Promise` whose executor hands its `resolve` (directly,
// bound, or from a function that calls it) to `setTimeout` or `setInterval`,
// reached by name or member, with a delay that is not a literal 0. A
// `setTimeout(resolve)` or `setTimeout(resolve, 0)` is a macrotask yield, not
// a wait on time. A call to a function in the same file whose own sleep takes
// its delay from a parameter counts as a sleep too. A sleep through
// `timers/promises` counts at each call.
//
// Not resolved: a timer or `resolve` passed through another file, and a sleep
// helper imported from another file (its definition is the site).

import { describe, expect, it } from 'vitest';
import ts from 'typescript';
import baseline from './wallClockSleepBaseline.json';

const SELF = 'test/wallClockSleepRatchet.test.ts';
const BASELINE = 'src/test/wallClockSleepBaseline.json';

const sources = import.meta.glob<string>(
  ['/src/**/*.{test,spec}.ts', '/src/test/**/*.ts'],
  { query: '?raw', import: 'default', eager: true },
);

const TIMERS = new Set(['setTimeout', 'setInterval']);
const HOOKS = new Set(['describe', 'it', 'test', 'beforeEach', 'afterEach', 'beforeAll', 'afterAll']);

function strip(node: ts.Expression): ts.Expression {
  while (ts.isParenthesizedExpression(node) || ts.isAsExpression(node) || ts.isNonNullExpression(node) || ts.isSatisfiesExpression(node)) {
    node = node.expression;
  }
  return node;
}

function calleeName(callee: ts.Expression): string {
  callee = strip(callee);
  if (ts.isIdentifier(callee)) return callee.text;
  if (ts.isPropertyAccessExpression(callee)) return callee.name.text;
  if (ts.isElementAccessExpression(callee) && ts.isStringLiteralLike(callee.argumentExpression)) return callee.argumentExpression.text;
  return '';
}

function isFunction(node: ts.Node): node is ts.ArrowFunction | ts.FunctionExpression | ts.FunctionDeclaration | ts.MethodDeclaration {
  return ts.isArrowFunction(node) || ts.isFunctionExpression(node) || ts.isFunctionDeclaration(node) || ts.isMethodDeclaration(node);
}

/** Whether `node` hands the timer `resolve`: the name, `resolve.bind(…)`, or a function that calls it. */
function handsResolve(node: ts.Expression, resolve: string): boolean {
  node = strip(node);
  if (ts.isIdentifier(node)) return node.text === resolve;
  if (ts.isCallExpression(node) && calleeName(node.expression) === 'bind') {
    const target = strip(node.expression);
    return ts.isPropertyAccessExpression(target) && handsResolve(target.expression, resolve);
  }
  if (ts.isArrowFunction(node) || ts.isFunctionExpression(node)) {
    let calls = false;
    const visit = (inner: ts.Node): void => {
      if (ts.isCallExpression(inner) && ts.isIdentifier(strip(inner.expression)) && (strip(inner.expression) as ts.Identifier).text === resolve) calls = true;
      ts.forEachChild(inner, visit);
    };
    visit(node.body);
    return calls;
  }
  return false;
}

function isZero(node: ts.Expression | undefined): boolean {
  if (!node) return true;
  node = strip(node);
  return ts.isNumericLiteral(node) && Number(node.text.replace(/_/g, '')) === 0;
}

/** The test titles and function names around `node`, outermost first. */
function within(node: ts.Node, sf: ts.SourceFile): string {
  const names: string[] = [];
  for (let at: ts.Node | undefined = node.parent; at; at = at.parent) {
    if (ts.isCallExpression(at) && HOOKS.has(calleeName(ts.isPropertyAccessExpression(strip(at.expression)) ? (strip(at.expression) as ts.PropertyAccessExpression).expression : at.expression))) {
      const title = at.arguments[0];
      names.push(title && ts.isStringLiteralLike(title) ? title.text : calleeName(at.expression));
    } else if ((ts.isFunctionDeclaration(at) || ts.isMethodDeclaration(at)) && at.name) {
      names.push(at.name.getText(sf));
    } else if ((ts.isArrowFunction(at) || ts.isFunctionExpression(at)) && ts.isVariableDeclaration(at.parent) && ts.isIdentifier(at.parent.name)) {
      names.push(at.parent.name.text);
    }
  }
  return names.reverse().join(' > ') || 'module';
}

export interface SleepSite {
  key: string;
  line: number;
}

/** The wall-clock sleeps in one test source, keyed `path|within|call`, with `#n` on a repeat. */
export function scanSleeps(path: string, source: string): SleepSite[] {
  if (!/setTimeout|setInterval|timers\/promises/.test(source)) return [];
  const sf = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const found: Array<{ node: ts.Node; call: string }> = [];
  // Functions whose sleep takes its delay from their own parameter, by name.
  const helpers = new Set<string>();
  const promiseTimers = new Set<string>();

  const sleepOf = (promise: ts.NewExpression): ts.CallExpression | null => {
    const executor = promise.arguments?.[0] && strip(promise.arguments[0]);
    if (!executor || !(ts.isArrowFunction(executor) || ts.isFunctionExpression(executor))) return null;
    const first = executor.parameters[0];
    if (!first || !ts.isIdentifier(first.name)) return null;
    const resolve = first.name.text;
    let timer: ts.CallExpression | null = null;
    const visit = (inner: ts.Node): void => {
      if (!timer && ts.isCallExpression(inner) && TIMERS.has(calleeName(inner.expression)) &&
        inner.arguments[0] && handsResolve(inner.arguments[0], resolve) && !isZero(inner.arguments[1])) {
        timer = inner;
      }
      ts.forEachChild(inner, visit);
    };
    visit(executor.body);
    return timer;
  };

  const visit = (node: ts.Node): void => {
    if (ts.isImportDeclaration(node) && ts.isStringLiteral(node.moduleSpecifier) && /^(node:)?timers\/promises$/.test(node.moduleSpecifier.text)) {
      const named = node.importClause?.namedBindings;
      if (named && ts.isNamedImports(named)) {
        for (const element of named.elements) {
          if (TIMERS.has((element.propertyName ?? element.name).text)) promiseTimers.add(element.name.text);
        }
      }
    }
    if (ts.isNewExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === 'Promise') {
      const timer = sleepOf(node);
      if (timer) {
        const delay = strip(timer.arguments[1]!);
        let owner: ts.Node | undefined = node.parent;
        while (owner && !isFunction(owner)) owner = owner.parent;
        const fromParam = owner && ts.isIdentifier(delay) &&
          (owner as ts.SignatureDeclaration).parameters.some((param) => ts.isIdentifier(param.name) && param.name.text === delay.text);
        const ownerName = owner && fromParam
          ? (ts.isFunctionDeclaration(owner) && owner.name ? owner.name.text
            : ts.isVariableDeclaration(owner.parent) && ts.isIdentifier(owner.parent.name) ? owner.parent.name.text : '')
          : '';
        if (ownerName) {
          helpers.add(ownerName);
        } else {
          found.push({ node, call: `${calleeName(timer.expression)}(…, ${timer.arguments[1]!.getText(sf)})` });
        }
      }
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);

  const calls = (node: ts.Node): void => {
    if (ts.isCallExpression(node) && ts.isIdentifier(node.expression)) {
      const name = node.expression.text;
      if ((helpers.has(name) || promiseTimers.has(name)) && !isZero(node.arguments[0])) {
        found.push({ node, call: `${name}(${node.arguments[0]?.getText(sf) ?? ''})` });
      }
    }
    ts.forEachChild(node, calls);
  };
  if (helpers.size > 0 || promiseTimers.size > 0) calls(sf);

  const seen = new Map<string, number>();
  return found
    .sort((a, b) => a.node.getStart(sf) - b.node.getStart(sf))
    .map(({ node, call }) => {
      const base = `${path}|${within(node, sf)}|${call}`;
      const n = (seen.get(base) ?? 0) + 1;
      seen.set(base, n);
      return { key: n === 1 ? base : `${base}#${n}`, line: sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1 };
    });
}

describe('wall-clock sleep scan', () => {
  const keys = (source: string) => scanSleeps('lib/sample.test.ts', source).map((site) => site.key);

  it('finds a sleep however the executor hands over resolve', () => {
    expect(keys(`
      it('settles', async () => {
        await new Promise((r) => setTimeout(r, 50));
        await new Promise<void>((resolve) => window.setTimeout(() => resolve(), 1_000));
        await new Promise((done) => globalThis.setTimeout(done.bind(null), WAIT_MS));
        await new Promise((r) => setTimeout(r, 50));
      });
    `)).toEqual([
      'lib/sample.test.ts|settles|setTimeout(…, 50)',
      'lib/sample.test.ts|settles|setTimeout(…, 1_000)',
      'lib/sample.test.ts|settles|setTimeout(…, WAIT_MS)',
      'lib/sample.test.ts|settles|setTimeout(…, 50)#2',
    ]);
  });

  it('counts each call of a local sleep helper and of a timers/promises sleep', () => {
    expect(keys(`
      import { setTimeout as pause } from 'node:timers/promises';
      const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
      describe('rows', () => {
        it('paints', async () => {
          await sleep(20);
          await sleep(0);
          await pause(10);
        });
      });
    `)).toEqual([
      'lib/sample.test.ts|rows > paints|sleep(20)',
      'lib/sample.test.ts|rows > paints|pause(10)',
    ]);
  });

  it('passes a macrotask yield, a timer that does not resolve the promise, and a fake-clock advance', () => {
    expect(keys(`
      it('yields', async () => {
        await new Promise((r) => setTimeout(r));
        await new Promise((r) => setTimeout(r, 0));
        await new Promise((r) => { setTimeout(onTick, 50); r(); });
        await vi.advanceTimersByTimeAsync(50);
      });
    `)).toEqual([]);
  });
});

describe('wall-clock sleep ratchet', () => {
  const sites = Object.entries(sources)
    .map(([file, text]) => [file.slice('/src/'.length), text] as const)
    .filter(([path]) => path !== SELF)
    .flatMap(([path, text]) => scanSleeps(path, text));
  const frozen = new Set<string>(baseline);
  const keys = new Set(sites.map((site) => site.key));

  it('adds no wall-clock sleep to a test', () => {
    expect(
      sites.filter((site) => !frozen.has(site.key)).map((site) => `src/${site.key.split('|')[0]}:${site.line}\n    key: ${site.key}`),
      'New wall-clock sleeps. Wait for the condition (vi.waitFor, a resolver, tick()) or drive the product timer on a '
        + `fake clock. A sleep that only moved keeps its exemption by replacing its old key in ${BASELINE} with the key printed here.`,
    ).toEqual([]);
  });

  it('keeps no baseline entry for a sleep that is gone', () => {
    expect(baseline.filter((key) => !keys.has(key)), `Delete these keys from ${BASELINE}; the baseline only shrinks.`).toEqual([]);
  });

  it('keeps the baseline sorted and unique', () => {
    expect(baseline).toEqual([...new Set(baseline)].sort());
  });
});
