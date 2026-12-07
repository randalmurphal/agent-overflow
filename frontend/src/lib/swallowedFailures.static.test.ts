// A failure is reported or dropped for a named reason, never swallowed
// silently. Two shapes drop one with nothing said, in scripts and in
// Svelte template markup alike:
//
// - a rejection handler that does nothing: `.catch(() => {})`,
//   `.catch(() => undefined)`, or the same as the second argument of
//   `.then`;
// - a `catch` clause with no statements (empty or comment-only).
//
// The counts below are the sites that predate `utils/reportedAction.ts`;
// they can only shrink. A handler that does something (`() => null`, a
// fallback `catch { return null; }`) is not a swallow and is not counted.
//
// `utils/reportedAction.ts` loads the toast and diagnostic stores, and
// through the bindings the transport, so no module it loads may import it
// back. The zero-import `utils/ignoreFailure.ts` is available everywhere.

import { posix } from 'node:path';
import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { describe, expect, it } from 'vitest';
import { expectSiteAllowlistExact, repoPath, scannedSources } from '../test/sourceScan';
import viteConfig from '../../vite.config.ts?raw';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts'],
  { query: '?raw', import: 'default', eager: true },
));

type Rule = 'rejection' | 'catch';
type Finding = { rule: Rule; line: number };

function unwrap(expr: ts.Expression): ts.Expression {
  let current = expr;
  while (ts.isParenthesizedExpression(current) || ts.isAsExpression(current) || ts.isSatisfiesExpression(current)) {
    current = current.expression;
  }
  return current;
}

/** A function expression that does nothing with what it is given. */
function doesNothing(arg: ts.Expression): boolean {
  const handler = unwrap(arg);
  if (!ts.isArrowFunction(handler) && !ts.isFunctionExpression(handler)) return false;
  if (ts.isBlock(handler.body)) return handler.body.statements.length === 0;
  const result = unwrap(handler.body);
  if (ts.isIdentifier(result)) return result.text === 'undefined';
  return ts.isVoidExpression(result) && ts.isLiteralExpression(unwrap(result.expression));
}

function swallowedRejection(node: ts.CallExpression): boolean {
  if (!ts.isPropertyAccessExpression(node.expression)) return false;
  const method = node.expression.name.text;
  if (method === 'catch') return node.arguments.length === 1 && doesNothing(node.arguments[0]);
  if (method === 'then') return node.arguments.length === 2 && doesNothing(node.arguments[1]);
  return false;
}

/** Scans `text`, which starts `lineBase` lines into its file. */
function scanScript(file: string, text: string, lineBase: number, out: Finding[]): void {
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
  const lineOf = (node: ts.Node): number => lineBase + sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;
  const visit = (node: ts.Node): void => {
    if (ts.isCallExpression(node) && swallowedRejection(node)) out.push({ rule: 'rejection', line: lineOf(node) });
    if (ts.isCatchClause(node) && node.block.statements.length === 0) out.push({ rule: 'catch', line: lineOf(node) });
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

const MAY_SWALLOW = /\bcatch\b|\.then\b/;
const TEMPLATE_EXPRESSIONS = new Set(['CallExpression', 'ArrowFunctionExpression', 'FunctionExpression']);

function linesBefore(source: string, offset: number): number {
  let lines = 0;
  for (let i = source.indexOf('\n'); i !== -1 && i < offset; i = source.indexOf('\n', i + 1)) lines += 1;
  return lines;
}

function findSwallowedFailures(file: string, source: string): Finding[] {
  if (!MAY_SWALLOW.test(source)) return [];
  const out: Finding[] = [];
  if (!file.endsWith('.svelte')) {
    scanScript(file, source, 0, out);
    return out;
  }
  const ast = parse(source, { modern: true });
  for (const script of [ast.module, ast.instance]) {
    if (!script) continue;
    const content = script.content as unknown as { start: number; end: number };
    scanScript(file, source.slice(content.start, content.end), linesBefore(source, content.start), out);
  }
  // Template markup: every call or function written in an expression tag,
  // attribute or directive, parsed again as TypeScript.
  const visit = (value: unknown): void => {
    if (!value || typeof value !== 'object') return;
    if (Array.isArray(value)) {
      for (const child of value) visit(child);
      return;
    }
    const node = value as Record<string, unknown>;
    if (typeof node.type === 'string' && TEMPLATE_EXPRESSIONS.has(node.type) &&
      typeof node.start === 'number' && typeof node.end === 'number') {
      scanScript(file, `(${source.slice(node.start, node.end)})`, linesBefore(source, node.start), out);
      return;
    }
    for (const child of Object.values(node)) visit(child);
  };
  visit(ast.fragment);
  return out;
}

const FIX_HINT = [
  'Report the failure or name why it is dropped:',
  '  reportedAction(what, run) (utils/reportedAction.ts) toasts a failed user action;',
  '  backgroundAction(label, run) (utils/reportedAction.ts) records a diagnostic for background work;',
  '  ignoreRejection(work, reason) or ignoreThrow(run, reason) (utils/ignoreFailure.ts) drops an expected',
  '    failure its owner reports, another owner observes, or that a best-effort write may have;',
  '  a catch that has a fallback says it in code (return or assign the default).',
  'A module that utils/reportedAction.ts itself loads (the transport, the bindings, the toast and diagnostic',
  'stores) cannot import it; use utils/ignoreFailure.ts there, or the reporter the module already has.',
].join('\n');

describe('swallowed failure detection', () => {
  it.each([
    ['a.ts', 'p.catch(() => {});', 'rejection'],
    ['a.ts', 'p.catch(() => {\n  // the owner reports it\n});', 'rejection'],
    ['a.ts', 'p.catch(() => undefined);', 'rejection'],
    ['a.ts', 'p.catch((_err) => void 0);', 'rejection'],
    ['a.ts', 'p.catch(function () {});', 'rejection'],
    ['a.ts', 'p?.catch((() => {}));', 'rejection'],
    ['a.ts', 'p.then(use, () => {});', 'rejection'],
    ['a.ts', 'p.then<void>(use, () => {});', 'rejection'],
    ['a.ts', 'p.then?.(use, () => {});', 'rejection'],
    ['a.ts', 'try { run(); } catch {}', 'catch'],
    ['a.ts', 'try { run(); } catch (err) {\n  // best effort\n}', 'catch'],
    ['a.svelte', '<script lang="ts">\n  p.catch(() => {});\n</script>', 'rejection'],
    ['a.svelte', '<script lang="ts">\n  try { run(); } catch { /* fine */ }\n</script>', 'catch'],
    ['a.svelte', '<button onclick={() => { p().catch(() => {}); }}>x</button>', 'rejection'],
    ['a.svelte', '<button onclick={() => p().catch(() => {})}>x</button>', 'rejection'],
    ['a.svelte', '<script lang="ts">let x = 1;</script>\n{#if x}<p>{p().catch(() => {}) && "x"}</p>{/if}', 'rejection'],
    ['a.svelte', '<button onclick={() => { try { run(); } catch {} }}>x</button>', 'catch'],
  ])('flags %s: %s', (file, source, rule) => {
    expect(findSwallowedFailures(file, source).map((finding) => finding.rule)).toEqual([rule]);
  });

  it.each([
    ['a.ts', 'p.catch(() => null);'],
    ['a.ts', 'p.catch(() => false);'],
    ['a.ts', 'p.catch(report);'],
    ['a.ts', 'p.catch((err) => { report(err); });'],
    ['a.ts', 'p.then(() => {});'],
    ['a.ts', 'p.then(use, report);'],
    ['a.ts', 'try { run(); } catch { return null; }'],
    ['a.ts', 'const catcher = { catch() {} };'],
    ['a.svelte', '<button onclick={() => p().catch(report)}>x</button>'],
    ['a.svelte', '<script lang="ts">\n  try { run(); } catch { fallback(); }\n</script>'],
  ])('permits %s: %s', (file, source) => {
    expect(findSwallowedFailures(file, source)).toEqual([]);
  });

  it('reports the line of a site in script and in markup', () => {
    const source = '<script lang="ts">\n  let a = 1;\n  p.catch(() => {});\n</script>\n\n<button\n  onclick={() => q().catch(() => {})}\n>x</button>';
    expect(findSwallowedFailures('a.svelte', source)).toEqual([
      { rule: 'rejection', line: 3 },
      { rule: 'rejection', line: 7 },
    ]);
  });
});

// Sites that predate the primitives. Shrink-only: migrate a site, then
// lower or delete its count.
const LEGACY = 'predates utils/reportedAction.ts';

const SWALLOWED_REJECTION_SITES: Record<string, number> = {
  'lib/audio/renderCue.ts': 1,
  'lib/components/composer/toolbar/EffortMenu.svelte': 1,
  'lib/components/issues/listPress.ts': 1,
  'lib/components/settings/SettingsRail.svelte': 2,
  'lib/components/settings/pairingTurns.ts': 1,
  'lib/dictation/dictationSession.svelte.ts': 3,
  'lib/native/clipSpeech.ts': 2,
  'lib/native/computerRouteProbe.ts': 1,
  'lib/native/networkHttp.ts': 1,
  'lib/native/networkSocket.ts': 1,
  'lib/native/speech.ts': 2,
  'lib/replica/idb.ts': 1,
  'lib/stores/editors.svelte.ts': 1,
  'lib/stores/pipelineCI.svelte.ts': 1,
  'lib/stores/prReviewStore.svelte.ts': 1,
  'lib/stores/providerModels.svelte.ts': 2,
  'lib/stores/pullsPage.svelte.ts': 1,
  'lib/stores/reviewDiffStream.ts': 1,
  'lib/stores/shellCommands.svelte.ts': 1,
  'lib/stores/threadSwitchLoad.svelte.ts': 1,
  'lib/stores/trackerBoardCarry.svelte.ts': 1,
  'lib/stores/trackerSetup.svelte.ts': 1,
  'lib/stores/trackerTicket.svelte.ts': 1,
  'lib/stores/trackerTicketWrites.svelte.ts': 1,
  'lib/stores/transportRecovery.ts': 1,
  'lib/transport/computerRoutes.ts': 1,
  'lib/transport/wsClient.ts': 4,
  'lib/utils/mediaBlobCache.ts': 3,
  'lib/utils/patchChunks.ts': 1,
};

const SWALLOWED_CATCH_SITES: Record<string, number> = {
  'lib/components/chat/aoToolResults.ts': 1,
  'lib/components/chat/askUserQuestionData.ts': 1,
  'lib/components/chat/markdown/fragmentLinks.ts': 1,
  'lib/components/settings/SystemsSection.svelte': 1,
  'lib/components/sidebar/ProjectsSection.svelte': 1,
  'lib/components/terminal/terminalXterm.ts': 2,
  'lib/harness/perf_observers.ts': 2,
  'lib/native/biometricStepUp.ts': 1,
  'lib/native/networkTrust.ts': 2,
  'lib/stores/agentComputers.svelte.ts': 1,
  'lib/stores/appStorage.ts': 2,
  'lib/stores/appearance.svelte.ts': 1,
  'lib/stores/computerRouteUpdates.ts': 1,
  'lib/stores/conversationTransfers.svelte.ts': 1,
  'lib/stores/frontendAssets.ts': 3,
  'lib/stores/sidebarCatalogs.ts': 1,
  'lib/stores/themeMode.svelte.ts': 2,
  'lib/theme/themeApply.svelte.ts': 1,
  'lib/transport/attachmentTransfer.ts': 1,
  'lib/transport/bootstrap.ts': 2,
  'lib/transport/clientIdentity.ts': 2,
  'lib/transport/computerRoutes.ts': 4,
  'lib/transport/deviceSession.ts': 1,
  'lib/transport/homeEndpoint.ts': 2,
  'lib/transport/rememberedIdentity.ts': 2,
  'lib/transport/renewalLease.ts': 1,
  'lib/transport/wsClient.ts': 4,
  'lib/utils/cssColorProbe.ts': 1,
  'lib/utils/diffSpanCache.svelte.ts': 1,
  'lib/utils/staleBundleReload.ts': 1,
};

function legacyAllowlist(sites: Record<string, number>): Record<string, { count: number; reason: string }> {
  return Object.fromEntries(Object.entries(sites).map(([file, count]) => [file, { count, reason: LEGACY }]));
}

describe('swallowed failures in the source tree', () => {
  const found = new Map<Rule, Map<string, string[]>>([['rejection', new Map()], ['catch', new Map()]]);
  for (const file of sources.files(/\.(?:ts|svelte)$/)) {
    const path = repoPath(file);
    for (const finding of findSwallowedFailures(file, sources.text(file))) {
      const byFile = found.get(finding.rule)!;
      byFile.set(path, [...(byFile.get(path) ?? []), `${path}:${finding.line}`]);
    }
  }

  it('adds no rejection handler that does nothing', () => {
    expectSiteAllowlistExact(
      found.get('rejection')!,
      legacyAllowlist(SWALLOWED_REJECTION_SITES),
      'A rejection handler that does nothing drops the failure silently.',
      FIX_HINT,
    );
  });

  it('adds no catch clause without statements', () => {
    expectSiteAllowlistExact(
      found.get('catch')!,
      {
        ...legacyAllowlist(SWALLOWED_CATCH_SITES),
        'lib/utils/ignoreFailure.ts': { count: 2, reason: 'the primitives: drop a failure for the reason their caller named' },
      },
      'A catch clause without statements drops the failure silently.',
      FIX_HINT,
    );
  });
});

const REPORTED_ACTION = 'lib/utils/reportedAction.ts';
const SCRIPT_BLOCK = /<script\b[^>]*>([\s\S]*?)<\/script>/g;

// `vite.config.ts` aliases the generated bindings' runtime to the transport shim.
const RUNTIME_ALIAS = '@wailsio/runtime';
const RUNTIME_SHIM = 'lib/transport/runtime.ts';

/** The `src/`-relative path a specifier names in this tree, or null for a package. */
function localSpecifier(from: string, specifier: string): string | null {
  if (specifier === RUNTIME_ALIAS) return RUNTIME_SHIM;
  if (specifier.startsWith('.')) return posix.join(posix.dirname(from), specifier);
  if (specifier.startsWith('~/')) return specifier.slice('~/'.length); // tsconfig paths
  if (specifier.startsWith('/src/')) return specifier.slice('/src/'.length); // root-relative
  return null;
}

/**
 * The `src/`-relative files `source` loads when it is evaluated: its
 * static imports and re-exports of this tree's files that `exists`,
 * resolved as Vite does. Type-only imports are erased and dynamic imports
 * load later, so neither can close an evaluation cycle.
 */
function staticImports(path: string, source: string, exists: (path: string) => boolean): string[] {
  const scripts = path.endsWith('.svelte') ? [...source.matchAll(SCRIPT_BLOCK)].map((match) => match[1]) : [source];
  const out: string[] = [];
  for (const script of scripts) {
    const sf = ts.createSourceFile(path, script, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
    for (const statement of sf.statements) {
      let specifier: ts.Expression | undefined;
      if (ts.isImportDeclaration(statement) && !statement.importClause?.isTypeOnly) specifier = statement.moduleSpecifier;
      if (ts.isExportDeclaration(statement) && !statement.isTypeOnly) specifier = statement.moduleSpecifier;
      if (!specifier || !ts.isStringLiteral(specifier)) continue;
      const base = localSpecifier(path, specifier.text.split('?')[0]);
      if (base === null) continue;
      const resolved = [base, `${base}.ts`, `${base}/index.ts`].find(exists);
      if (resolved) out.push(resolved);
    }
  }
  return out;
}

/** Every module `entry` loads, and those of them that import `entry` back. */
function importCycle(entry: string, read: (path: string) => string | undefined): { loaded: Set<string>; closing: string[] } {
  const exists = (path: string): boolean => read(path) !== undefined;
  const imports = (path: string): string[] => staticImports(path, read(path) ?? '', exists);
  const loaded = new Set<string>();
  const pending = [entry];
  while (pending.length > 0) {
    for (const next of imports(pending.pop()!)) {
      if (next === entry || loaded.has(next)) continue;
      loaded.add(next);
      pending.push(next);
    }
  }
  const closing = [...loaded].filter((path) => imports(path).includes(entry)).sort();
  return { loaded, closing };
}

describe('reportedAction import cycle', () => {
  const graph = (files: Record<string, string>) => (path: string): string | undefined => files[path];
  const ENTRY = 'lib/utils/entry.ts';

  it.each([
    ['an import', "import { run } from '../utils/entry';"],
    ['a re-export', "export * from '../utils/entry.ts';"],
    ['a side-effect import', "import '../utils/entry';"],
  ])('finds a module the entry loads that closes the cycle with %s', (_name, back) => {
    const files = graph({
      [ENTRY]: "import { a } from '../stores/a.svelte';\nimport type { T } from '../types/t';",
      'lib/stores/a.svelte.ts': "import { b } from '../native/b';",
      'lib/native/b.ts': back,
      'lib/types/t.ts': "import { run } from '../utils/entry';",
    });
    expect(importCycle(ENTRY, files).closing).toEqual(['lib/native/b.ts']);
  });

  it.each([
    ['a type-only import', "import type { Run } from '../utils/entry';"],
    ['a dynamic import', "export const later = () => import('../utils/entry');"],
  ])('ignores %s back to the entry', (_name, back) => {
    const files = graph({ [ENTRY]: "import { b } from '../native/b';", 'lib/native/b.ts': back });
    expect(importCycle(ENTRY, files).closing).toEqual([]);
  });

  it.each([
    ['the tsconfig path', "import { run } from '~/lib/utils/entry';"],
    ['a root-relative path', "import { run } from '/src/lib/utils/entry.ts';"],
  ])('follows the runtime alias and finds a cycle closed through %s', (_name, back) => {
    const files = graph({
      [ENTRY]: "import { Call } from '@wailsio/runtime';\nimport { x } from 'svelte';",
      [RUNTIME_SHIM]: "import { c } from '~/lib/transport/client';",
      'lib/transport/client.ts': back,
    });
    const { loaded, closing } = importCycle(ENTRY, files);
    expect([...loaded].sort()).toEqual(['lib/transport/client.ts', RUNTIME_SHIM]);
    expect(closing).toEqual(['lib/transport/client.ts']);
  });

  it('follows Svelte component scripts and ignores modules the entry does not load', () => {
    const files = graph({
      [ENTRY]: "import View from '../components/View.svelte';",
      'lib/components/View.svelte': "<script lang=\"ts\">\n  import { run } from '../utils/entry';\n</script>\n<p>x</p>",
      'lib/transport/leaf.ts': "import { run } from '../utils/entry';",
    });
    expect(importCycle(ENTRY, files).closing).toEqual(['lib/components/View.svelte']);
  });

  it('is not imported by any module it loads', () => {
    const scanned = new Map(sources.files(/\.(?:ts|svelte)$/).map((file) => [repoPath(file), file]));
    const read = (path: string): string | undefined => {
      const file = scanned.get(path);
      return file === undefined ? undefined : sources.text(file);
    };
    const { loaded, closing } = importCycle(REPORTED_ACTION, read);
    // The walk reaches the transport through the toast and diagnostic
    // stores, and the bindings' runtime through its alias.
    expect(loaded.has('lib/transport/wsClient.ts')).toBe(true);
    expect(loaded.has(RUNTIME_SHIM)).toBe(true);
    // The alias this walk follows is the one vite.config.ts declares.
    expect(viteConfig).toContain(`"${RUNTIME_ALIAS}": transportShim`);
    expect(viteConfig).toContain(`"src/${RUNTIME_SHIM}"`);
    expect(
      closing,
      'utils/reportedAction.ts loads these modules, so their import of it is an evaluation cycle through transport/wsClient.ts. Use utils/ignoreFailure.ts, or the reporter the module already has.',
    ).toEqual([]);
  });
});
