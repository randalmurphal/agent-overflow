import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,js,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}'],
  { query: '?raw', import: 'default', eager: true },
), { includeManual: true });

const errorSources = import.meta.glob<string>(
  '/src/**/*.{ts,js,svelte}',
  { query: '?raw', import: 'default', eager: true },
);

const SCRIPT_BLOCK_RE = /<script\b[^>]*>([\s\S]*?)<\/script>/gi;

function scriptBlocksOf(file: string, source: string): string[] {
  if (!file.endsWith('.svelte')) return [source];
  const blocks: string[] = [];
  for (const match of source.matchAll(SCRIPT_BLOCK_RE)) {
    blocks.push(match[1]);
  }
  return blocks;
}

function unwrapExpression(expr: ts.Expression): ts.Expression {
  let current = expr;
  while (true) {
    if (ts.isParenthesizedExpression(current) || ts.isAsExpression(current) || ts.isSatisfiesExpression(current)) {
      current = current.expression;
    } else {
      return current;
    }
  }
}

const HELPER_NAME_RE = /\b(?:escapeHtml|clamp)\b/;

function findHelperDeclarations(file: string, source: string): string[] {
  if (!HELPER_NAME_RE.test(source)) return [];
  const found: string[] = [];
  for (const block of scriptBlocksOf(file, source)) {
    const sf = ts.createSourceFile(file, block, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      if (ts.isFunctionDeclaration(node) && node.name) {
        if (node.name.text === 'escapeHtml') found.push('escapeHtml');
        if (node.name.text === 'clamp' && node.parameters.length === 3) found.push('three-argument clamp');
      } else if (ts.isVariableDeclaration(node) && ts.isIdentifier(node.name)) {
        if (node.name.text === 'escapeHtml') {
          found.push('escapeHtml');
        } else if (node.name.text === 'clamp' && node.initializer) {
          const init = unwrapExpression(node.initializer);
          if ((ts.isArrowFunction(init) || ts.isFunctionExpression(init)) && init.parameters.length === 3) {
            found.push('three-argument clamp');
          }
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  }
  return found;
}

describe('shared helper declarations', () => {
  it.each([
    'function clamp(a: number, b: number, c: number) {}',
    'function clamp(\n  a: number,\n  b: number,\n  c: number,\n) {}',
    'function clamp(\n  a: number, /* mid */\n  b: number,\n  c: number, // upper bound\n) {}',
    'function clamp(a: number, /* , */ b: number, c: number, /* upper bound */) {}',
    'const clamp = (a: number, b: number, c: number) => a;',
    'const clamp: (value: number, min: number, max: number) => number = (value, min, max) => value;',
    'const clamp: Clamp = (value, min, max) => value;',
    'const clamp: (\n value: number,\n min: number,\n max: number,\n) => number = (\n value,\n min,\n max,\n) => value;',
    'const clamp = (\n  a: number,\n  b: number,\n  c: number,\n) => a;',
    'const clamp = (\n  a: number,\n  b: number,\n  c: number, // upper bound\n) => a;',
    'const clamp = function (a: number, b: number, c: number) { return a; };',
  ])('recognizes a three-argument declaration: %s', (source) => {
    expect(findHelperDeclarations('sample.ts', source)).toContain('three-argument clamp');
  });

  it.each([
    'function clamp(px: number) {}',
    'function clamp(px: number, bounds: Bounds) {}',
    'function clamp(px: number, bounds: Bounds,) {}',
    'function clamp(\n  px: number, /* , */\n  bounds: Bounds, // upper bound\n) {}',
    'function clamp(px: number, bounds: Bounds, /* upper bound */) {}',
    'const clamp: (px: number, bounds: Bounds) => number = (px, bounds) => px;',
    'const clamp: Clamp = (px, bounds) => px;',
    'const clamp = (\n  px: number,\n  bounds: Bounds, // upper bound\n) => px;',
  ])('permits domain wrappers: %s', (source) => {
    expect(findHelperDeclarations('sample.ts', source)).toEqual([]);
  });

  it.each([
    'function escapeHtml(value: string) {}',
    'const escapeHtml = (value: string) => value;',
    'const escapeHtml: (value: unknown) => string = (value) => String(value);',
    'const escapeHtml: Escaper = (value) => value;',
  ])('recognizes an escapeHtml declaration: %s', (source) => {
    expect(findHelperDeclarations('sample.ts', source)).toContain('escapeHtml');
  });

  it('keeps HTML escaping and three-argument clamps in their canonical modules', () => {
    const offenders: string[] = [];
    for (const file of sources.files(/\.(?:ts|js|svelte)$/)) {
      const path = repoPath(file);
      const found = findHelperDeclarations(file, sources.text(file));
      for (const kind of found) {
        if (kind === 'escapeHtml' && path === 'lib/utils/html.ts') continue;
        if (kind === 'three-argument clamp' && path === 'lib/utils/math.ts') continue;
        offenders.push(`${path}: ${kind}`);
      }
    }
    expect(offenders).toEqual([]);
  });
});

function findErrorTernaries(file: string, source: string): number {
  if (!source.includes('instanceof')) return 0;
  let count = 0;
  const scan = (text: string): void => {
    const sf = ts.createSourceFile(file, text, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      if (ts.isConditionalExpression(node)) {
        const condition = unwrapExpression(node.condition);
        const yes = unwrapExpression(node.whenTrue);
        const no = unwrapExpression(node.whenFalse);
        if (ts.isBinaryExpression(condition) && condition.operatorToken.kind === ts.SyntaxKind.InstanceOfKeyword &&
          ts.isPropertyAccessExpression(yes) && yes.name.text === 'message' &&
          ts.isCallExpression(no) && no.arguments.length === 1) {
          const left = unwrapExpression(condition.left);
          const right = unwrapExpression(condition.right);
          const receiver = unwrapExpression(yes.expression);
          const callee = unwrapExpression(no.expression);
          const arg = unwrapExpression(no.arguments[0]);
          if (ts.isIdentifier(left) && ts.isIdentifier(right) && right.text === 'Error' &&
            ts.isIdentifier(receiver) && ts.isIdentifier(callee) && callee.text === 'String' &&
            ts.isIdentifier(arg) && left.text === receiver.text && left.text === arg.text) count++;
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  };
  if (file.endsWith('.svelte')) {
    const ast = parse(source, { modern: true });
    for (const script of [ast.instance, ast.module]) {
      if (script) {
        const content = script.content as unknown as { start: number; end: number };
        scan(source.slice(content.start, content.end));
      }
    }
    const visit = (value: unknown): void => {
      if (!value || typeof value !== 'object') return;
      if (Array.isArray(value)) {
        for (const child of value) visit(child);
        return;
      }
      const node = value as Record<string, unknown>;
      if (node.type === 'ConditionalExpression' && typeof node.start === 'number' && typeof node.end === 'number') {
        scan(`(${source.slice(node.start, node.end)})`);
        return;
      }
      for (const child of Object.values(node)) visit(child);
    };
    visit(ast.fragment);
  } else {
    scan(source);
  }
  return count;
}

describe('shared error formatting', () => {
  it.each([
    ['sample.ts', 'const m = (err instanceof Error) ? (err.message) : (String(err));'],
    ['sample.ts', 'const m = (err) instanceof (Error) ? (err).message : (String)((err));'],
    ['sample.js', 'const m = error instanceof Error ? error.message : String(error);'],
    ['sample.svelte', '<script lang="ts">const m = err instanceof Error ? err.message : String(err);</script>'],
    ['sample.svelte', '<script lang="ts" generics="T extends Record<string, unknown>">const m = err instanceof Error ? err.message : String(err);</script>'],
    ['sample.svelte', '<p>{err instanceof Error ? err.message : String(err)}</p>'],
    ['sample.svelte', '<p>{`Failed: ${err instanceof Error ? err.message : String(err)}`}</p>'],
  ])('recognizes the duplicate in %s', (file, source) => {
    expect(findErrorTernaries(file, source)).toBe(1);
  });

  it('does not flag distinct expressions', () => {
    expect(findErrorTernaries('sample.ts', 'const m = err instanceof Error ? err.message : String(other);')).toBe(0);
    expect(findErrorTernaries('sample.svelte', '<p>{err instanceof Error ? err.message : "fallback"}</p>')).toBe(0);
  });

  it('uses errString from lib/utils/errors.ts instead of hand-rolled formatting', () => {
    const offenders = Object.entries(errorSources)
      .filter(([file, source]) => file !== '/src/lib/utils/errors.ts' && findErrorTernaries(file, source))
      .map(([file]) => file.slice('/src/'.length));
    expect(offenders, 'Use errString from lib/utils/errors.ts').toEqual([]);
  });
});

type HelperDuplicate = 'byte formatter' | 'end truncation' | 'clipboard write' | 'ingest pane narrowing';

// Where each helper lives, and the files that may hold its shape for a stated reason.
const HELPER_HOMES: Record<HelperDuplicate, readonly string[]> = {
  // formatAttachmentSize; Go's attachment.FormatSize names it as its mirror.
  'byte formatter': [
    'lib/types/attachment.ts',
    // formatBytes: decimal units.
    'lib/utils/formatBytes.ts',
    // formatImageSize: whole units from 10 up, to fit under a thumbnail.
    'lib/utils/reviewImageRows.ts',
  ],
  'end truncation': ['lib/utils/truncate.ts'],
  // copyToClipboard, and the diagram copies that re-throw under their own label.
  'clipboard write': ['lib/utils/clipboard.ts', 'lib/utils/diagramClipboard.ts'],
  'ingest pane narrowing': ['lib/stores/panes.svelte.ts'],
};

function functionLike(node: ts.Node): node is ts.FunctionDeclaration | ts.ArrowFunction | ts.FunctionExpression | ts.MethodDeclaration {
  return ts.isFunctionDeclaration(node) || ts.isArrowFunction(node) || ts.isFunctionExpression(node) || ts.isMethodDeclaration(node);
}

function stringPieces(node: ts.Node): string[] {
  if (ts.isStringLiteralLike(node)) return [node.text];
  if (ts.isTemplateExpression(node)) return [node.head.text, ...node.templateSpans.map((span) => span.literal.text)];
  return [];
}

/** `value.slice(0, max)` followed by an ellipsis: `${value.slice(0, max)}…` or `value.slice(0, max) + '…'`. */
function cutWithEllipsis(node: ts.Expression): { value: string; max: string } | null {
  node = unwrapExpression(node);
  let slice: ts.Expression | undefined;
  if (ts.isTemplateExpression(node) && node.head.text === '' && node.templateSpans.length === 1 && node.templateSpans[0].literal.text === '…') {
    slice = node.templateSpans[0].expression;
  } else if (ts.isBinaryExpression(node) && node.operatorToken.kind === ts.SyntaxKind.PlusToken &&
    ts.isStringLiteralLike(unwrapExpression(node.right)) && (unwrapExpression(node.right) as ts.StringLiteralLike).text === '…') {
    slice = node.left;
  }
  if (!slice) return null;
  slice = unwrapExpression(slice);
  if (!ts.isCallExpression(slice) || slice.arguments.length !== 2) return null;
  const callee = unwrapExpression(slice.expression);
  if (!ts.isPropertyAccessExpression(callee) || callee.name.text !== 'slice') return null;
  const start = unwrapExpression(slice.arguments[0]);
  if (!ts.isNumericLiteral(start) || start.text !== '0') return null;
  return { value: callee.expression.getText(), max: unwrapExpression(slice.arguments[1]).getText() };
}

/** `value.length <= max` (keep is the `true` arm) or `value.length > max` (keep is the `false` arm). */
function lengthTest(node: ts.Expression): { value: string; max: string; keepWhen: boolean } | null {
  node = unwrapExpression(node);
  if (!ts.isBinaryExpression(node)) return null;
  const op = node.operatorToken.kind;
  if (op !== ts.SyntaxKind.LessThanEqualsToken && op !== ts.SyntaxKind.GreaterThanToken) return null;
  const left = unwrapExpression(node.left);
  if (!ts.isPropertyAccessExpression(left) || left.name.text !== 'length') return null;
  return { value: left.expression.getText(), max: unwrapExpression(node.right).getText(), keepWhen: op === ts.SyntaxKind.LessThanEqualsToken };
}

function isEndTruncation(test: ts.Expression, whenTrue: ts.Expression, whenFalse: ts.Expression): boolean {
  const check = lengthTest(test);
  if (!check) return false;
  const kept = unwrapExpression(check.keepWhen ? whenTrue : whenFalse).getText();
  const cut = cutWithEllipsis(check.keepWhen ? whenFalse : whenTrue);
  return kept === check.value && cut !== null && cut.value === check.value && cut.max === check.max;
}

function returned(statement: ts.Statement | undefined): ts.Expression | undefined {
  if (!statement) return undefined;
  if (ts.isReturnStatement(statement)) return statement.expression;
  if (ts.isBlock(statement) && statement.statements.length === 1) return returned(statement.statements[0]);
  return undefined;
}

const ESTREE_EXPRESSION = /Expression$|^Identifier$|^Literal$|^TemplateLiteral$/;

/** The source text of every outermost expression in a Svelte file's markup: tags, attributes, directives, blocks. */
function templateExpressions(source: string): string[] {
  const texts: string[] = [];
  const visit = (value: unknown): void => {
    if (!value || typeof value !== 'object') return;
    if (Array.isArray(value)) {
      for (const child of value) visit(child);
      return;
    }
    const node = value as Record<string, unknown>;
    if (typeof node.type === 'string' && ESTREE_EXPRESSION.test(node.type) && typeof node.start === 'number' && typeof node.end === 'number') {
      texts.push(source.slice(node.start, node.end));
      return;
    }
    for (const child of Object.values(node)) visit(child);
  };
  visit(parse(source, { modern: true }).fragment);
  return texts;
}

function findHelperDuplicates(file: string, source: string): HelperDuplicate[] {
  if (!/1024|…|\\u2026|writeText|iterPanes|ingestPanes/.test(source)) return [];
  const found: HelperDuplicate[] = [];
  const blocks = scriptBlocksOf(file, source);
  // A Svelte file's markup: each expression in it, parenthesized so it parses alone.
  if (file.endsWith('.svelte')) blocks.push(...templateExpressions(source).map((text) => `(${text});`));
  for (const block of blocks) {
    const sf = ts.createSourceFile(file, block, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
    const visit = (node: ts.Node): void => {
      if (functionLike(node) && node.body) {
        // A binary byte formatter: a function that divides by 1024 and names KB.
        let divides = false;
        let namesKB = false;
        const scan = (inner: ts.Node): void => {
          if (inner !== node && functionLike(inner)) return;
          if (ts.isNumericLiteral(inner) && inner.text === '1024') divides = true;
          if (stringPieces(inner).some((piece) => /\bKB\b/.test(piece))) namesKB = true;
          ts.forEachChild(inner, scan);
        };
        scan(node.body);
        if (divides && namesKB) found.push('byte formatter');
        // `if (value.length <= max) return value; return value.slice(0, max) + '…';`
        if (ts.isBlock(node.body)) {
          const statements = node.body.statements;
          for (let i = 0; i + 1 < statements.length; i++) {
            const guard = statements[i];
            const kept = ts.isIfStatement(guard) && !guard.elseStatement ? returned(guard.thenStatement) : undefined;
            const cut = returned(statements[i + 1]);
            if (ts.isIfStatement(guard) && kept && cut && isEndTruncation(guard.expression, kept, cut)) found.push('end truncation');
          }
        }
        // A function returning the registry's panes as the ingest role.
        const result = ts.isBlock(node.body) ? returned(node.body) : node.body;
        if (result && ts.isCallExpression(unwrapExpression(result)) &&
          unwrapExpression((unwrapExpression(result) as ts.CallExpression).expression).getText() === 'iterPanes' &&
          node.type?.getText().replace(/\s/g, '') === 'Iterable<ThreadPaneIngest>') {
          found.push('ingest pane narrowing');
        }
      }
      if ((ts.isFunctionDeclaration(node) || ts.isVariableDeclaration(node)) && node.name && ts.isIdentifier(node.name) && node.name.text === 'ingestPanes') {
        found.push('ingest pane narrowing');
      }
      if (ts.isConditionalExpression(node) && isEndTruncation(node.condition, node.whenTrue, node.whenFalse)) found.push('end truncation');
      if (ts.isPropertyAccessExpression(node) && node.name.text === 'writeText' && /\bclipboard\??$/.test(node.expression.getText())) {
        found.push('clipboard write');
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  }
  return found;
}

describe('consolidated helpers', () => {
  it.each<[HelperDuplicate, string]>([
    ['byte formatter', 'function size(n: number) { return n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KB`; }'],
    ['byte formatter', "const size = (n: number): string => (n < 1024 ? n + ' B' : (n / 1024).toFixed(1) + ' KB');"],
    ['end truncation', 'const t = v.length > 80 ? `${v.slice(0, 80)}…` : v;'],
    ['end truncation', 'const t = (v.length <= max) ? v : v.slice(0, max) + "…";'],
    ['end truncation', 'const t = v.length > 80 ? `${v.slice(0, 80)}\\u2026` : v;'],
    ['end truncation', 'function t(v: string, max: number) { if (v.length <= max) return v; return `${v.slice(0, max)}…`; }'],
    ['end truncation', 'function t(v: string, max: number) { if (v.length <= max) { return v; } return v.slice(0, max) + \'…\'; }'],
    ['clipboard write', 'await navigator.clipboard.writeText(url);'],
    ['clipboard write', 'await navigator.clipboard?.writeText(url);'],
    ['clipboard write', 'await globalThis.navigator.clipboard.writeText(url);'],
    ['ingest pane narrowing', 'function ingestPanes() { return []; }'],
    ['ingest pane narrowing', 'function panes(): Iterable<ThreadPaneIngest> { return iterPanes(); }'],
    ['ingest pane narrowing', 'const panes = (): Iterable<ThreadPaneIngest> => iterPanes();'],
  ])('recognizes a hand-rolled %s: %s', (kind, source) => {
    expect(findHelperDuplicates('sample.ts', source)).toContain(kind);
  });

  it.each<[HelperDuplicate, string]>([
    ['end truncation', "<script lang=\"ts\">let { name } = $props();</script>\n<span>{name.length <= 40 ? name : name.slice(0, 40) + '…'}</span>"],
    ['end truncation', '<p title={label.length > 20 ? `${label.slice(0, 20)}…` : label}>x</p>'],
    ['end truncation', "{#if open}<p>{(text.length > 9 ? `${text.slice(0, 9)}…` : text)}</p>{/if}"],
    ['clipboard write', '<button onclick={() => navigator.clipboard.writeText(url)}>Copy</button>'],
    ['clipboard write', '<button onclick={async () => { await navigator.clipboard.writeText(url); }}>Copy</button>'],
    ['byte formatter', '<span>{((n) => (n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KB`))(size)}</span>'],
  ])('recognizes a hand-rolled %s in Svelte markup: %s', (kind, source) => {
    expect(findHelperDuplicates('sample.svelte', source)).toContain(kind);
  });

  it('permits markup that calls the shared helpers', () => {
    expect(findHelperDuplicates('sample.svelte',
      '<button onclick={() => copyNote.copy(url)}>{truncateEnd(label, 40)} …</button>')).toEqual([]);
  });

  it.each([
    // A cut that keeps fewer characters than it tests for is a different contract.
    'const t = v.length > max ? `${v.slice(0, max - 1)}…` : v;',
    'const t = v.length > 80 ? `${v.slice(0, 80)}...` : v;',
    'const t = v.length > 80 ? `${other.slice(0, 80)}…` : v;',
    'const mb = (bytes / 1024 / 1024).toFixed(1) + " MB";',
    'await copyToClipboard(url);',
    'function panes(): Iterable<ProviderEventPane> { return iterPanes(); }',
  ])('permits distinct code: %s', (source) => {
    expect(findHelperDuplicates('sample.ts', source)).toEqual([]);
  });

  it('keeps byte formatting, end truncation, clipboard writes and ingest-pane narrowing in their canonical modules', () => {
    const offenders: string[] = [];
    for (const file of sources.files(/\.(?:ts|js|svelte)$/)) {
      const path = repoPath(file);
      for (const kind of findHelperDuplicates(file, sources.text(file))) {
        if (!HELPER_HOMES[kind].includes(path)) offenders.push(`${path}: ${kind}`);
      }
    }
    expect(offenders).toEqual([]);
  });
});
