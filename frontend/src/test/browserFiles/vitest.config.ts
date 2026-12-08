// The fixture files of scripts/check-browser-files.mjs, in the `browser`
// project's setting, run in order in one page. They are not test files, so
// no other run collects them.
import { resolve } from 'node:path';
import { defineConfig } from 'vitest/config';
import { BaseSequencer, type TestSpecification } from 'vitest/node';
import { browserProject } from '../../../vitest.config.ts';

const ORDER = [
  'leavesPage.fixture.ts', 'afterLeavesPage.fixture.ts',
  'skipsAll.fixture.ts', 'afterSkipsAll.fixture.ts',
  'failsLoading.fixture.ts', 'afterFailsLoading.fixture.ts',
];

const position = (spec: TestSpecification): number => {
  const index = ORDER.findIndex((name) => spec.moduleId.endsWith(`/${name}`));
  if (index < 0) throw new Error(`${spec.moduleId} is not in ORDER`);
  return index;
};

class FixtureOrder extends BaseSequencer {
  override async sort(files: TestSpecification[]): Promise<TestSpecification[]> {
    return [...files].sort((a, b) => position(a) - position(b));
  }
}

const project = browserProject('browser-files', ORDER.map((name) => `src/test/browserFiles/${name}`), [], false);

export default defineConfig({
  ...project,
  root: resolve(import.meta.dirname, '../../..'),
  test: {
    ...project.test,
    maxWorkers: 1,
    fileParallelism: false,
    sequence: { sequencer: FixtureOrder },
  },
});
