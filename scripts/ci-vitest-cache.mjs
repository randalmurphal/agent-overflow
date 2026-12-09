// Keeps the CI Vitest module cache to what one run read, so a saved cache
// does not carry every earlier run's transforms forward.
//
//   node scripts/ci-vitest-cache.mjs backdate STATE   after the restore
//   node scripts/ci-vitest-cache.mjs prune STATE      before the save
//
// Run from the checkout; the paths are scripts/ci-cache.mjs vitestPaths.
// Vitest reads an entry it reuses and writes nothing to it, so only the
// entry's access time shows the use. backdate sets every restored entry's
// access and modification times two hours back, which sets its change time
// to now, so the kernel refreshes the access time on the next read (relatime
// refreshes one older than the change time). It records that time, the entry
// count and whether this filesystem refreshes access times at all in STATE;
// prune then deletes the entries still at that time; one the run wrote has
// a fresh access time too. An entry is a file named by its 40-hex-digit
// key; the cache's metadata and tag stay.
//
// On a filesystem that does not refresh access times (noatime) prune keeps
// everything and says so, so the cache grows instead of going cold. prune
// fails when the run left no module cache or no results file where
// vitestPaths names them: Vitest moved one, and the save would drop it.
import { closeSync, existsSync, globSync, mkdirSync, mkdtempSync, openSync, readFileSync, readSync, readdirSync, rmSync, statSync, utimesSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { vitestPaths } from './ci-cache.mjs';

export const [moduleCache, results] = vitestPaths;

export const backdateSeconds = 2 * 60 * 60;

export function entries(cache) {
  if (!existsSync(cache)) return [];
  return readdirSync(cache).filter(name => /^[0-9a-f]{40}$/.test(name)).map(name => join(cache, name));
}

// readProbe reads a file as Vitest reads an entry.
function readProbe(file) {
  const fd = openSync(file, 'r');
  try {
    readSync(fd, Buffer.alloc(5));
  } finally {
    closeSync(fd);
  }
}

// refreshesAccess is whether reading a backdated file in dir moves its
// access time, as prune relies on.
export function refreshesAccess(dir, time, read = readProbe) {
  const probe = mkdtempSync(join(dir, '.atime-probe-'));
  try {
    const file = join(probe, 'probe');
    writeFileSync(file, 'probe');
    utimesSync(file, time, time);
    read(file);
    return statSync(file).atimeMs / 1000 > time;
  } finally {
    rmSync(probe, { recursive: true, force: true });
  }
}

export function backdate(cache, now = Date.now() / 1000) {
  const time = Math.floor(now) - backdateSeconds;
  mkdirSync(cache, { recursive: true });
  const all = entries(cache);
  for (const path of all) utimesSync(path, time, time);
  return { time, entries: all.length, atime: refreshesAccess(cache, time) };
}

export function prune(cache, state) {
  const unused = [];
  let kept = 0;
  let keptBytes = 0;
  let unusedBytes = 0;
  for (const path of entries(cache)) {
    const stats = statSync(path);
    if (stats.atimeMs / 1000 <= state.time) {
      unused.push(path);
      unusedBytes += stats.size;
    } else {
      kept++;
      keptBytes += stats.size;
    }
  }
  if (!state.atime) {
    return { kept: kept + unused.length, keptBytes: keptBytes + unusedBytes, deleted: 0, deletedBytes: 0, keptAll: true };
  }
  for (const path of unused) rmSync(path, { force: true });
  return { kept, keptBytes, deleted: unused.length, deletedBytes: unusedBytes, keptAll: false };
}

// written fails unless the run left both caches where vitestPaths names
// them.
export function written(root = '.') {
  const missing = [];
  if (!existsSync(resolve(root, moduleCache))) missing.push(moduleCache);
  if (globSync(results, { cwd: root }).length === 0) missing.push(results);
  if (missing.length > 0) {
    throw new Error(`the Vitest run left nothing at ${missing.join(' or ')}; update vitestPaths in scripts/ci-cache.mjs to where Vitest now keeps it`);
  }
}

const mib = n => `${(n / 2 ** 20).toFixed(1)} MiB`;

function main([command, statePath]) {
  if (!['backdate', 'prune'].includes(command) || !statePath) {
    throw new Error('usage: ci-vitest-cache.mjs backdate|prune STATE');
  }
  if (command === 'backdate') {
    const state = backdate(moduleCache);
    writeFileSync(statePath, JSON.stringify(state));
    console.log(`ci-vitest-cache: set ${state.entries} restored entries back to ${new Date(state.time * 1000).toISOString()}`);
    return;
  }
  written();
  const state = JSON.parse(readFileSync(statePath, 'utf8'));
  const result = prune(moduleCache, state);
  if (result.keptAll) {
    console.log(`::warning title=Vitest module cache not pruned::This filesystem does not refresh a file's access time when it is read, so the run's use of the ${state.entries} restored entries cannot be told apart; kept all ${result.kept} entries (${mib(result.keptBytes)}) (scripts/ci-vitest-cache.mjs).`);
    return;
  }
  console.log(`ci-vitest-cache: kept ${result.kept} entries (${mib(result.keptBytes)}), deleted ${result.deleted} this run did not read (${mib(result.deletedBytes)})`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  try {
    main(process.argv.slice(2));
  } catch (error) {
    console.error(`ci-vitest-cache: ${error.message}`);
    process.exitCode = 1;
  }
}
