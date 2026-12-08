import { expect, it } from 'vitest';
import { expectOwnListenerAndTimer, fixtureState } from './fixtureState';

const state = fixtureState();

it("starts after the previous file's import evaluated, without the listener the module added after its top-level await, with its own working", async () => {
  expect(state.lateEvaluations, 'the previous file retired before its import evaluated').toBe(1);
  expect((await expectOwnListenerAndTimer('afterLateImport')).late1).toBe(0);
});

it('shares the instance of the module the previous file loaded', async () => {
  const late = await import('./lateModule');
  expect(late.lateInstance()).toBe(1);
  expect(state.lateEvaluations).toBe(1);
});

it("runs the module's reset on retirement and between this file's tests", () => {
  // 1 when retiring lateImport.fixture.ts after lateModule loaded, plus 2 after tests 1 and 2 here.
  expect(state.lateResets).toBe(3);
});

it("finds the previous file's test module dropped from the worker's module graph", () => {
  const graph = (globalThis as { __vitest_worker__?: { evaluatedModules?: { getModulesByFile(file: string): ReadonlySet<{ evaluated: boolean; exports: unknown }> | undefined } } })
    .__vitest_worker__?.evaluatedModules;
  const nodes = [...(graph?.getModulesByFile(`${import.meta.dirname}/lateImport.fixture.ts`) ?? [])];
  expect(nodes.length, 'the worker evaluated the previous file').toBeGreaterThan(0);
  expect(nodes.map(({ evaluated, exports }) => ({ evaluated, exports }))).toEqual(nodes.map(() => ({ evaluated: false, exports: undefined })));
});
