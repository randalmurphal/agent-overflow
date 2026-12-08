// Which test files use Vitest's module-graph API (vi.mock, vi.doMock,
// vi.unmock, vi.doUnmock, vi.resetModules, also through Vitest's `vitest`
// export). Vitest keeps a mocked module's
// exports by module id for the life of a worker or page, so a file that
// uses it runs in a project that gives each file a fresh context
// (`unit-isolated`, `browser-isolated`; vitest.config.ts). Those files pay
// a fresh context each and are frozen in isolatedFiles.json: a new test
// replaces a module through a seam it owns (a binding mock, a store's
// factory) instead.

export const MODULE_GRAPH_API = /\b(?:vi|vitest)\.(?:mock|doMock|unmock|doUnmock|resetModules)\s*\(/;

// Comments, so a file that only mentions the API stays in its shared
// project. A `//` inside a string (a URL) starts no comment here.
const COMMENTS = /\/\*[\s\S]*?\*\/|(^|\s)\/\/.*$/gm;

/** Whether `source`, a test file's text, calls the module-graph API. */
export function usesModuleGraphApi(source: string): boolean {
  return MODULE_GRAPH_API.test(source.replace(COMMENTS, '$1'));
}

/** Throws unless the `files` found to call the module-graph API are those
 * `frozen` names: the list only shrinks. */
export function expectFrozenIsolatedFiles(project: string, files: readonly string[], frozen: readonly string[]): void {
  // globSync names a Windows path with backslashes.
  const found = files.map((file) => file.replaceAll('\\', '/'));
  const added = found.filter((file) => !frozen.includes(file));
  const stale = frozen.filter((file) => !found.includes(file));
  const problems = [
    ...added.map((file) => `${file} calls vi.mock, vi.doMock, vi.unmock, vi.doUnmock or vi.resetModules; replace the module through a seam it owns`),
    ...stale.map((file) => `${file} no longer calls the module-graph API; delete it from the list`),
  ];
  if (problems.length > 0) throw new Error(`src/test/config/isolatedFiles.json (${project}):\n  ${problems.join('\n  ')}`);
}
