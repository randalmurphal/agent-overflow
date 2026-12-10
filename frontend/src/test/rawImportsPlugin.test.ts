import { describe, expect, it } from 'vitest';
import { GO_SOURCE_READERS, rawImportsPlugin } from './config/rawImportsPlugin';
import wireContractCallers from '../lib/wireContractCallers.test.ts?raw';

type Context = { resolve(source: string, importer: string): Promise<{ id: string } | null>; addWatchFile(file: string): void };

async function watched(code: string, id = '/repo/frontend/src/a.test.ts'): Promise<string[]> {
  const files: string[] = [];
  const context: Context = {
    resolve: async (source) => (source.includes('missing') ? null : { id: `/repo/${source.replace(/^(\.\.\/)+/, '')}` }),
    addWatchFile: (file) => files.push(file),
  };
  const hook = rawImportsPlugin().transform as (this: Context, code: string, id: string) => Promise<null>;
  await hook.call(context, code, id);
  return files;
}

describe('rawImportsPlugin', () => {
  it('watches the file behind a raw import of a non-module file, static or dynamic', async () => {
    expect(await watched(`import a from '../../docs/x.md?raw'; const b = import('../index.html?raw');`)).toEqual([
      '/repo/docs/x.md',
      '/repo/index.html',
    ]);
  });

  it('refuses a raw import of a Go source, static or dynamic', async () => {
    await expect(watched(`import a from '../../internal/x.go?raw';`)).rejects.toThrow('imports the Go source ../../internal/x.go?raw');
    await expect(watched(`const a = import('../../internal/x.go?raw');`)).rejects.toThrow('internal/constgen');
  });

  it('reads a re-export as the import it is: refuses a Go source and watches any other raw file', async () => {
    await expect(watched(`export { default as source } from './fixture.go?raw';`)).rejects.toThrow('imports the Go source ./fixture.go?raw');
    await expect(watched(`export * from './fixture.go?raw';`)).rejects.toThrow('imports the Go source ./fixture.go?raw');
    expect(await watched(`export { default as notes } from '../../docs/x.md?raw'; export const a = 1;`)).toEqual(['/repo/docs/x.md']);
  });

  it('lets a listed Go source reader through, and lists only modules that still read Go', async () => {
    const id = '/repo/frontend/src/lib/wireContractCallers.test.ts';
    expect(await watched(`import a from '../../internal/x.go?raw';`, id)).toEqual(['/repo/internal/x.go']);
    const sources: Record<string, string> = { 'src/lib/wireContractCallers.test.ts': wireContractCallers };
    expect(Object.keys(GO_SOURCE_READERS).sort()).toEqual(Object.keys(sources).sort());
    for (const [path, source] of Object.entries(sources)) expect(source, path).toMatch(/\.go(\?raw|')/);
  });

  it('leaves raw imports of scripts and stylesheets, which the walk already follows, and plain imports', async () => {
    expect(await watched(`import a from './a.svelte?raw'; import b from './b.css?raw'; import c from './c.json';`)).toEqual([]);
  });

  it('reads only script modules', async () => {
    expect(await watched(`.drawer { color: red }`, '/repo/frontend/src/a.css')).toEqual([]);
  });

  it('fails a raw import that does not resolve', async () => {
    await expect(watched(`import a from './missing.md?raw';`)).rejects.toThrow('imports ./missing.md?raw, which does not resolve');
  });
});
