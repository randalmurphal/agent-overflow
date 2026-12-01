/** The JSON payload of the __AO_HARNESS__ stdout line. */
export interface HarnessBootstrap {
  url: string;
  port: number;
  token: string;
  dataRoot: string;
  dataDir: string;
  homeDir?: string;
  mockProvider: string;
  /** ao-mockforge, the fake gh and glab. Empty: every forge CLI call fails. */
  mockForge: string;
  pid: number;
  version: string;
  /**
   * This instance's durable UI-state identity, already threaded onto `url`
   * as `&cid=`. The harness socket declares the SAME id on its upgrade so
   * its RPCs resolve to the page's ui_state bucket — the backend scopes
   * that bucket by the connection, so a socket declaring nothing has no
   * bucket to read at all.
   */
  clientId?: string;
  startupError?: string;
}

/** How a backend was started, as a failing test's `backend-launch.json` records it. */
export interface HarnessLaunchRecord {
  binary: string;
  args: string[];
  /** The effective AO_HARNESS_TIMING. */
  harnessTiming: string;
  /** The whole environment the backend was started with (harness-env.ts). */
  env: Record<string, string>;
}

export interface LaunchOptions {
  /** Backend binary. Default: $AO_HARNESS_BIN, else <repo>/bin/agent-overflow. */
  binary?: string;
  /**
   * `binary` is a saved release that predates `--scan-scope-pid`, so the
   * launch omits it and that release scans as it always did.
   */
  savedRelease?: boolean;
  /**
   * ao-mockprovider path. Default: $AO_MOCKPROVIDER, else <repo>/bin's for
   * this build's backend, else next to `binary`.
   */
  mockProvider?: string;
  /**
   * ao-mockforge path. Default: $AO_MOCKFORGE, else <repo>/bin's for this
   * build's backend, else next to `binary` when one is there.
   */
  mockForge?: string;
  /** Data root. Default: a fresh temp dir, removed on close(). */
  dataDir?: string;
  /** Extra environment, over the allowlisted launch environment (harness-env.ts). */
  env?: Record<string, string>;
  /** Bound of the bootstrap-line launch step in ms. Default BOOTSTRAP_STEP_MS. */
  timeoutMs?: number;
  /** Hard per-process fallback when the Go launcher cannot install a kernel aggregate limit. */
  memoryLimitBytes?: number;
}
