// A browser can refuse web storage outright (disabled, blocked site data, a
// sandboxed frame), and then every call throws, even reading the global,
// `typeof localStorage` included. Production code reaches `localStorage` or
// `sessionStorage` only inside a `try` block or an `ignoreThrow` callback,
// or through the guarded accessors in `utils/webStorage.ts`. The sites
// below throw on purpose: their state must fail closed, so a refusal stops
// the operation that needed it.

import ts from 'typescript';
import { parse } from 'svelte/compiler';
import { describe, expect, it } from 'vitest';
import { expectSiteAllowlistExact, repoPath, scannedSources } from '../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts'],
  { query: '?raw', import: 'default', eager: true },
));

const STORAGE = new Set(['localStorage', 'sessionStorage']);
const GLOBAL_OWNERS = new Set(['window', 'globalThis', 'self']);

/** A storage read: the bare global, or the global through `window`, `globalThis` or `self`. */
function storageAccess(node: ts.Node): boolean {
  if (ts.isIdentifier(node)) {
    if (!STORAGE.has(node.text)) return false;
    const parent = node.parent;
    if (ts.isPropertyAccessExpression(parent) && parent.name === node) return false;
    if (ts.isTypeReferenceNode(parent) || ts.isTypeQueryNode(parent)) return false;
    return !((ts.isPropertyAssignment(parent) || ts.isPropertySignature(parent)) && parent.name === node);
  }
  return ts.isPropertyAccessExpression(node) && STORAGE.has(node.name.text)
    && ts.isIdentifier(node.expression) && GLOBAL_OWNERS.has(node.expression.text);
}

function guarded(node: ts.Node): boolean {
  for (let child = node, parent = node.parent; parent; child = parent, parent = parent.parent) {
    if (ts.isTryStatement(parent) && parent.tryBlock === child) return true;
    if (ts.isCallExpression(parent) && parent.arguments.includes(child as ts.Expression)
      && ts.isIdentifier(parent.expression) && parent.expression.text === 'ignoreThrow') return true;
  }
  return false;
}

function scanScript(text: string, lineBase: number, out: number[]): void {
  const sf = ts.createSourceFile('scan.ts', text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const visit = (node: ts.Node): void => {
    if (storageAccess(node) && !guarded(node)) {
      out.push(lineBase + sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1);
      return;
    }
    ts.forEachChild(node, visit);
  };
  visit(sf);
}

function linesBefore(source: string, offset: number): number {
  let lines = 0;
  for (let i = source.indexOf('\n'); i !== -1 && i < offset; i = source.indexOf('\n', i + 1)) lines += 1;
  return lines;
}

/** Lines of unguarded storage reads in a script or a Svelte component's scripts. */
function unguardedStorage(file: string, source: string): number[] {
  if (!/\b(?:local|session)Storage\b/.test(source)) return [];
  const out: number[] = [];
  if (!file.endsWith('.svelte')) {
    scanScript(source, 0, out);
    return out;
  }
  const ast = parse(source, { modern: true });
  for (const script of [ast.module, ast.instance]) {
    if (!script) continue;
    const content = script.content as unknown as { start: number; end: number };
    scanScript(source.slice(content.start, content.end), linesBefore(source, content.start), out);
  }
  return out;
}

describe('unguarded storage detection', () => {
  it.each([
    ['a.ts', 'localStorage.getItem("k");'],
    ['a.ts', 'const n = sessionStorage.length;'],
    ['a.ts', 'window.localStorage.setItem("k", "v");'],
    ['a.ts', 'globalThis.sessionStorage.removeItem("k");'],
    ['a.ts', 'const s = localStorage;'],
    ['a.ts', 'function f() { try { g(); } catch { localStorage.removeItem("k"); } }'],
    ['a.ts', 'run(() => localStorage.clear());'],
    ['a.ts', 'const adapter = { store: localStorage };'],
    ['a.ts', 'if (typeof localStorage === "undefined") skip();'],
    ['a.ts', 'if (typeof window.sessionStorage !== "object") skip();'],
    ['a.svelte', '<script lang="ts">\n  localStorage.getItem("k");\n</script>'],
  ])('flags %s: %s', (file, source) => {
    expect(unguardedStorage(file, source)).toHaveLength(1);
  });

  it.each([
    ['a.ts', 'try { localStorage.getItem("k"); } catch { fallback(); }'],
    ['a.ts', 'try { run(() => sessionStorage.getItem("k")); } catch { fallback(); }'],
    ['a.ts', 'ignoreThrow(() => localStorage.setItem("k", "v"), "best-effort");'],
    ['a.ts', 'try { if (typeof localStorage === "undefined") skip(); } catch { fallback(); }'],
    ['a.ts', 'const s: { localStorage: Storage } = { localStorage: store };'],
    ['a.ts', 'let s: typeof localStorage | null = null;'],
    ['a.ts', 'readStorageValue("localStorage");'],
  ])('permits %s: %s', (file, source) => {
    expect(unguardedStorage(file, source)).toEqual([]);
  });

  it('reports the line of a site in a component script', () => {
    expect(unguardedStorage('a.svelte', '<p>x</p>\n<script lang="ts">\n  let a = 1;\n  localStorage.getItem("k");\n</script>')).toEqual([4]);
  });
});

const FAILS_CLOSED: Record<string, { count: number; reason: string }> = {
  'lib/native/networkTrust.ts': { count: 1, reason: 'a certificate pin that cannot be saved fails the pairing' },
  'lib/replica/catalogStamp.ts': { count: 5, reason: 'a catalog stamp that cannot be read or written stops replica use (replica/session.ts catches)' },
  'lib/stores/browserLock.svelte.ts': { count: 3, reason: 'the lock cannot tell it is off, so the app does not mount' },
  'lib/stores/frontendStorage.ts': { count: 1, reason: 'compares a storage event\'s area; no event arrives from refused storage' },
  'lib/transport/computerRoutes.ts': { count: 2, reason: 'an address that cannot be saved fails the save' },
  'lib/transport/ownDeviceConnections.ts': { count: 5, reason: 'unreadable exclusions pause automatic connections; an unsaved exclusion stops before credentials are forgotten' },
};

describe('raw storage', () => {
  it('is read only behind a guard, except where it fails closed', () => {
    const offenders = new Map<string, string[]>();
    for (const file of sources.files(/\.(?:ts|svelte)$/)) {
      const lines = unguardedStorage(file, sources.text(file));
      if (lines.length) offenders.set(repoPath(file), lines.map((line) => `line ${line}`));
    }
    expectSiteAllowlistExact(
      offenders,
      FAILS_CLOSED,
      'Web storage throws when the browser refuses it.',
      'Use the guarded accessors in utils/webStorage.ts for best-effort keys, '
        + 'or saveReported (stores/frontendStorage.ts) for a write whose failure the person must see.',
    );
  });
});
