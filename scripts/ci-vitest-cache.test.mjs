import { test } from 'node:test';
import assert from 'node:assert/strict';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { backdate, entries, moduleCache, prune, refreshesAccess, results, written } from './ci-vitest-cache.mjs';

const key = n => String(n).repeat(40);

function cache(t) {
  const dir = mkdtempSync(resolve(tmpdir(), 'ao-vitest-cache-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  writeFileSync(join(dir, '_metadata.json'), '{"lockfileHash":"x"}');
  writeFileSync(join(dir, 'CACHEDIR.TAG'), 'Signature: 8a477f597d28d172789f06886806bc55');
  for (const n of [1, 2, 3]) writeFileSync(join(dir, key(n)), `transform ${n}`);
  return dir;
}

test('this filesystem refreshes the access time of a backdated file it reads', t => {
  const dir = cache(t);
  const time = Math.floor(Date.now() / 1000) - 7200;
  assert.equal(refreshesAccess(dir, time), true);
  // A probe nothing reads reports what a noatime mount does.
  assert.equal(refreshesAccess(dir, time, () => {}), false);
  assert.deepEqual(readdirSync(dir).filter(name => name.startsWith('.atime-probe-')), [], 'the probe is removed');
});

test('prune deletes the restored entries the run did not read and keeps what it wrote', t => {
  const dir = cache(t);
  const state = backdate(dir);
  assert.equal(state.entries, 3);
  assert.equal(state.atime, true);
  // Vitest reads an entry it reuses and writes one it transformed.
  readFileSync(join(dir, key(1)));
  writeFileSync(join(dir, key(4)), 'transform 4');
  const result = prune(dir, state);
  assert.deepEqual(result, { kept: 2, keptBytes: 22, deleted: 2, deletedBytes: 22, keptAll: false });
  assert.deepEqual(entries(dir).map(path => path.slice(dir.length + 1)).sort(), [key(1), key(4)]);
  assert.ok(existsSync(join(dir, '_metadata.json')) && existsSync(join(dir, 'CACHEDIR.TAG')));
});

test('prune keeps everything where reads leave access times alone', t => {
  const dir = cache(t);
  const state = { ...backdate(dir), atime: false };
  const result = prune(dir, state);
  assert.equal(result.keptAll, true);
  assert.equal(result.kept, 3);
  assert.equal(entries(dir).length, 3);
});

test('a cold restore creates the cache directory and keeps what the run wrote', t => {
  const root = mkdtempSync(resolve(tmpdir(), 'ao-vitest-cache-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const dir = join(root, '.vitest-cache');
  const state = backdate(dir);
  assert.deepEqual({ entries: state.entries, atime: state.atime }, { entries: 0, atime: true });
  writeFileSync(join(dir, key(5)), 'new');
  assert.deepEqual(prune(dir, state), { kept: 1, keptBytes: 3, deleted: 0, deletedBytes: 0, keptAll: false });
});

test('prune fails when the run left no module cache or no results file where vitestPaths names them', t => {
  const root = mkdtempSync(resolve(tmpdir(), 'ao-vitest-cache-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  assert.throws(() => written(root), /left nothing at frontend\/node_modules\/\.vitest-cache or frontend\/node_modules\/\.vite\/vitest\/\*\/results\.json/);
  mkdirSync(join(root, moduleCache), { recursive: true });
  assert.throws(() => written(root), /left nothing at frontend\/node_modules\/\.vite\/vitest\/\*\/results\.json;/);
  const project = join(root, 'frontend/node_modules/.vite/vitest/da39a3ee5e6b4b0d3255bfef95601890afd80709');
  mkdirSync(project, { recursive: true });
  writeFileSync(join(project, 'results.json'), '{}');
  written(root);
  assert.match(results, /^frontend\/node_modules\/\.vite\/vitest\/\*\/results\.json$/);
});
