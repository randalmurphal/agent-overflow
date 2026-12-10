// What a provider can do, and the settings keys and labels that come with
// it, is declared once in `providers/catalog.ts`. Code elsewhere asks the
// catalog (`providerSupports`, `providerHasFeature`, a definition field)
// instead of comparing a provider id, so a new provider is one catalog
// entry rather than a hunt for every `provider === 'codex'`.
//
// A site is a comparison (`===`, `!==`, `==`, `!=`) with a provider id
// literal, or a `case` of one, whatever the other side is named, in scripts
// and Svelte markup alike. A literal counts in quotes, in a template with no
// substitution, and inside parentheses or a type assertion. The counts below
// are the sites that remain: provider protocol code (wire shapes, a
// provider's own components) that no capability describes, and the few
// comparisons whose value only shares a provider's name (each says so).
// They can only shrink.

import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { describe, expect, it } from 'vitest';
import { expectSiteAllowlistExact, repoPath, scannedSources } from '../../test/sourceScan';
import { PROVIDER_IDS } from '../types/providers';

const sources = scannedSources(import.meta.glob<string>(
  [
    '/src/**/*.{ts,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts', '!**/*.d.ts',
    '!/src/lib/providers/**', '!/src/lib/generated/**',
  ],
  { query: '?raw', import: 'default', eager: true },
));

const PROVIDER_ID_SET: ReadonlySet<string> = new Set(PROVIDER_IDS);
const EQUALITY = new Set(['===', '!==', '==', '!=']);

function isProviderLiteral(text: string): boolean {
  return PROVIDER_ID_SET.has(text);
}

function scanScript(file: string, text: string, lines: number[]): void {
  const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const lineOf = (node: ts.Node): number => sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;
  // A string, or a template with no substitution, through parentheses and
  // type assertions.
  const literal = (node: ts.Expression): string | null => {
    let current = node;
    while (ts.isParenthesizedExpression(current) || ts.isAsExpression(current) ||
      ts.isSatisfiesExpression(current) || ts.isTypeAssertionExpression(current)) {
      current = current.expression;
    }
    return ts.isStringLiteralLike(current) ? current.text : null;
  };
  const visit = (node: ts.Node): void => {
    if (ts.isBinaryExpression(node) && EQUALITY.has(node.operatorToken.getText(sf))) {
      const left = literal(node.left);
      const right = literal(node.right);
      if ((left !== null && isProviderLiteral(left)) || (right !== null && isProviderLiteral(right))) {
        lines.push(lineOf(node));
      }
    }
    if (ts.isSwitchStatement(node)) {
      for (const clause of node.caseBlock.clauses) {
        if (!ts.isCaseClause(clause)) continue;
        const value = literal(clause.expression);
        if (value !== null && isProviderLiteral(value)) lines.push(lineOf(clause));
      }
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

type EstreeNode = { type: string; start: number; end: number; [key: string]: unknown };

const UNWRAPPED = new Set(['ParenthesizedExpression', 'TSAsExpression', 'TSSatisfiesExpression', 'TSNonNullExpression']);

function isNode(value: unknown): value is EstreeNode {
  return !!value && typeof value === 'object' && typeof (value as EstreeNode).type === 'string' &&
    typeof (value as EstreeNode).start === 'number';
}

function scanSvelte(source: string, lines: number[]): void {
  const lineOf = (offset: number): number => {
    let line = 1;
    for (let i = source.indexOf('\n'); i !== -1 && i < offset; i = source.indexOf('\n', i + 1)) line += 1;
    return line;
  };
  // A string, or a template with no substitution, through parentheses and
  // type assertions.
  const literal = (value: unknown): string | null => {
    let node = value;
    while (isNode(node) && UNWRAPPED.has(node.type)) node = node.expression;
    if (!isNode(node)) return null;
    if (node.type === 'Literal') return typeof node.value === 'string' ? node.value : null;
    if (node.type !== 'TemplateLiteral' || (node.expressions as unknown[]).length !== 0) return null;
    const [quasi] = node.quasis as Array<{ value: { cooked: string | null } }>;
    return quasi?.value.cooked ?? null;
  };
  const visit = (value: unknown): void => {
    if (!value || typeof value !== 'object') return;
    if (Array.isArray(value)) {
      for (const child of value) visit(child);
      return;
    }
    const node = value as EstreeNode;
    if (isNode(node) && node.type === 'BinaryExpression' && EQUALITY.has(node.operator as string)) {
      const left = literal(node.left);
      const right = literal(node.right);
      if ((left !== null && isProviderLiteral(left)) || (right !== null && isProviderLiteral(right))) {
        lines.push(lineOf(node.start));
      }
    }
    if (isNode(node) && node.type === 'SwitchStatement') {
      for (const clause of node.cases as EstreeNode[]) {
        const found = literal(clause.test);
        if (found !== null && isProviderLiteral(found)) lines.push(lineOf(clause.start));
      }
    }
    for (const [key, child] of Object.entries(node)) {
      if (key !== 'parent') visit(child);
    }
  };
  const ast = parse(source, { modern: true });
  visit([ast.module, ast.instance, ast.fragment]);
}

function findProviderBranches(file: string, source: string): number[] {
  if (!PROVIDER_IDS.some((id) => ['\'', '"', '`'].some((quote) => source.includes(`${quote}${id}${quote}`)))) return [];
  const lines: number[] = [];
  if (file.endsWith('.svelte')) scanSvelte(source, lines);
  else scanScript(file, source, lines);
  return lines.sort((a, b) => a - b);
}

const FIX_HINT = [
  'Ask the provider catalog instead (lib/providers/catalog.ts):',
  '  providerSupports(provider, capability) for an affordance a thread\'s provider may withhold;',
  '  providerHasFeature(provider, feature) or a ProviderDefinition field for a feature, settings key or label;',
  '  add the capability or field to the catalog when none describes the difference yet.',
  'Provider protocol code (a wire shape only one provider sends) stays where it is: add it to the',
  'allowlist in lib/providers/providerBranches.static.test.ts with the reason.',
].join('\n');

describe('provider branch detection', () => {
  it.each([
    ['a.ts', "if (provider === 'codex') run();"],
    ['a.ts', "if ('codex' === provider) run();"],
    ['a.ts', "const ok = thread?.provider !== 'claude-tui';"],
    ['a.ts', "const ok = (pane.thread?.provider ?? '') != 'agy';"],
    ['a.ts', "const isCodex = threadProvider == 'codex';"],
    ['a.ts', "if (provider === ('codex')) run();"],
    ['a.ts', 'if (provider === `codex`) run();'],
    ['a.ts', "if (kind === ('agy' as string)) run();"],
    ['a.ts', "if (section.id === 'claude') run();"],
    ['a.ts', "switch (provider) { case 'codex': break; }"],
    ['a.ts', "switch (id) { case ('claude-tui'): break; }"],
    ['a.ts', 'switch (key) { case `agy`: break; }'],
    ['a.svelte', "<script lang=\"ts\">\n  let x = $derived(thread?.provider === 'claude');\n</script>"],
    ['a.svelte', '<script lang="ts">\n  let x = $derived(provider === `codex`);\n</script>'],
    ['a.svelte', "<script lang=\"ts\">\n  switch (providerID) { case 'agy': break; }\n</script>"],
    ['a.svelte', "{#if pane.thread?.provider === 'codex'}<p>x</p>{/if}"],
    ['a.svelte', "{#if provider === ('codex')}<p>x</p>{/if}"],
    ['a.svelte', '{#if provider === `codex`}<p>x</p>{/if}'],
    ['a.svelte', "{#if section.id === 'claude'}<p>x</p>{/if}"],
    ['a.svelte', "<Limits lineEnd={group.provider === 'codex' ? resets : undefined} />"],
  ])('flags %s: %s', (file, source) => {
    expect(findProviderBranches(file, source)).toHaveLength(1);
  });

  it.each([
    ['a.ts', "if (provider === 'openai') run();"],
    ['a.ts', "if (label === 'Codex') run();"],
    ['a.ts', 'if (provider === `${prefix}codex`) run();'],
    ['a.ts', "const id = 'codex';"],
    ['a.ts', "const row = { provider: 'codex' };"],
    ['a.ts', "if (providerSupports(provider, 'fork')) run();"],
    ['a.ts', "switch (id) { case 'openai': break; }"],
    ['a.svelte', '{#if provider === `${prefix}codex`}<p>x</p>{/if}'],
    ['a.svelte', "<ProviderIcon provider={'codex'} />"],
  ])('permits %s: %s', (file, source) => {
    expect(findProviderBranches(file, source)).toEqual([]);
  });

  it('reports the line of a site in script and in markup', () => {
    const source = "<script lang=\"ts\">\n  let a = 1;\n  let b = $derived(provider === 'codex');\n</script>\n\n{#if\n  provider === 'agy'}x{/if}";
    expect(findProviderBranches('a.svelte', source)).toEqual([3, 7]);
  });

  it('counts every comparison in a hard-coded provider list', () => {
    expect(findProviderBranches('a.svelte', "{#if section.id === 'claude' || section.id === 'codex' || section.id === 'agy'}x{/if}"))
      .toEqual([1, 1, 1]);
  });
});

describe('provider branches in the source tree', () => {
  it('adds no provider id comparison outside the catalog', () => {
    const found = new Map<string, string[]>();
    for (const file of sources.files(/\.(?:ts|svelte)$/)) {
      const path = repoPath(file);
      const lines = findProviderBranches(file, sources.text(file));
      if (lines.length > 0) found.set(path, lines.map((line) => `${path}:${line}`));
    }
    expectSiteAllowlistExact(
      found,
      {
        'lib/components/agent/AgentPaneComposerShell.svelte': { count: 2, reason: 'Codex collab spawn identity and the Antigravity effort label: subagent wire shapes' },
        'lib/components/chat/AgentRow.svelte': { count: 1, reason: 'Claude effort tiers come from the Claude model catalog' },
        'lib/components/chat/SubagentGroup.svelte': { count: 2, reason: 'Codex collab spawn and Antigravity label reads: subagent wire shapes' },
        'lib/components/chat/activityRunSummary.ts': { count: 4, reason: 'Codex native tool names are classified; an exhaustive switch over the wire' },
        'lib/components/chat/headerPaneActions.ts': { count: 1, reason: 'take control of the Claude TUI terminal' },
        'lib/components/composer/composerCommandActions.ts': { count: 1, reason: 'Codex-only slash commands (compact, review)' },
        'lib/components/composer/composerCommandEntries.ts': { count: 2, reason: 'the catalog\'s slashSource value (claude | codex | acp | none), not a provider id' },
        'lib/components/composer/composerSlash.svelte.ts': { count: 2, reason: 'the catalog\'s slashSource value (claude | codex | acp | none), not a provider id' },
        'lib/components/settings/ProviderSettingsPage.svelte': { count: 3, reason: 'each provider\'s own tools and session editors' },
        'lib/components/shared/ProviderIcon.svelte': { count: 4, reason: 'one icon component per provider; the catalog stays free of Svelte imports' },
        'lib/components/takecontrol/TakeControlPane.svelte': { count: 1, reason: 'take control of the Claude TUI terminal' },
        'lib/components/usage/UsageModal.svelte': { count: 1, reason: 'Codex account-wide usage report under the Codex filter' },
        'lib/stores/rateLimitsInfo.svelte.ts': { count: 1, reason: 'Codex\'s wire rate-limit id \'codex\', not a provider id' },
        'lib/stores/subagentEffort.ts': { count: 1, reason: 'Claude effort tiers come from the Claude model catalog' },
        'lib/utils/subagentLaunch.ts': { count: 5, reason: 'subagent wire decoding: Claude Agent/Task, Codex collab, Antigravity meta.provider' },
      },
      'A provider id comparison outside lib/providers/ decides per provider what the catalog should declare.',
      FIX_HINT,
    );
  });
});
