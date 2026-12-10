// TS client for the agent test harness: launches the real backend in
// --harness mode, parses the __AO_HARNESS__ bootstrap line, and speaks
// the transport wire (RPC by method name + event push) over one
// WebSocket. Playwright tests use it for backend setup (seed, scenario
// assignment, replay) and deterministic waits (harness:mock /
// harness:replay events) while the browser exercises the real SPA.
//
// This file is also the reference for driving the harness from any
// other client (Playwright MCP sessions, ad-hoc scripts): everything
// goes through the same bootstrap line + WS wire shown here.

import type { ChildProcess } from 'node:child_process';
import { mkdtemp, rm } from 'node:fs/promises';
import { createInterface } from 'node:readline';
import { tmpdir } from 'node:os';
import * as path from 'node:path';

import {
  captureProcessIdentity,
  captureProcessTreeProof,
  captureProcessGroupMemberProof,
  captureProcessGroupMemberProofForPID,
  terminateChildTreeAndWaitVerified,
  type ProcessIdentity,
  type ProcessGroupMemberProof,
  type ProcessTreeProof,
} from './harness-process.ts';
import { FALLBACK_MEMORY_LIMIT_BYTES } from './harness-watchdog.ts';
import { boundedCleanup } from './harness-cleanup.ts';
import { BackendConsoleLog } from './harness-console-log.ts';
import { launchEnvironment } from './harness-env.ts';
import { productBinary, spawnProduct } from './product-process.ts';
import {
  BOOTSTRAP_STEP_MS,
  LAUNCH_CLEANUP_MS,
  LAUNCH_STEP_MS,
  launchStep,
  processDiagnostics,
} from './harness-launch-step.ts';
import { terminateHarness } from './harness-teardown.ts';
import type { HarnessBootstrap, HarnessLaunchRecord, LaunchOptions } from './harness-types.ts';
import { HarnessApp } from './harness-app.ts';

export type { HarnessBootstrap, HarnessLaunchRecord, LaunchOptions } from './harness-types.ts';
export {
  currentEventWatchScope,
  EventWatchScope,
  HarnessApp,
  installTestInfoReader,
  openEventWatchScope,
  waitForEventIn,
  watchEventsIn,
} from './harness-app.ts';
export type {
  EventWatch,
  WireEvent,
  HarnessMockReport,
  HarnessMockEventData,
  McpResultFilter,
  McpToolsFilter,
  McpToolListing,
} from './harness-app.ts';

const BOOTSTRAP_PREFIX = '__AO_HARNESS__:';

// Product intervals every launched backend shortens (diagenv.HarnessTiming
// in internal/diagenv): no spec is about these cadences, and waiting them out
// dominated suite time. The pairing probe stays inside the credential
// routes' per-peer budget (internal/transport/ratelimit.go). A spec that
// needs product timing passes an empty AO_HARNESS_TIMING in `env`; one that
// needs a further interval passes `harnessTiming({...})`.
export const HARNESS_TIMING = 'pairing-probe=500ms,thread-poll=250ms,transfer-retry=250ms,pr-update-retry=250ms,pr-ci-live=250ms,pr-ci-follow=250ms,pr-ci-log-wait=500ms,wake-floor=1s,watch-failure-window=3s,usage-probe-gap=250ms,activity-flush=1s';

/**
 * The AO_HARNESS_TIMING launch environment with `overrides` over
 * HARNESS_TIMING, as Go durations by entry name: an override replaces the
 * default of its name. internal/boot/harness.go harnessTimers is the one list of
 * names, and the launch fails on a name it does not hold.
 */
export function harnessTiming(overrides: Record<string, string>): { AO_HARNESS_TIMING: string } {
  const entries = new Map(HARNESS_TIMING.split(',').map((entry) => entry.split('=') as [string, string]));
  for (const [name, value] of Object.entries(overrides)) entries.set(name, value);
  return { AO_HARNESS_TIMING: [...entries].map(([name, value]) => `${name}=${value}`).join(',') };
}

// macOS exposes /var and /tmp as root-owned aliases under /private. Normalize
// only those system prefixes; resolving arbitrary descendants would follow a
// caller-controlled symlink and weaken the harness ownership checks.
function normalizeSystemPath(value: string): string {
  const resolved = path.resolve(value);
  if (process.platform !== 'darwin') return resolved;
  if (resolved === '/var' || resolved.startsWith('/var/')) return `/private${resolved}`;
  if (resolved === '/tmp' || resolved.startsWith('/tmp/')) return `/private${resolved}`;
  return resolved;
}

/**
 * Where an owned data root is created: the temp directory, which in the
 * test namespace is a private tmpfs gone with the run. A root
 * AO_E2E_KEEP_FAILED_ROOT may keep goes in the host's temp directory
 * (internal/netisolate EnvHostTempDir) so it outlives the run.
 */
function dataRootParent(): string {
  const host = process.env.AO_NETISOLATE_HOST_TMPDIR;
  return process.env.AO_E2E_KEEP_FAILED_ROOT === '1' && host ? host : tmpdir();
}

/**
 * Launch a harness-mode backend and connect to its event wire. Every step
 * runs under its own bound (harness-launch-step.ts), so a launch that stalls
 * fails naming the step within `launchBudgetMs`.
 */
export async function launchHarness(opts: LaunchOptions = {}): Promise<HarnessApp> {
  const binary = opts.binary ?? productBinary('agent-overflow');
  // This build's backend runs this build's mock tools wherever it is: the
  // release workflow's AO_HARNESS_BIN sits in a directory without them. A
  // binary the caller names keeps the tools beside it unless told otherwise.
  const ownBuild = opts.binary === undefined;
  const mockProvider = opts.mockProvider ?? process.env.AO_MOCKPROVIDER ?? (ownBuild ? productBinary('ao-mockprovider') : undefined);
  const mockForge = opts.mockForge ?? process.env.AO_MOCKFORGE ?? (ownBuild ? productBinary('ao-mockforge') : undefined);
  const ownsDataDir = !opts.dataDir;

  if (process.env.AO_E2E_CONTAINED !== '1' && process.env.AO_E2E_FUNCTIONAL_MANAGED !== '1') {
    throw new Error(
      'launchHarness requires the fixed ao-harness-e2e launcher; run `pnpm test`, `pnpm harness:flow`, or `bin/ao-harness-e2e`',
    );
  }
  const requestedDataDir =
    opts.dataDir ??
    (await launchStep('create data dir', LAUNCH_STEP_MS, () => mkdtemp(path.join(dataRootParent(), 'ao-harness-'))));
  const dataDir = normalizeSystemPath(requestedDataDir);

  const args = ['--harness', '--data-dir', dataDir];
  if (mockProvider) args.push('--mock-provider', mockProvider);
  if (mockForge) args.push('--mock-forge', mockForge);
  // Dev-server discovery looks only at this process's tree, where a
  // suite's fake listeners live, and at the backend's own. Nothing else on
  // the machine is dialled.
  if (!opts.savedRelease) args.push('--scan-scope-pid', String(process.pid));
  // The backend runs in a process group of its own (below), so the group
  // teardown that stops a killed worker would miss it; it ends itself when
  // this worker is no longer its parent. Windows' Job Object owns the tree.
  if (!opts.savedRelease && process.platform !== 'win32') {
    args.push('--exit-with-parent', String(process.pid));
  }

  let consoleLog: BackendConsoleLog;
  try {
    consoleLog = await BackendConsoleLog.open(dataDir);
  } catch (error) {
    if (ownsDataDir) await removeOwnedRoot(dataDir, undefined, 'after console log error');
    throw new Error(`harness console log could not be opened under ${dataDir}: ${(error as Error).message}`);
  }
  // Built once so the record is exactly what spawnProduct passes: a full
  // launch environment given back to it as overrides comes out unchanged.
  const env = launchEnvironment({ AO_HARNESS_TIMING: HARNESS_TIMING, ...opts.env });
  const launch: HarnessLaunchRecord = { binary, args, harnessTiming: env.AO_HARNESS_TIMING ?? '', env };

  let child: ChildProcess;
  try {
    child = spawnProduct(binary, args, {
      memoryLimitBytes: opts.memoryLimitBytes ?? FALLBACK_MEMORY_LIMIT_BYTES,
      env,
      stdio: ['ignore', 'pipe', 'pipe'],
      // Give the backend and every provider/helper it starts an owned
      // process group. Teardown must never leave a descendant writing to
      // the run's database after the browser fixture has moved on.
      detached: true,
    });
  } catch (error) {
    if (ownsDataDir) await removeOwnedRoot(dataDir, consoleLog, 'after spawn error');
    else await closeConsoleLog(consoleLog);
    throw error;
  }
  let launchIdentity: ProcessIdentity | undefined;
  let launchMemberProof: ProcessGroupMemberProof | undefined;
  let launchTreeProof: ProcessTreeProof | undefined;
  // Every console line has been delivered by the time the child closes.
  child.once('close', () => {
    void consoleLog.close();
  });
  const stderrTail: string[] = [];
  createInterface({ input: child.stderr! }).on('line', (line) => {
    consoleLog.write(line);
    stderrTail.push(line);
    if (stderrTail.length > 200) stderrTail.shift();
    if (process.env.AO_HARNESS_DEBUG) console.error('[backend]', line);
  });
  const diagnose = processDiagnostics('backend', child, () => stderrTail, [
    `binary: ${binary}`,
    `data dir: ${dataDir}`,
  ]);
  const step = <T>(name: string, boundMs: number, work: () => Promise<T>): Promise<T> =>
    launchStep(name, boundMs, work, diagnose);
  // A failed launch is stopped before its error is thrown, under a bound of
  // its own, so a cleanup that stalls still reports the original failure.
  // `cleanup` answers the error to throw, or undefined for the original.
  const failure = async (error: unknown, cleanup: () => Promise<Error | undefined>): Promise<Error> => {
    const cause = error instanceof Error ? error : new Error(String(error));
    try {
      return (await launchStep('clean up failed launch', LAUNCH_CLEANUP_MS, cleanup, diagnose)) ?? cause;
    } catch (cleanupError) {
      return new Error(`${cause.message}\n${(cleanupError as Error).message}`, { cause });
    }
  };

  // Attach to stdout immediately. Fast-failing fixtures can print and exit
  // while the launch identity is still being authenticated on macOS.
  const bootstrapPromise = new Promise<HarnessBootstrap>((resolve, reject) => {
    createInterface({ input: child.stdout! }).on('line', (line) => {
      consoleLog.write(`[stdout] ${line}`);
      const at = line.indexOf(BOOTSTRAP_PREFIX);
      if (at === -1) return;
      try {
        resolve(JSON.parse(line.slice(at + BOOTSTRAP_PREFIX.length)) as HarnessBootstrap);
      } catch (err) {
        reject(new Error(`unparseable harness bootstrap line: ${line} (${err})`));
      }
    });
    child.on('exit', (code) => {
      reject(
        new Error(
          `harness exited with code ${code} before printing its bootstrap line\n` +
            `binary: ${binary}\nstderr:\n${stderrTail.join('\n')}`,
        ),
      );
    });
    if (child.exitCode !== null || child.signalCode !== null) {
      reject(
        new Error(
          `harness exited with code ${child.exitCode ?? 'signal'} before printing its bootstrap line\n` +
            `binary: ${binary}\nstderr:\n${stderrTail.join('\n')}`,
        ),
      );
    }
  });
  // Mark early rejection handled while identity capture is in flight. Awaiting
  // the original promise below still receives the same rejection.
  void bootstrapPromise.catch(() => undefined);

  try {
    launchIdentity = await step('identify process', LAUNCH_STEP_MS, () => captureProcessIdentity(child.pid));
  } catch (error) {
    if (child.exitCode !== null || child.signalCode !== null) {
      // The child can fail during runtime startup before the wrapper's exec
      // identity is observable. Continue through the normal bootstrap error
      // path so its stderr and owned data directory are still handled.
      launchIdentity = undefined;
    } else {
      throw await failure(error, async () => {
        const reason = (error as Error).message;
        let proof: ProcessGroupMemberProof | undefined;
        try {
          proof = await captureProcessGroupMemberProofForPID(child.pid);
        } catch (proofError) {
          return new Error(
            `harness launch could not authenticate child and could not inspect its process group; preserving the owned root: ${reason}; ${(proofError as Error).message}`,
          );
        }
        if (!proof) {
          return new Error(
            `harness launch could not authenticate child; preserving the owned root because no surviving process-group proof exists: ${reason}`,
          );
        }
        try {
          await terminateChildTreeAndWaitVerified(child, undefined, 'SIGKILL', proof);
        } catch (cleanupError) {
          return new Error(
            `harness launch could not authenticate child and cleanup failed; preserving the owned root: ${reason}; ${(cleanupError as Error).message}`,
          );
        }
        if (ownsDataDir) await removeOwnedRoot(dataDir, consoleLog, 'after identity error');
        return new Error(`harness launch could not authenticate child: ${reason}`);
      });
    }
  }
  const identity = launchIdentity;
  if (identity) {
    try {
      await step('capture process proofs', LAUNCH_STEP_MS, async () => {
        launchMemberProof = await captureProcessGroupMemberProof(identity);
        launchTreeProof = await captureProcessTreeProof(identity);
      });
    } catch (error) {
      console.error(`harness launch could not capture owned process-tree proof: ${(error as Error).message}`);
    }
  }

  let app: HarnessApp | undefined;
  try {
    const bootstrap = await step('bootstrap line', opts.timeoutMs ?? BOOTSTRAP_STEP_MS, () => bootstrapPromise);
    if (bootstrap.pid !== child.pid) {
      throw new Error(`harness bootstrap pid ${bootstrap.pid} does not match spawned pid ${child.pid}`);
    }
    if (normalizeSystemPath(bootstrap.dataRoot) !== dataDir) {
      throw new Error(
        `harness bootstrap data root ${bootstrap.dataRoot} does not match requested root ${dataDir}`,
      );
    }
    if (bootstrap.startupError) {
      throw new Error(`harness backend failed to start: ${bootstrap.startupError}`);
    }
    if (identity) {
      await step('refresh process proofs', LAUNCH_STEP_MS, async () => {
        const currentProof = await captureProcessGroupMemberProof(identity);
        if (currentProof) launchMemberProof = currentProof;
        try {
          launchTreeProof = await captureProcessTreeProof(identity);
        } catch (proofError) {
          console.error(
            `harness launch could not refresh owned process-tree proof: ${(proofError as Error).message}`,
          );
        }
      });
    }

    const started = new HarnessApp(
      child,
      bootstrap,
      consoleLog,
      launch,
      ownsDataDir ? dataDir : undefined,
      launchMemberProof,
      launchTreeProof,
      identity,
      stderrTail,
    );
    app = started;
    await step('connect', LAUNCH_STEP_MS, () => started.connect());
    await step('start watchdog', LAUNCH_STEP_MS, () =>
      started.startWatchdog(opts.memoryLimitBytes ?? FALLBACK_MEMORY_LIMIT_BYTES),
    );
    return started;
  } catch (error) {
    throw await failure(error, async () => {
      let safeToRemove = false;
      try {
        if (app) {
          await app.close();
        } else {
          await terminateHarness('SIGKILL', {
            child,
            watchdog: undefined,
            memberProof: launchMemberProof,
            treeProof: launchTreeProof,
            identity,
            complete: false,
            closed: false,
            socketOpen: () => false,
            shutdown: async () => undefined,
            closeSocket: () => undefined,
          });
        }
        safeToRemove = true;
      } finally {
        if (ownsDataDir && safeToRemove) await removeOwnedRoot(dataDir, consoleLog, 'after launch error');
      }
      return undefined;
    });
  }
}

async function closeConsoleLog(log: BackendConsoleLog): Promise<void> {
  try {
    await boundedCleanup(`close harness console log ${log.path}`, log.close());
  } catch (error) {
    console.error((error as Error).message);
  }
}

// Removes a root this launch created after a failed launch. The console
// log in it is closed first: Windows cannot remove a directory holding an
// open file. A close timeout and a removal failure are reported, not
// thrown over the launch error the caller is about to raise.
async function removeOwnedRoot(dataDir: string, log: BackendConsoleLog | undefined, context: string): Promise<void> {
  if (log) await closeConsoleLog(log);
  try {
    await boundedCleanup(`remove harness data dir ${dataDir}`, rm(dataDir, { recursive: true, force: true }));
  } catch (cleanupError) {
    console.error(`harness data-dir cleanup failed ${context}: ${(cleanupError as Error).message}`);
  }
}
