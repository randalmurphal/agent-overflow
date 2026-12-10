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
// a wait on time. A function whose own sleep takes its delay from a parameter
// is a sleep helper: each call of it counts, in its own file and, when it is
// exported, in every file that imports it by a relative path. A sleep through
// `timers/promises` counts at each call.
//
// A sleep on a timer the test fakes is simulated latency, not a wait: its
// test (or a `beforeEach`/`beforeAll` of a block around it, or a function of
// the file either calls) runs `vi.useFakeTimers` with no `toFake`, or with a
// `toFake` naming that timer. Vitest does not fake `timers/promises`.
//
// Not resolved: a timer or `resolve` passed through another file, a sleep
// helper reached through a re-export or a bare module path, and a fake clock
// a test installs through another file.

import { describe, expect, it } from 'vitest';
import ts from 'typescript';
import { posix } from 'node:path';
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

/** A module's sleep helpers: functions whose sleep takes its delay from their own parameter, by name, with the timer each sleeps on. */
export type SleepHelpers = ReadonlyMap<string, string>;

/** `vi.useFakeTimers(…)` that fakes `timer`: no options, no `toFake`, or a `toFake` naming it. */
function fakesTimer(call: ts.CallExpression, timer: string): boolean {
  if (calleeName(call.expression) !== 'useFakeTimers') return false;
  const options = call.arguments[0] && strip(call.arguments[0]);
  if (!options || !ts.isObjectLiteralExpression(options)) return true;
  const toFake = options.properties.find((prop) => ts.isPropertyAssignment(prop) && prop.name.getText() === 'toFake');
  if (!toFake || !ts.isPropertyAssignment(toFake)) return true;
  const list = strip(toFake.initializer);
  if (!ts.isArrayLiteralExpression(list)) return true;
  return list.elements.some((element) => ts.isStringLiteralLike(element) && element.text === timer);
}

function callback(call: ts.CallExpression): ts.ArrowFunction | ts.FunctionExpression | undefined {
  const last = call.arguments.find((arg) => ts.isArrowFunction(strip(arg)) || ts.isFunctionExpression(strip(arg)));
  return last && (strip(last) as ts.ArrowFunction | ts.FunctionExpression);
}

function hookName(call: ts.CallExpression): string {
  const callee = strip(call.expression);
  // `it.each(table)(…)`, `it.only(…)`, `describe.skip(…)` name the hook they extend.
  const base = ts.isCallExpression(callee) ? strip(callee.expression) : callee;
  return ts.isPropertyAccessExpression(base) && ts.isIdentifier(base.expression) ? base.expression.text : calleeName(base);
}

class SleepScan {
  readonly sf: ts.SourceFile;
  /** Sleep helpers this file declares, by name, with their timer. */
  readonly helpers = new Map<string, string>();
  /** Of `helpers`, those the file exports. */
  readonly exported = new Set<string>();
  private readonly direct: Array<{ node: ts.Node; call: string; timer: string }> = [];

  constructor(readonly path: string, source: string) {
    this.sf = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      if (ts.isNewExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === 'Promise') this.promise(node);
      ts.forEachChild(node, visit);
    };
    visit(this.sf);
  }

  private promise(node: ts.NewExpression): void {
    const executor = node.arguments?.[0] && strip(node.arguments[0]);
    if (!executor || !(ts.isArrowFunction(executor) || ts.isFunctionExpression(executor))) return;
    const first = executor.parameters[0];
    if (!first || !ts.isIdentifier(first.name)) return;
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
    if (!timer) return;
    const found = timer as ts.CallExpression;
    const name = calleeName(found.expression);
    const delay = strip(found.arguments[1]!);
    let owner: ts.Node | undefined = node.parent;
    while (owner && !isFunction(owner)) owner = owner.parent;
    const fromParam = owner && ts.isIdentifier(delay) &&
      (owner as ts.SignatureDeclaration).parameters.some((param) => ts.isIdentifier(param.name) && param.name.text === delay.text);
    let helper = '';
    let exported = false;
    if (owner && fromParam) {
      if (ts.isFunctionDeclaration(owner) && owner.name) {
        helper = owner.name.text;
        exported = !!owner.modifiers?.some((mod) => mod.kind === ts.SyntaxKind.ExportKeyword);
      } else if (ts.isVariableDeclaration(owner.parent) && ts.isIdentifier(owner.parent.name)) {
        helper = owner.parent.name.text;
        const statement = owner.parent.parent.parent;
        exported = ts.isVariableStatement(statement) && !!statement.modifiers?.some((mod) => mod.kind === ts.SyntaxKind.ExportKeyword);
      }
    }
    if (helper) {
      this.helpers.set(helper, name);
      if (exported) this.exported.add(helper);
    } else {
      this.direct.push({ node, call: `${name}(…, ${found.arguments[1]!.getText(this.sf)})`, timer: name });
    }
  }

  /** Names of this file's functions that fake `timer`, so a test calling one fakes it too. */
  private fakers(timer: string): Set<string> {
    const names = new Set<string>();
    for (const statement of this.sf.statements) {
      let fn: ts.Node | undefined;
      let name = '';
      if (ts.isFunctionDeclaration(statement) && statement.name && statement.body) {
        fn = statement.body;
        name = statement.name.text;
      } else if (ts.isVariableStatement(statement)) {
        for (const decl of statement.declarationList.declarations) {
          const init = decl.initializer && strip(decl.initializer);
          if (init && (ts.isArrowFunction(init) || ts.isFunctionExpression(init)) && ts.isIdentifier(decl.name)) {
            fn = init.body;
            name = decl.name.text;
          }
        }
      }
      if (fn && name && this.fakesIn(fn, timer, new Set())) names.add(name);
    }
    return names;
  }

  private fakesIn(node: ts.Node, timer: string, fakers: ReadonlySet<string>): boolean {
    let fakes = false;
    const visit = (inner: ts.Node): void => {
      if (fakes) return;
      if (ts.isCallExpression(inner) && (fakesTimer(inner, timer) || (ts.isIdentifier(inner.expression) && fakers.has(inner.expression.text)))) {
        fakes = true;
        return;
      }
      ts.forEachChild(inner, visit);
    };
    visit(node);
    return fakes;
  }

  /** Whether the test `node` runs in fakes `timer`: the test's own body, or a `beforeEach`/`beforeAll` of a block around it. */
  private underFakeTimer(node: ts.Node, timer: string): boolean {
    const fakers = this.fakers(timer);
    const hooksFake = (statements: ts.NodeArray<ts.Statement>): boolean => statements.some((statement) => {
      if (!ts.isExpressionStatement(statement)) return false;
      const call = strip(statement.expression);
      if (!ts.isCallExpression(call) || !['beforeEach', 'beforeAll'].includes(hookName(call))) return false;
      const fn = callback(call);
      return !!fn && this.fakesIn(fn.body, timer, fakers);
    });
    for (let at: ts.Node | undefined = node.parent; at; at = at.parent) {
      if (ts.isCallExpression(at)) {
        const hook = hookName(at);
        const fn = callback(at);
        if (!fn) continue;
        if ((hook === 'it' || hook === 'test') && this.fakesIn(fn.body, timer, fakers)) return true;
        if (hook === 'describe' && ts.isBlock(fn.body) && hooksFake(fn.body.statements)) return true;
      }
    }
    return hooksFake(this.sf.statements);
  }

  /**
   * The wall-clock sleeps, keyed `path|within|call` with `#n` on a repeat.
   * `imported` names the sleep helpers other modules export, by module
   * (src-relative, no extension).
   */
  sites(imported: ReadonlyMap<string, SleepHelpers>): SleepSite[] {
    const helpers = new Map<string, string | null>(this.helpers);
    for (const statement of this.sf.statements) {
      if (!ts.isImportDeclaration(statement) || !ts.isStringLiteral(statement.moduleSpecifier)) continue;
      const spec = statement.moduleSpecifier.text;
      const named = statement.importClause?.namedBindings;
      if (!named || !ts.isNamedImports(named)) continue;
      // Vitest's fake clock does not replace timers/promises: its sleeps always count.
      const module = /^(node:)?timers\/promises$/.test(spec)
        ? new Map([...TIMERS].map((timer) => [timer, null] as const))
        : spec.startsWith('.') ? imported.get(posix.normalize(posix.join(posix.dirname(this.path), spec)).replace(/\.[tj]s$/, '')) : undefined;
      if (!module) continue;
      for (const element of named.elements) {
        const name = (element.propertyName ?? element.name).text;
        if (module.has(name)) helpers.set(element.name.text, module.get(name) ?? null);
      }
    }
    const found = [...this.direct];
    const calls = (node: ts.Node): void => {
      if (ts.isCallExpression(node) && ts.isIdentifier(node.expression) && helpers.has(node.expression.text) && !isZero(node.arguments[0])) {
        const name = node.expression.text;
        found.push({ node, call: `${name}(${node.arguments[0]?.getText(this.sf) ?? ''})`, timer: helpers.get(name) ?? '' });
      }
      ts.forEachChild(node, calls);
    };
    if (helpers.size > 0) calls(this.sf);

    const seen = new Map<string, number>();
    return found
      .filter((site) => !site.timer || !this.underFakeTimer(site.node, site.timer))
      .sort((a, b) => a.node.getStart(this.sf) - b.node.getStart(this.sf))
      .map(({ node, call }) => {
        const base = `${this.path}|${within(node, this.sf)}|${call}`;
        const n = (seen.get(base) ?? 0) + 1;
        seen.set(base, n);
        return { key: n === 1 ? base : `${base}#${n}`, line: this.sf.getLineAndCharacterOfPosition(node.getStart(this.sf)).line + 1 };
      });
  }
}

/** The sleep helpers each scanned module exports, by src-relative path without extension. */
export function exportedSleepHelpers(files: ReadonlyArray<readonly [string, string]>): Map<string, SleepHelpers> {
  const exported = new Map<string, SleepHelpers>();
  for (const [path, text] of files) {
    if (!/setTimeout|setInterval/.test(text)) continue;
    const scan = new SleepScan(path, text);
    if (scan.exported.size > 0) {
      exported.set(path.replace(/\.[tj]s$/, ''), new Map([...scan.exported].map((name) => [name, scan.helpers.get(name)!])));
    }
  }
  return exported;
}

/** The wall-clock sleeps in one test source. */
export function scanSleeps(path: string, source: string, imported: ReadonlyMap<string, SleepHelpers> = new Map()): SleepSite[] {
  const names = [...imported.values()].flatMap((helpers) => [...helpers.keys()]);
  if (!/setTimeout|setInterval|timers\/promises/.test(source) && !names.some((name) => source.includes(name))) return [];
  return new SleepScan(path, source).sites(imported);
}

describe('wall-clock sleep scan', () => {
  const keys = (source: string, imported?: ReadonlyMap<string, SleepHelpers>) =>
    scanSleeps('lib/sample.test.ts', source, imported).map((site) => site.key);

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

  it('counts each call of a sleep helper another module exports, under its local name', () => {
    const helpers = exportedSleepHelpers([
      ['test/helpers/browserFrames.ts', 'export function wait(ms: number) { return new Promise((resolve) => setTimeout(resolve, ms)); }'],
      ['test/helpers/other.ts', 'function hidden(ms: number) { return new Promise((r) => setTimeout(r, ms)); }'],
    ]);
    expect([...helpers.keys()]).toEqual(['test/helpers/browserFrames']);
    expect(keys(`
      import { wait } from '../test/helpers/browserFrames';
      import { wait as hold } from '../test/helpers/browserFrames';
      it('holds', async () => {
        await wait(400);
        await hold(16);
        await wait(0);
      });
    `, helpers)).toEqual([
      'lib/sample.test.ts|holds|wait(400)',
      'lib/sample.test.ts|holds|hold(16)',
    ]);
    // The same name from a module that exports no sleep is not one.
    expect(keys(`
      import { wait } from './elsewhere';
      it('holds', async () => { await wait(400); });
    `, helpers)).toEqual([]);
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

  it('passes a timer a test fakes and counts the one a test beside it leaves real', () => {
    expect(keys(`
      const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
      function fakeClock() { vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] }); }
      it('fakes every timer', async () => {
        vi.useFakeTimers();
        const latency = new Promise((r) => setTimeout(r, 500));
        await vi.advanceTimersByTimeAsync(500);
        await sleep(20);
      });
      it('fakes through a helper', async () => {
        fakeClock();
        const latency = new Promise((r) => setTimeout(r, 500));
      });
      describe('under a faking hook', () => {
        beforeEach(() => { vi.useFakeTimers({ toFake: ['setTimeout'] }); });
        it('models latency', async () => { const latency = new Promise((r) => setTimeout(r, 500)); });
      });
      it('fakes only Date', async () => {
        vi.useFakeTimers({ toFake: ['Date'] });
        await new Promise((r) => setTimeout(r, 50));
      });
      it('waits on the wall clock', async () => {
        await new Promise((r) => setTimeout(r, 50));
        await sleep(20);
      });
    `)).toEqual([
      'lib/sample.test.ts|fakes only Date|setTimeout(…, 50)',
      'lib/sample.test.ts|waits on the wall clock|setTimeout(…, 50)',
      'lib/sample.test.ts|waits on the wall clock|sleep(20)',
    ]);
  });
});

describe('wall-clock sleep ratchet', () => {
  const files = Object.entries(sources)
    .map(([file, text]) => [file.slice('/src/'.length), text] as const)
    .filter(([path]) => path !== SELF);
  const imported = exportedSleepHelpers(files);
  const sites = files.flatMap(([path, text]) => scanSleeps(path, text, imported));
  const frozen = new Set<string>(baseline);
  const keys = new Set(sites.map((site) => site.key));

  it('reads the shared browser-frame sleep as one', () => {
    expect(imported.get('test/helpers/browserFrames')?.get('wait')).toBe('setTimeout');
  });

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
