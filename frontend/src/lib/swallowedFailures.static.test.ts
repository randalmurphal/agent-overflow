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
// The toast and diagnostic stores reach `transport/wsClient.ts` through
// the bindings, so `utils/reportedAction.ts` must not be imported by the
// transport or by those stores; the zero-import `utils/ignoreRejection.ts`
// is available everywhere.

import { join, posix } from 'node:path';
import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { describe, expect, it } from 'vitest';
import { expectSiteAllowlistExact, repoPath, scannedSources, SRC_ROOT } from '../test/sourceScan';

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

const MAY_SWALLOW = /\bcatch\b|\.then\s*\(/;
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
  '  ignoreRejection(promise, reason) (utils/ignoreRejection.ts) drops a rejection its owner already reports.',
  'Under lib/transport/, report through the client\'s injected diagnosticsSink.',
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
  'lib/dictation/browserDictation.ts': 4,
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
  'lib/components/review/ReviewCommentThread.svelte': 2,
  'lib/components/review/ReviewDraftEditor.svelte': 1,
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
  'lib/stores/sidebar.svelte.ts': 2,
  'lib/stores/sidebarCatalogs.ts': 1,
  'lib/stores/themeMode.svelte.ts': 2,
  'lib/stores/usagePeriod.svelte.ts': 2,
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
        'lib/utils/ignoreRejection.ts': { count: 1, reason: 'the primitive: drops a rejection for the reason its caller named' },
      },
      'A catch clause without statements drops the failure silently.',
      FIX_HINT,
    );
  });
});

// Modules that `utils/reportedAction.ts` reaches, or that must load before
// `transport/wsClient.ts` finishes evaluating.
const MAY_NOT_IMPORT_REPORTED_ACTION = [
  'lib/stores/toast.svelte.ts',
  'lib/stores/errorReports.svelte.ts',
  'lib/utils/frontendErrorCapture.ts',
  'lib/utils/errors.ts',
  'lib/utils/errorReport.ts',
  'lib/utils/clipboard.ts',
];
const REPORTED_ACTION = 'lib/utils/reportedAction';

/** The `src/`-relative modules `source` imports or re-exports, without extension. */
function importedModules(path: string, source: string): string[] {
  const sf = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
  const specifiers: string[] = [];
  const visit = (node: ts.Node): void => {
    if ((ts.isImportDeclaration(node) || ts.isExportDeclaration(node)) && node.moduleSpecifier &&
      ts.isStringLiteral(node.moduleSpecifier)) {
      specifiers.push(node.moduleSpecifier.text);
    } else if (ts.isCallExpression(node) && node.expression.kind === ts.SyntaxKind.ImportKeyword &&
      node.arguments.length > 0 && ts.isStringLiteral(node.arguments[0])) {
      specifiers.push(node.arguments[0].text);
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
  return specifiers
    .filter((specifier) => specifier.startsWith('.'))
    .map((specifier) => posix.join(posix.dirname(path), specifier).replace(/\.(?:svelte\.)?ts$/, ''));
}

describe('reportedAction import direction', () => {
  it('reads relative imports, re-exports and dynamic imports', () => {
    expect(importedModules('lib/transport/x.ts', [
      "import { reportedAction } from '../utils/reportedAction';",
      "export { backgroundAction } from '../utils/reportedAction.ts';",
      "const lazy = () => import('../utils/reportedAction');",
      "import { ignoreRejection } from '../utils/ignoreRejection';",
      "import ts from 'typescript';",
    ].join('\n'))).toEqual([REPORTED_ACTION, REPORTED_ACTION, REPORTED_ACTION, 'lib/utils/ignoreRejection']);
  });

  it('is not imported by the transport or the stores it reports through', () => {
    const transport = sources.files(/\.(?:ts|svelte)$/, join(SRC_ROOT, 'lib', 'transport')).map(repoPath);
    const guarded = [...transport, ...MAY_NOT_IMPORT_REPORTED_ACTION];
    const scanned = new Set(sources.files(/\.(?:ts|svelte)$/).map(repoPath));
    expect(MAY_NOT_IMPORT_REPORTED_ACTION.filter((path) => !scanned.has(path)), 'guarded modules that no longer exist').toEqual([]);
    const offenders = guarded.filter((path) =>
      importedModules(path, sources.text(join(SRC_ROOT, ...path.split('/')))).includes(REPORTED_ACTION));
    expect(
      offenders,
      'These modules load before transport/wsClient.ts finishes, so importing utils/reportedAction.ts makes an import cycle. Use utils/ignoreRejection.ts, or the transport\'s injected diagnosticsSink.',
    ).toEqual([]);
  });
});
