// A CI runner's share of the gate. The toolchain job splits the spec files
// across runners (scripts/ci-suites.mjs, e2eShards), and each runner names
// its files in AO_E2E_SHARD_FILE, one path under the test directory per
// line. The filter narrows each project's testMatch to those files, so a
// spec file runs whole, in every project that runs it, on exactly one
// runner. Playwright's --test-list cannot do this: it matches the file a
// test is declared in, and a test of a shared *-flow.ts is declared there,
// not in the spec file that runs it.
import { existsSync, readFileSync } from 'node:fs';
import path from 'node:path';

import type { ProjectFileRules } from '../test-files.ts';

/** Playwright's default testMatch, which a project without its own uses. */
const DEFAULT_TEST_MATCH = /\.(spec|test)\.(c|m)?[jt]sx?$/;

const matches = (rules: RegExp | RegExp[] | undefined, file: string) =>
  (Array.isArray(rules) ? rules : rules ? [rules] : []).some((rule) => {
    rule.lastIndex = 0;
    return rule.test(file);
  });

const escape = (text: string) => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

/**
 * Returns `projects` with each one's testMatch narrowed to the files of
 * `shardFile` it runs, or `projects` itself when no shard file is set.
 * A project none of the files belong to runs nothing. It throws when the
 * file names nothing, a path outside `testDir` or a file that is not
 * there, or files no project runs, so a runner never passes on a share
 * it did not run. It throws on a --shard in `argv` too: Playwright would
 * shard the share again and run part of it.
 */
export function applyShardFilter<T extends Record<string, ProjectFileRules>>(
  testDir: string,
  topIgnore: RegExp,
  projects: T,
  shardFile = process.env.AO_E2E_SHARD_FILE,
  argv = process.argv,
): T {
  if (shardFile === undefined || shardFile === '') return projects;
  if (argv.some((arg) => arg === '--shard' || arg.startsWith('--shard='))) {
    throw new Error('AO_E2E_SHARD_FILE names a CI runner\'s share, which --shard would split again');
  }
  const names = readFileSync(shardFile, 'utf8')
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
  if (names.length === 0) throw new Error(`AO_E2E_SHARD_FILE ${shardFile} names no spec files`);
  const files = names.map((name) => {
    const file = path.resolve(testDir, name);
    if (!name.endsWith('.spec.ts') || path.isAbsolute(name) || path.relative(testDir, file).startsWith('..')) {
      throw new Error(`AO_E2E_SHARD_FILE names ${JSON.stringify(name)}, not a spec file under ${testDir}`);
    }
    if (!existsSync(file)) throw new Error(`AO_E2E_SHARD_FILE names ${name}, which is not in ${testDir}`);
    return file;
  });
  const claimed = new Set<string>();
  const narrowed = Object.fromEntries(
    Object.entries(projects).map(([name, rules]) => {
      const own = files.filter(
        (file) =>
          matches(rules.testMatch ?? DEFAULT_TEST_MATCH, file) && !matches(rules.testIgnore ?? topIgnore, file),
      );
      for (const file of own) claimed.add(file);
      return [name, { ...rules, testMatch: own.map((file) => new RegExp(`^${escape(file)}$`)) }];
    }),
  );
  const unclaimed = files.filter((file) => !claimed.has(file));
  if (unclaimed.length > 0) {
    throw new Error(`AO_E2E_SHARD_FILE names files no project runs: ${unclaimed.map((file) => path.relative(testDir, file)).join(', ')}`);
  }
  return narrowed as T;
}
