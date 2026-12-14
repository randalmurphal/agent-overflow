// Makes `vitest --changed` see the files a module imports with `?raw`.
//
// In the happy-dom projects the walk reads the client environment's
// module graph. There Vite marks a `?raw` import of a file it does not
// treat as JavaScript or CSS (a Go source, JSON, HTML, Markdown) as
// `?import&raw`, so the walk records the module as a watched file under
// its query id, and a change to the file itself never reaches the
// importer. Watching the file from the importer records it under its own
// path, which is the path the walk compares with the changed files.
//
// It also refuses a `?raw` import of a Go source outside GO_SOURCE_READERS.
// A test that reads a Go constant or table out of the source text restates
// its value with a pattern that drifts silently when the declaration is
// reformatted; internal/constgen generates such values into
// src/lib/generated/, which a test imports instead.
import { extname } from 'node:path';
import { parseAst, type Plugin } from 'vite';

type Node = { type: string; [key: string]: unknown };

// Script modules: by this plugin's turn their code is JavaScript.
const SCRIPT_EXTENSIONS = new Set(['.js', '.jsx', '.ts', '.tsx', '.mjs', '.mts', '.cjs', '.cts', '.svelte']);
// The extensions Vite imports as modules (its `knownJsSrcRE` and CSS
// languages): their `?raw` imports are walked already.
const MODULE_EXTENSIONS = new Set([
  ...SCRIPT_EXTENSIONS,
  '.css', '.less', '.sass', '.scss', '.styl', '.stylus', '.pcss', '.postcss',
]);

/**
 * The modules, by their path under frontend/, that may read Go sources, each
 * with why what it reads is not a value constgen could generate. The list
 * only shrinks (rawImportsPlugin.test.ts fails on an entry that no longer
 * reads Go).
 */
export const GO_SOURCE_READERS: Readonly<Record<string, string>> = {
  'src/lib/wireContractCallers.test.ts':
    "scans the wire's Go clients (internal/aocli, cmd/, the launcher packages) for a call site of every bound "
    + 'method and a subscription of every channel, which is source analysis of Go code, and reads '
    + 'methods_gen.go and channels.go for the Go names those call sites spell',
};

function readsGoSources(id: string): boolean {
  return Object.keys(GO_SOURCE_READERS).some((path) => id.endsWith(`/frontend/${path}`));
}

// The nodes that load a module by a literal specifier: `import`, `import()`,
// and the re-exports `export { … } from` and `export * from`.
const MODULE_SOURCE_NODES = new Set(['ImportDeclaration', 'ImportExpression', 'ExportNamedDeclaration', 'ExportAllDeclaration']);

function isRaw(id: string): boolean {
  const query = id.split('?')[1];
  return query !== undefined && query.split('&').includes('raw');
}

/** The specifiers of the module's static imports, re-exports and literal dynamic imports. */
function importSources(code: string): string[] {
  const sources: string[] = [];
  const visit = (node: unknown): void => {
    if (!node || typeof node !== 'object') return;
    if (Array.isArray(node)) {
      node.forEach(visit);
      return;
    }
    const n = node as Node;
    if (MODULE_SOURCE_NODES.has(n.type) && (n.source as Node | undefined)?.type === 'Literal') {
      const value = (n.source as Node).value;
      if (typeof value === 'string') sources.push(value);
    }
    for (const key of Object.keys(n)) if (key !== 'type') visit(n[key]);
  };
  visit(parseAst(code));
  return sources;
}

export function rawImportsPlugin(): Plugin {
  return {
    name: 'raw-imports',
    // Vitest 5 skips the disk cache for "import.meta.glob(" but misses
    // typed globs. Their expanded imports go stale when files come and go.
    configureVitest({ defineCacheKeyGenerator }) {
      defineCacheKeyGenerator(({ sourceCode }) => sourceCode.includes('import.meta.glob') ? false : undefined);
    },
    // After the glob plugin expands `import.meta.glob` into imports, and
    // before import analysis records the module's imports.
    enforce: 'post',
    async transform(code, id) {
      if (id.includes('/node_modules/') || id.includes('?') || !SCRIPT_EXTENSIONS.has(extname(id)) || !code.includes('raw')) return null;
      for (const source of importSources(code)) {
        if (!isRaw(source)) continue;
        const resolved = await this.resolve(source, id);
        if (resolved === null) throw new Error(`${id} imports ${source}, which does not resolve`);
        const file = resolved.id.split('?')[0];
        if (extname(file) === '.go' && !readsGoSources(id)) {
          throw new Error(
            `${id} imports the Go source ${source}: import the value from the module internal/constgen ` +
              'generates under src/lib/generated/ (add it to internal/constgen/specs.go), not from its source text',
          );
        }
        if (!MODULE_EXTENSIONS.has(extname(file))) this.addWatchFile(file);
      }
      return null;
    },
  };
}
