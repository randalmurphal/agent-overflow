// Every template expression inside a nullable-guarded `{#if}` branch must be
// total.
//
// Hazard: a branch expression that dereferences the guarded nullable and reads
// at least one other reactive dependency compiles to its own render effect.
// Under a tree-order violation (nested `flushSync` inside `update_effect`, or
// an aborted flush from the `flush-loop-caps` Svelte patch), that effect can
// re-run on the surviving dependency after the nullable becomes null and before
// the `{#if}` destroys the branch. TypeScript narrows the value to non-null
// inside the branch, so the type checker does not catch it.
//
// Ordinary batched flushes traverse parent-first and destroy the branch before
// reaching its child render effects, so component tests cannot stage this
// failure shape reliably. Enforcing totality on the source AST covers every
// `.svelte` file under `src/`.
//
// The allowlist stays empty. Fix violations by folding the branch inputs into
// one nullable `$derived` read via `?.`, or optional-chaining with a neutral
// default.

import { describe, expect, it } from 'vitest';
import { join } from 'node:path';
import ts from 'typescript';
import { SRC_ROOT, expectAllowlistExact, repoPath, scannedSources } from '../test/sourceScan';

// What this suite scans (test/sourceScan.ts).
const SCANNED = scannedSources(import.meta.glob<string>(
  ['/src/**/*.svelte', '!/src/test/**'],
  { query: '?raw', import: 'default', eager: true },
));

/** Everything after the last `</script>`: the template half of the file. */
function templateOf(source: string): string {
  const end = source.lastIndexOf('</script>');
  return end < 0 ? source : source.slice(end + '</script>'.length);
}

function scriptOf(source: string): string {
  const end = source.lastIndexOf('</script>');
  return end < 0 ? '' : source.slice(0, end);
}

/** An identifier NOT in property position — `a.item` is not a read of `item`. */
const IDENTIFIER = /(?<![.\w$])[A-Za-z_$][\w$]*/g;

/**
 * Names whose reads are reactive: rune-backed locals and destructured props.
 * A plain `const` is a constant and can never invalidate an effect, so it is
 * deliberately not collected — counting one as a second dep would flag the
 * ~116 legal single-dep branches in this tree.
 */
function reactiveNames(script: string): Set<string> {
  const names = new Set<string>();
  for (const m of script.matchAll(
    /(?:let|const)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s*\$(?:state|derived)\b/g,
  )) {
    names.add(m[1]);
  }
  for (const m of script.matchAll(/(?:let|const)\s*\{([^}]*)\}\s*(?::[^=]+)?=\s*\$props\(\)/g)) {
    for (const part of m[1].split(',')) {
      const name = part.split(':')[0].split('=')[0].trim();
      if (/^[A-Za-z_$][\w$]*$/.test(name)) names.add(name);
    }
  }
  return names;
}

interface IfBlock {
  condition: string;
  body: string;
}

/** `{#if …}` blocks with their bodies, brace- and nesting-aware. */
function ifBlocks(template: string): IfBlock[] {
  const blocks: IfBlock[] = [];
  const opener = /\{#if\s/g;
  let match: RegExpExecArray | null;
  while ((match = opener.exec(template)) !== null) {
    let i = match.index + match[0].length;
    let depth = 1;
    while (i < template.length && depth > 0) {
      if (template[i] === '{') depth++;
      else if (template[i] === '}') depth--;
      i++;
    }
    const condition = template.slice(match.index + match[0].length, i - 1);
    let j = i;
    let nesting = 1;
    while (j < template.length && nesting > 0) {
      const nextOpen = template.indexOf('{#if', j);
      const nextClose = template.indexOf('{/if}', j);
      if (nextClose === -1) break;
      if (nextOpen !== -1 && nextOpen < nextClose) {
        nesting++;
        j = nextOpen + 4;
      } else {
        nesting--;
        j = nextClose + 5;
      }
    }
    blocks.push({ condition, body: template.slice(i, Math.max(i, j - 5)) });
  }
  return blocks;
}

/**
 * Every expression in a body that becomes a render effect: mustaches, attribute
 * and directive values, and `{@const}` initializers. `{@const}` is included on
 * purpose — ThemeSettings's instance of the class WAS a `{@const}` folding
 * the extra dep, read by two attributes.
 */
function renderExpressions(body: string): string[] {
  const found: string[] = [];
  for (let i = 0; i < body.length; i++) {
    if (body[i] !== '{') continue;
    const next = body[i + 1] ?? '';
    if (/[#/:]/.test(next)) continue;
    let depth = 1;
    let j = i + 1;
    while (j < body.length && depth > 0) {
      if (body[j] === '{') depth++;
      else if (body[j] === '}') depth--;
      j++;
    }
    const raw = body.slice(i + 1, j - 1);
    i = j - 1;
    if (next === '@') {
      const constant = /^@const\s+[^=]+=([\s\S]*)$/.exec(raw);
      if (constant) found.push(constant[1]);
      continue;
    }
    found.push(raw);
  }
  return found;
}

/**
 * An arrow BODY does not run at render time — the deref happens on the event,
 * when the branch is demonstrably alive. Neutralize them before judging, or
 * every `onclick={() => x.foo()}` in the tree reads as an offender.
 */
function renderReads(expression: string): { bare: Set<string>; names: Set<string> } {
  const bare = new Set<string>();
  const names = new Set<string>();
  // Read syntax, not string contents: "Themes copied." is not a dereference
  // of a `copied` state variable. Template interpolations still contribute
  // their real reads, and deferred callback bodies contribute none.
  const source = ts.createSourceFile('expression.ts', `(${expression})`, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const visit = (node: ts.Node): void => {
    if (ts.isArrowFunction(node) || ts.isFunctionExpression(node)) return;
    if (ts.isPropertyAccessExpression(node) && !node.questionDotToken && ts.isIdentifier(node.expression)) {
      bare.add(node.expression.text);
    }
    if (ts.isIdentifier(node)) {
      const parent = node.parent;
      const isPropertyName = (ts.isPropertyAccessExpression(parent) || ts.isPropertyAssignment(parent)) && parent.name === node;
      if (!isPropertyName) names.add(node.text);
    }
    ts.forEachChild(node, visit);
  };
  visit(source);
  return { bare, names };
}

/**
 * The nullables a condition guards the EXISTENCE of: the name appears as a bare
 * operand (`x`, `x !== null`, `x && y`, `!x`). `{#if x.prop}` tests a property
 * of a value it already assumes present and is not this class — that
 * distinction is what takes the scan from 6 false positives to none.
 */
function guardedNullables(condition: string, reactive: Set<string>): string[] {
  const candidates = new Set([...condition.matchAll(IDENTIFIER)].map((m) => m[0]));
  return [...candidates].filter(
    (name) =>
      reactive.has(name)
      && new RegExp(String.raw`(?<![.\w$])${name}(?![\w$.])`).test(condition),
  );
}

interface Scan {
  offenders: Map<string, string[]>;
  /** Legal single-dep derefs, counted so the rule cannot pass vacuously. */
  singleDep: number;
}

function scanTree(): Scan {
  const offenders = new Map<string, string[]>();
  let singleDep = 0;
  for (const file of SCANNED.files(/\.svelte$/)) {
    const source = SCANNED.text(file);
    const template = templateOf(source);
    const reactive = reactiveNames(scriptOf(source));
    for (const block of ifBlocks(template)) {
      for (const name of guardedNullables(block.condition, reactive)) {
        const bareDeref = new RegExp(String.raw`(?<![\w$?.])${name}\.`);
        for (const expression of renderExpressions(block.body)) {
          if (!bareDeref.test(expression)) continue;
          const reads = renderReads(expression);
          if (!reads.bare.has(name)) continue;
          const extraDeps = [...reads.names]
            .filter((other) => other !== name && reactive.has(other));
          if (extraDeps.length === 0) {
            singleDep++;
            continue;
          }
          const path = repoPath(file);
          const why = `\`${name}\` deref'd bare beside \`${extraDeps.join('`, `')}\` in: `
            + expression.replace(/\s+/g, ' ').trim().slice(0, 120);
          offenders.set(path, [...(offenders.get(path) ?? []), why]);
        }
      }
    }
  }
  return { offenders, singleDep };
}

describe('nullable-guarded branches render total expressions', () => {
  const scan = scanTree();

  it('finds no branch expression that derefs its guard beside another dep', () => {
    expectAllowlistExact(
      scan.offenders,
      {},
      'A nullable-guarded branch dereferences its guard bare in an expression that carries another reactive dep.',
      'That expression is its own render effect and can run after the value nulls, before the branch tears down. '
        + 'Fold the branch\'s inputs into ONE nullable `$derived` the template reads through `?.`, or optional-chain '
        + 'with a neutral default. The `{#if}` keeps existence semantics; the fallback exists only for the dying frame.',
    );
  });

  it('scanned real guarded branches', () => {
    // Single-dep derefs inside a nullable guard are LEGAL and there are ~116 of
    // them. Counting them is the vacuity guard: if the template parsing or the
    // reactive-name collection ever breaks, this drops to zero and the rule
    // above would pass forever having examined nothing.
    expect(scan.singleDep).toBeGreaterThan(80);
  });

  // Totality is only half the contract. `?.` on its own degrades a MISSING card
  // into a blank one that renders forever, so the eight nullables fixed for the
  // 2026-08-29 crash must still gate existence through their `{#if}`.
  const STILL_GATED: Array<[string, string]> = [
    ['lib/components/chat/MessageNavRail.svelte', 'previewCard'],
    ['lib/components/settings/ThemeSettings.svelte', 'benchedUiTheme'],
    ['lib/components/chat/ProviderStatusBanner.svelte', 'providerStatus'],
    ['lib/components/review/ReviewDiffBody.svelte', 'stickyFile'],
    ['lib/components/composer/ActivityRail.svelte', 'liveTodo'],
    ['lib/components/workflows/WorkflowFailureEvidence.svelte', 'failedCheck'],
    ['lib/components/chat/WorktreeSetupPanel.svelte', 'view'],
    ['lib/components/chat/CommandResultRow.svelte', 'expansion'],
  ];

  for (const [file, name] of STILL_GATED) {
    it(`${file}: \`${name}\` still gates its branch`, () => {
      const template = templateOf(SCANNED.text(join(SRC_ROOT, ...file.split('/'))));
      const gated = ifBlocks(template).some((block) =>
        new RegExp(String.raw`(?<![.\w$])${name}(?![\w$.])`).test(block.condition),
      );
      expect(gated, `${file} must still gate on \`${name}\` — \`?.\` is not a substitute for the guard`)
        .toBe(true);
    });
  }
});

describe('render-time dependency recognition', () => {
  it('ignores strings, comments and property names that happen to name a guard', () => {
    const reads = renderReads('kind === "themes" ? "Themes copied." : other /* copied.field */');
    expect([...reads.bare]).toEqual([]);
    expect([...reads.names]).toEqual(['kind', 'other']);
    expect([...renderReads('({ copied: other })').names]).toEqual(['other']);
  });
  it('retains real dependencies inside template interpolations', () => {
    const reads = renderReads('`${label}: ${view.y + other}`');
    expect([...reads.bare]).toEqual(['view']);
    expect([...reads.names]).toEqual(['label', 'view', 'other']);
  });
  it('distinguishes optional access and event-time callbacks from bare render-time access', () => {
    expect([...renderReads('view?.y + other').bare]).toEqual([]);
    expect([...renderReads('() => view.y + other').names]).toEqual([]);
    expect([...renderReads('view.y + other').bare]).toEqual(['view']);
  });
});
