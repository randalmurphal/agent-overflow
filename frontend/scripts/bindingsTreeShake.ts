// Build-time tree-shaking and per-symbol splitting for Wails-generated TS
// bindings under `frontend/bindings/agent-overflow/`.
//
// Why this exists:
//   1. `wails3 generate bindings -ts` emits `bindings/agent-overflow/app.ts`
//      (all ~670 RPC functions in one file) and 56 `models.ts` files with ~1,075
//      top-level `const $$createTypeN = $Create.Array(...)` calls without
//      `/*@__PURE__*/`. Bundlers treat those calls as side-effectful, retaining
//      unused bindings and models.
//   2. Because `app.ts` and `internal/app/models.ts` are monolithic modules,
//      any eager import of a single RPC forces every lazy feature's RPCs and
//      model classes (Trackers, Workflows, Settings, Review, Pairing) into the
//      eager startup chunk.
//
// This plugin keeps `frontend/bindings/` byte-identical on disk (so
// `make bindings-check` stays untouched) while splitting `app.ts` and
// `models.ts` into virtual per-symbol modules at build time so unused bindings
// are dead-code eliminated and lazy-only bindings land inside their lazy chunks.

import { existsSync, readFileSync } from 'node:fs';
import * as path from 'node:path';

const VIRTUAL_PREFIX = '\0ao-binding-split:';
const RUNTIME_SPECIFIER = '@wailsio/runtime';

export interface SplitBindingsResult {
  readonly barrelCode: string;
  readonly modules: ReadonlyMap<string, string>;
  readonly symbolCount: number;
}

interface ParsedImport {
  readonly kind: 'runtime' | 'namespace';
  readonly raw: string;
  readonly alias?: string;
  readonly specifier: string;
}

interface SymbolDecls {
  readonly name: string;
  readonly blocks: string[];
  hasValue: boolean;
}

/** Annotate pure `$Create.*(...)` factory calls so bundlers can tree-shake them. */
export function annotatePureCreateCalls(source: string): string {
  return source.replace(
    /(?<!\/\*@__PURE__\*\/\s*)\$Create\.(Array|Map|Nullable|Struct)\(/g,
    '/*@__PURE__*/ $Create.$1(',
  );
}

/** Strip JS/TS comments and string literals before scanning identifier references. */
function stripCommentsAndStrings(code: string): string {
  return code
    .replace(/\/\*[\s\S]*?\*\//g, ' ')
    .replace(/\/\/[^\n]*/g, ' ')
    .replace(/"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'/g, ' ');
}

function collectIdentifiers(code: string): Set<string> {
  const ids = new Set<string>();
  const cleaned = stripCommentsAndStrings(code);
  for (const match of cleaned.matchAll(/[A-Za-z_$][A-Za-z0-9_$]*/g)) {
    ids.add(match[0]);
  }
  return ids;
}

function normalizePosix(filePath: string): string {
  return filePath.split(path.sep).join('/');
}

export function virtualSymbolId(filePath: string, symbolName: string): string {
  return `${VIRTUAL_PREFIX}${normalizePosix(filePath)}::${symbolName}.ts`;
}

/**
 * Parse a Wails-generated `app.ts` or `models.ts` into a pure re-export barrel
 * plus one self-contained virtual TS module per exported symbol.
 *
 * Returns `null` if the file contains any top-level syntax outside Wails's
 * generated grammar, allowing the caller to fall back safely.
 */
export function splitGeneratedBindingsModule(
  source: string,
  filePath: string,
  resolveImport: (specifier: string) => string,
): SplitBindingsResult | null {
  const lines = source.split(/\r?\n/);
  const imports: ParsedImport[] = [];
  const symbols = new Map<string, SymbolDecls>();
  const symbolOrder: string[] = [];
  const createTypes = new Map<string, { order: number; line: string }>();

  let i = 0;
  let createTypeOrder = 0;

  function addSymbol(name: string, block: string, isValue: boolean): void {
    let entry = symbols.get(name);
    if (!entry) {
      entry = { name, blocks: [], hasValue: false };
      symbols.set(name, entry);
      symbolOrder.push(name);
    }
    entry.blocks.push(block);
    if (isValue) entry.hasValue = true;
  }

  while (i < lines.length) {
    const line = lines[i]!;
    const trimmed = line.trim();
    if (
      trimmed === ''
      || trimmed.startsWith('//')
      || trimmed.startsWith('/*')
      || trimmed.startsWith('*')
      || trimmed.startsWith('*/')
    ) {
      i++;
      continue;
    }

    if (line.startsWith('import ')) {
      const nsMatch = /^import \* as ([A-Za-z_$][A-Za-z0-9_$]*) from ["']([^"']+)["'];?$/.exec(trimmed);
      if (nsMatch) {
        imports.push({
          kind: 'namespace',
          raw: trimmed,
          alias: nsMatch[1],
          specifier: nsMatch[2]!,
        });
        i++;
        continue;
      }
      if (trimmed.includes(`"${RUNTIME_SPECIFIER}"`) || trimmed.includes(`'${RUNTIME_SPECIFIER}'`)) {
        imports.push({
          kind: 'runtime',
          raw: trimmed,
          specifier: RUNTIME_SPECIFIER,
        });
        i++;
        continue;
      }
      return null;
    }

    const createMatch = /^const (\$\$createType\d+) = /.exec(line);
    if (createMatch) {
      createTypes.set(createMatch[1]!, {
        order: createTypeOrder++,
        line: annotatePureCreateCalls(line),
      });
      i++;
      continue;
    }

    const blockMatch = /^export (function|class|enum) ([A-Za-z_$][A-Za-z0-9_$]*)\b/.exec(line);
    if (blockMatch) {
      const start = i;
      while (i < lines.length && lines[i] !== '}' && lines[i] !== '};') i++;
      if (i >= lines.length) return null;
      const block = annotatePureCreateCalls(lines.slice(start, i + 1).join('\n'));
      addSymbol(blockMatch[2]!, block, true);
      i++;
      continue;
    }

    const singleMatch = /^export (const|type) ([A-Za-z_$][A-Za-z0-9_$]*)\b/.exec(line);
    if (singleMatch) {
      addSymbol(singleMatch[2]!, annotatePureCreateCalls(line), singleMatch[1] === 'const');
      i++;
      continue;
    }

    return null;
  }

  if (symbolOrder.length === 0) return null;

  const runtimeImport = imports.find((imp) => imp.kind === 'runtime') ?? null;
  const nsImports = imports.filter((imp): imp is ParsedImport & { alias: string } => imp.kind === 'namespace' && !!imp.alias);
  const resolvedNs = new Map<string, string>();
  for (const imp of nsImports) {
    resolvedNs.set(imp.alias, resolveImport(imp.specifier));
  }

  const modules = new Map<string, string>();
  const barrelLines: string[] = [];
  const siblingEdges = new Map<string, string[]>();

  for (const name of symbolOrder) {
    const decl = symbols.get(name)!;
    const vid = virtualSymbolId(filePath, name);

    if (!decl.hasValue) {
      // Pure type aliases carry zero runtime code; keep them valid for TS strip.
      barrelLines.push(decl.blocks.join('\n'));
      continue;
    }

    barrelLines.push(`export { ${name} } from ${JSON.stringify(vid)};`);

    const declCode = decl.blocks.join('\n\n');
    const neededCreateTypes = new Set<string>();
    const queue: string[] = [];
    for (const id of collectIdentifiers(declCode)) {
      if (createTypes.has(id) && !neededCreateTypes.has(id)) {
        neededCreateTypes.add(id);
        queue.push(id);
      }
    }
    while (queue.length > 0) {
      const ctName = queue.pop()!;
      const ct = createTypes.get(ctName)!;
      for (const id of collectIdentifiers(ct.line)) {
        if (createTypes.has(id) && !neededCreateTypes.has(id)) {
          neededCreateTypes.add(id);
          queue.push(id);
        }
      }
    }

    const orderedCreateTypes = [...neededCreateTypes]
      .map((ctName) => createTypes.get(ctName)!)
      .sort((a, b) => a.order - b.order)
      .map((ct) => ct.line);

    const bodyText = orderedCreateTypes.length > 0
      ? `${declCode}\n\n${orderedCreateTypes.join('\n')}\n`
      : `${declCode}\n`;

    const allIds = collectIdentifiers(bodyText);
    const headerLines: string[] = [];

    if (runtimeImport && (allIds.has('$Call') || allIds.has('$CancellablePromise') || allIds.has('$Create'))) {
      headerLines.push(runtimeImport.raw);
    }

    for (const imp of nsImports) {
      if (allIds.has(imp.alias)) {
        const target = resolvedNs.get(imp.alias)!;
        headerLines.push(`import * as ${imp.alias} from ${JSON.stringify(target)};`);
      }
    }

    const deps: string[] = [];
    for (const otherName of symbolOrder) {
      if (otherName === name) continue;
      if (!allIds.has(otherName)) continue;
      const otherDecl = symbols.get(otherName)!;
      if (!otherDecl.hasValue) continue;
      deps.push(otherName);
      const otherVid = virtualSymbolId(filePath, otherName);
      headerLines.push(`import { ${otherName} } from ${JSON.stringify(otherVid)};`);
    }
    siblingEdges.set(name, deps);

    const modCode = headerLines.length > 0
      ? `${headerLines.join('\n')}\n\n${bodyText}`
      : bodyText;
    modules.set(vid, modCode);
  }

  // Splitting mutually recursive symbols in one file into separate ES modules
  // can trigger TDZ ReferenceErrors on top-level `const $$createTypeN = B.createFrom`.
  // Fall back to the whole file when any sibling cycle exists.
  if (hasCycle(siblingEdges)) return null;

  return {
    barrelCode: `${barrelLines.join('\n')}\n`,
    modules,
    symbolCount: modules.size,
  };
}

function hasCycle(edges: ReadonlyMap<string, readonly string[]>): boolean {
  // 0 = unvisited, 1 = visiting (on current stack), 2 = visited (cycle-free)
  const state = new Map<string, number>();
  function visit(node: string): boolean {
    const current = state.get(node) ?? 0;
    if (current === 1) return true;
    if (current === 2) return false;
    state.set(node, 1);
    for (const next of edges.get(node) ?? []) {
      if (visit(next)) return true;
    }
    state.set(node, 2);
    return false;
  }
  for (const node of edges.keys()) {
    if ((state.get(node) ?? 0) === 0 && visit(node)) return true;
  }
  return false;
}

function isSplittableBindingFile(filePath: string, bindingsRoot: string): boolean {
  const rel = normalizePosix(path.relative(bindingsRoot, filePath));
  if (rel.startsWith('..') || path.isAbsolute(rel)) return false;
  return rel === 'app.ts' || rel.endsWith('/models.ts');
}

function resolveBindingRelativeTs(fromFile: string, specifier: string): string {
  if (!specifier.startsWith('.')) return specifier;
  const base = path.resolve(path.dirname(fromFile), specifier);
  if (base.endsWith('.js')) {
    const asTs = `${base.slice(0, -3)}.ts`;
    if (existsSync(asTs)) return normalizePosix(asTs);
  }
  if (existsSync(base)) return normalizePosix(base);
  if (existsSync(`${base}.ts`)) return normalizePosix(`${base}.ts`);
  return normalizePosix(base);
}

/**
 * Vite build plugin that splits generated Wails bindings into virtual
 * per-symbol modules with `moduleSideEffects: false` and `/*@__PURE__*\/`
 * annotations so unused and lazy-only RPCs/models stay out of startup chunks.
 */
export function bindingsTreeShakePlugin(bindingsAgentOverflowDir: string): {
  name: string;
  apply: 'build';
  enforce: 'pre';
  buildStart: () => void;
  resolveId: (source: string, importer?: string) => { id: string; moduleSideEffects: boolean } | null;
  load: (id: string) => { code: string; moduleSideEffects: boolean } | null;
} {
  const bindingsRoot = path.resolve(bindingsAgentOverflowDir);
  const virtualModules = new Map<string, string>();
  const splitBarrels = new Map<string, string>();

  function ensureSplit(absPath: string): string | null {
    const key = normalizePosix(absPath);
    const cached = splitBarrels.get(key);
    if (cached !== undefined) return cached;
    const source = readFileSync(absPath, 'utf8');
    const result = splitGeneratedBindingsModule(
      source,
      absPath,
      (spec) => resolveBindingRelativeTs(absPath, spec),
    );
    if (!result) return null;
    for (const [vid, code] of result.modules) virtualModules.set(vid, code);
    splitBarrels.set(key, result.barrelCode);
    return result.barrelCode;
  }

  return {
    name: 'agent-overflow:bindings-tree-shake',
    apply: 'build',
    enforce: 'pre',
    buildStart() {
      virtualModules.clear();
      splitBarrels.clear();
    },
    resolveId(source, importer) {
      if (source.startsWith(VIRTUAL_PREFIX)) {
        return { id: source, moduleSideEffects: false };
      }
      if (!importer || importer.startsWith(VIRTUAL_PREFIX)) {
        // Virtual modules emit already-resolved POSIX paths (or '@wailsio/runtime').
        if (source.startsWith('/') && isSplittableBindingFile(source, bindingsRoot)) {
          return { id: source, moduleSideEffects: false };
        }
        return null;
      }
      if (!source.startsWith('.')) return null;
      const cleanImporter = importer.split('?')[0]!;
      const resolved = resolveBindingRelativeTs(cleanImporter, source);
      if (isSplittableBindingFile(resolved, bindingsRoot)) {
        return { id: resolved, moduleSideEffects: false };
      }
      return null;
    },
    load(id) {
      if (id.startsWith(VIRTUAL_PREFIX)) {
        const code = virtualModules.get(id);
        if (code !== undefined) return { code, moduleSideEffects: false };
        // Support loading a virtual symbol even if resolved before its parent file.
        const body = id.slice(VIRTUAL_PREFIX.length);
        const sepIdx = body.lastIndexOf('::');
        if (sepIdx > 0) {
          ensureSplit(body.slice(0, sepIdx));
          const loaded = virtualModules.get(id);
          if (loaded !== undefined) return { code: loaded, moduleSideEffects: false };
        }
        return null;
      }
      const cleanId = id.split('?')[0]!;
      if (!isSplittableBindingFile(cleanId, bindingsRoot)) return null;
      const barrel = ensureSplit(cleanId);
      if (barrel !== null) return { code: barrel, moduleSideEffects: false };
      const fallback = annotatePureCreateCalls(readFileSync(cleanId, 'utf8'));
      return { code: fallback, moduleSideEffects: false };
    },
  };
}
