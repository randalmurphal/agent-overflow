// The build's tools, as the upgrade corpus checks use them: the check's
// sandbox at its fixed root, the stamped version, and a read-only query of
// a database through `ao-harness db`. The harness tools themselves are
// productBinary's (src/product-process.ts).
import { mkdir, readFile, rm, stat, symlink, writeFile } from 'node:fs/promises';
import * as path from 'node:path';
import { execProduct, productBinary } from '../src/product-process.js';
import { buildSandbox, type Sandbox } from './update-launcher-helpers.js';

export const repoRoot = path.resolve(import.meta.dirname, '..', '..');

/** The rig root under its parent: fixed, because a corpus archive is relocatable only to the root it was made at. */
export const RIG_NAME = 'ao-upgrade-corpus';

/**
 * prepareRig builds the check's sandbox at `<parent>/ao-upgrade-corpus`
 * (parent defaults to /tmp), replacing what a previous run left there.
 */
export async function prepareRig(parent: string | undefined): Promise<Sandbox> {
  const root = path.join(parent ?? '/tmp', RIG_NAME);
  await rm(root, { recursive: true, force: true });
  await mkdir(root, { recursive: true });
  return buildSandbox(root);
}

/**
 * settleProviders gives the check's launcher-style boots the provider state
 * a real update finds, and no provider to run. Those boots start loops and
 * watches that came due, each of which starts its thread's session.
 *
 * The corpus's Claude transcripts are in the home its harness boots use
 * (`<dataRoot>/home`), not in the sandbox's, so the sandbox's home links
 * them: without one, an assistant's resume reads as a session the provider
 * cleaned up and the assistant moves to a new thread, archiving its old one
 * between two of the check's censuses.
 *
 * The settings name provider binaries that do not exist. A lineage corpus's
 * name the mock of the machine that built it, which runs wherever the
 * checkout sits at the same path, as on a CI runner; a clone carries no
 * settings, so the sandbox's recording CLIs would resolve. A harness boot
 * names its own mock again at every start.
 */
export async function settleProviders(rig: Sandbox): Promise<void> {
  const transcripts = path.join(rig.dataRoot, 'home', '.claude');
  if (await stat(transcripts).then(() => true, (error: NodeJS.ErrnoException) => {
    if (error.code === 'ENOENT') return false;
    throw error;
  })) await symlink(transcripts, path.join(rig.env.HOME, '.claude'));
  const settingsPath = path.join(rig.dataRoot, 'agent-overflow', 'settings.json');
  const saved = await readFile(settingsPath, 'utf8').catch((error: NodeJS.ErrnoException) => {
    if (error.code === 'ENOENT') return '{}';
    throw error;
  });
  const absent = path.join(rig.root, 'no-provider');
  const settings = { ...(JSON.parse(saved) as Record<string, unknown>), claudeBinaryPath: absent, codexBinaryPath: absent };
  await writeFile(settingsPath, JSON.stringify(settings, null, 2) + '\n', { mode: 0o600 });
}

/** The version `make harness-build` stamps into the candidate. */
export async function buildVersion(): Promise<string> {
  const config = await readFile(path.join(repoRoot, 'build', 'config.yml'), 'utf8');
  const match = /^ {2}version: "(.+)"$/m.exec(config);
  if (!match) throw new Error('build/config.yml names no version');
  return match[1];
}

/** Wall-clock milliseconds of one phase, kept for the report. */
export async function timed<T>(fn: () => Promise<T>): Promise<{ value: T; ms: number }> {
  const started = Date.now();
  const value = await fn();
  return { value, ms: Date.now() - started };
}

/**
 * dbQuery runs one read-only statement on dbPath. `attach` is a database
 * attached as `snap`, or schema names to database paths.
 */
export async function dbQuery<T>(dbPath: string, sql: string, attach?: string | Record<string, string>): Promise<T[]> {
  // --limit 0: every row; the default cap would cut a result short silently.
  const args = ['-o', 'json', 'db', '--file', dbPath, '--limit', '0'];
  const schemas = typeof attach === 'string' ? { snap: attach } : attach ?? {};
  for (const [name, file] of Object.entries(schemas)) args.push('--attach', `${name}=${file}`);
  const { stdout } = await execProduct(productBinary('ao-harness'), [...args, sql], {
    timeout: 10 * 60_000,
    maxBuffer: 256 * 1024 * 1024,
  });
  return JSON.parse(stdout) as T[];
}

/** The suffixes of the shadow tables FTS3, FTS4 and FTS5 create beside a virtual table. */
const shadowSuffixes = ['data', 'idx', 'content', 'docsize', 'config', 'segments', 'segdir', 'stat'];

/**
 * Every table of a schema, with the FTS shadow tables folded under their
 * virtual table. Only the shadow suffixes fold: a real table that shares the
 * prefix (thread_search_rows beside thread_search) is a table of its own.
 */
export async function tableNames(dbPath: string, schema: 'main' | 'snap', attach?: string): Promise<string[]> {
  const rows = await dbQuery<{ name: string; sql: string }>(dbPath,
    `SELECT name, sql FROM ${schema}.sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`, attach);
  const shadows = new Set(rows.filter((row) => /^CREATE VIRTUAL TABLE/i.test(row.sql))
    .flatMap((row) => shadowSuffixes.map((suffix) => `${row.name}_${suffix}`)));
  return rows.map((row) => row.name).filter((name) => !shadows.has(name));
}
