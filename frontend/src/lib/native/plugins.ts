// The Capacitor plugins the shell uses, loaded lazily and never
// statically.
//
// One module owns the imports so the alias story is stated once and the
// seams beside it read as ordinary code. Every loader answers null off the
// shell, so a caller writes `const app = await appPlugin(); if (!app)
// return;` and its web fallback is that early return rather than a
// branch on a platform name.
//
// **Dynamic, and guarded before the import is issued.** A static import
// would pull the plugin into the startup chunk of every build — fetched,
// parsed and evaluated on every desktop launch — which is the same
// bundling argument `lib/architecture.test.ts` rule 4 makes about the
// harness bridge. The guard is `isNativeShell()`, so on the desktop the
// import is not merely resolved to a stub, it never runs.
//
// **A failed load is null, not a throw.** These are optional capabilities
// on a platform that can decline them (a plugin the APK was built
// without, a bridge that has not finished installing). A seam that threw
// would take down whatever called it — which for the lifecycle seam is
// `main.ts`, before anything has mounted that could show an error.

import { isNativeShell } from './platform';

/** The Capacitor App plugin: pause/resume, the hardware back button. */
export interface AppPlugin {
  addListener(
    event: 'pause' | 'resume',
    handler: () => void,
  ): Promise<{ remove: () => Promise<void> }>;
  addListener(
    event: 'backButton',
    handler: (info: { canGoBack: boolean }) => void,
  ): Promise<{ remove: () => Promise<void> }>;
  exitApp(): Promise<void>;
}

/** The platform's biometric / device-credential prompt. */
export interface BiometricPlugin {
  authenticate(options: {
    reason?: string;
    allowDeviceCredential?: boolean;
    cancelTitle?: string;
    androidTitle?: string;
  }): Promise<void>;
}

/** The camera QR scanner. */
export interface ScannerPlugin {
  scanBarcode(options: { hint: number }): Promise<{ ScanResult: string }>;
}

/** One file as the backend's manifest describes it. Mirrors `bundle.File`. */
export interface BundleManifestFile {
  path: string;
  sha256: string;
  size: number;
}

/** A backend's bundle manifest, as `GET /bundle/manifest.json` answers it. */
export interface BundleManifest {
  id: string;
  version: string;
  minShellBuild: number;
  files: BundleManifestFile[];
}

/** What the shell is running, as the native store recorded it. */
export interface BundleState {
  /** The id being served, or '' when that is the APK's own assets. */
  current: string;
  /** A staged bundle the next cold start will adopt, or ''. */
  next: string;
  /** The id this launch has not yet confirmed healthy, or ''. */
  pendingHealth: string;
  /** The last id that reached `ready()`, or ''. */
  lastKnownGood: string;
  /** Ids that failed their first boot. Never downloaded again. */
  rolledBack: string[];
  /** The APK's own `versionCode`. 0 when the platform could not say. */
  versionCode: number;
  /** Present only in shells that enforce release ordering at publication. */
  orderedUpdates?: boolean;
  packagedVersion?: string;
  currentVersion?: string;
  nextVersion?: string;
}

/**
 * The in-app `Bundle` plugin: stage a downloaded bundle, confirm this
 * launch healthy, read what is installed.
 *
 * The only plugin here with no npm package — it is Java in
 * `mobile/android/app/src/main/java/dev/agentoverflow/app/`, registered
 * by `MainActivity`, so the JS half is a `registerPlugin` call rather
 * than an import (mobile/AGENTS.md § The bundle plugin).
 */
export interface BundleSyncPlugin {
  stage(options: {
    id: string;
    manifest: BundleManifest;
    archiveBase64: string;
  }): Promise<void>;
  ready(): Promise<void>;
  state(): Promise<BundleState>;
  discardPending(options: { id: string }): Promise<void>;
}

/** A per-backend revocable push relay grant + E2EE key provisioned natively. */
export interface PushGrantProvision {
  platform: string;
  grantId: string;
  sendSecret: string;
  /** 32-byte AES-256-GCM key, base64url encoded, for this grant only. */
  encKey: string;
}

/** A tap that reached the app, from the launch intent or a live one. */
export interface PushTap {
  id: string;
  /** The same JSON document the presentation carried. */
  target: string;
}

export interface PushCapabilities {
  relayPush: boolean;
  notificationSettings: boolean;
  revisionRetract: boolean;
}

/**
 * The in-app `Push` plugin: permission, relay enrollment, per-backend
 * revocable grants with native Keystore-wrapped E2EE keys, live socket
 * retractions, and tap routing.
 */
export interface PushNotificationPlugin {
  /** Runtime feature detection so bundles stay safe on older APKs (build 10018). */
  capabilities?(): Promise<Partial<PushCapabilities>>;
  requestPermission(): Promise<{ granted: boolean }>;
  /**
   * Ensure this phone installation is enrolled and challenge-verified at the
   * push relay. `configured` is false on keyless local dev builds.
   */
  ensureEnrolled(): Promise<{ configured: boolean; enrolled: boolean }>;
  /**
   * Provision (or return existing) per-backend relay grant and E2EE key for
   * `backendId`. The decryption key is persisted natively in Android Keystore.
   */
  provisionGrant(options: { backendId: string }): Promise<PushGrantProvision>;
  /**
   * Retire any superseded prior grant for `backendId` once the host has
   * confirmed `grantId` via `RegisterPushGrant`.
   */
  confirmGrantRegistered?(options: { backendId: string; grantId: string }): Promise<void>;
  /**
   * Immediately wipe local decryption key, cancel tray entries for `backendId`,
   * and unilaterally revoke the grant at the push relay (with offline retry).
   */
  revokeGrant(options: { backendId: string }): Promise<void>;
  /** Withdraw one tray notification by `<backendId>|<id>` tag, gated by monotonic revision. */
  retract(options: { id: string; rev?: number }): Promise<void>;
  /** Open the OS per-app notification channel settings screen. */
  openNotificationSettings(): Promise<void>;
  /** The tap this launch started with, once. `{}` when there was none. */
  takePendingTap(): Promise<Partial<PushTap>>;
  addListener(
    event: 'tap',
    handler: (tap: PushTap) => void,
  ): Promise<{ remove: () => Promise<void> }>;
  addListener(
    event: 'enrollmentChanged',
    handler: () => void,
  ): Promise<{ remove: () => Promise<void> }>;
}

/**
 * Hide `then` from a Capacitor plugin proxy.
 *
 * `registerPlugin` answers EVERY property read with a method wrapper, so
 * the proxy is a thenable whose `then` rejects with `"App.then()" is not
 * implemented`. Resolving a promise with it — which is what every
 * `async` accessor below does by returning it — makes the promise
 * machinery call that `then` with its own resolvers, and the outer
 * promise then never settles: `await appPlugin()` hung forever and took
 * the lifecycle, the lock prompt and the bundle health check with it
 * (first device run, 2026-09-03). Nothing else about the proxy changes;
 * every other read forwards to it.
 */
export function unthenable<T extends object>(plugin: T): T {
  return new Proxy(plugin, {
    get: (target, prop) => (prop === 'then' ? undefined : Reflect.get(target, prop, target)),
  });
}

async function loadModule<T>(load: () => Promise<T>): Promise<T | null> {
  if (!isNativeShell()) return null;
  try {
    return await load();
  } catch (err) {
    console.warn('native: a plugin did not load', err);
    return null;
  }
}

export async function appPlugin(): Promise<AppPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/app'));
  const plugin = (mod?.App as AppPlugin | null) ?? null;
  return plugin && unthenable(plugin);
}

export async function biometricPlugin(): Promise<BiometricPlugin | null> {
  const mod = await loadModule(() => import('@aparajita/capacitor-biometric-auth'));
  const plugin = (mod?.BiometricAuth as BiometricPlugin | null) ?? null;
  return plugin && unthenable(plugin);
}

export async function scannerPlugin(): Promise<ScannerPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/barcode-scanner'));
  const plugin = (mod?.CapacitorBarcodeScanner as ScannerPlugin | null) ?? null;
  return plugin && unthenable(plugin);
}

/**
 * The bundle-update plugin, or null off the shell.
 *
 * Registered rather than imported, and TYPE-TESTED before it is called:
 * `registerPlugin` is one of the stub's null exports in every build that
 * is not the shell's, and an APK built before this plugin existed would
 * answer a proxy whose calls reject. Both read as "no bundle sync" and
 * `bundleSync.ts` does nothing, which is the correct behaviour for a
 * phone that simply keeps running the bundle it has.
 */
// Cache registered Capacitor plugin proxies by name so repeated accessor calls
// never invoke Capacitor's `registerPlugin` twice (which logs a duplicate
// registration warning in the native WebView).
const registeredPlugins = new Map<string, object>();

function registerCachedPlugin<T extends object>(
  name: string,
  register: (pluginName: string) => T,
): T {
  const existing = registeredPlugins.get(name);
  if (existing) return existing as T;
  const created = unthenable(register(name));
  registeredPlugins.set(name, created);
  return created;
}

export async function bundlePlugin(): Promise<BundleSyncPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const register = mod?.registerPlugin as
    | ((name: string) => BundleSyncPlugin)
    | null
    | undefined;
  if (typeof register !== 'function') return null;
  try {
    return registerCachedPlugin('Bundle', register);
  } catch (err) {
    console.warn('native: the bundle plugin did not register', err);
    return null;
  }
}

/**
 * The push plugin, or null off the shell.
 *
 * Registered rather than imported, exactly as `bundlePlugin` is and for
 * the same reasons: it is Java in this repo with no npm package, and an
 * APK built before it existed answers a proxy whose calls reject. Both
 * read as "this phone cannot be woken", which `native/push.ts` treats as
 * a normal outcome rather than an error.
 */
export async function pushPlugin(): Promise<PushNotificationPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const register = mod?.registerPlugin as
    | ((name: string) => PushNotificationPlugin)
    | null
    | undefined;
  if (typeof register !== 'function') return null;
  try {
    return registerCachedPlugin('Push', register);
  } catch (err) {
    console.warn('native: the push plugin did not register', err);
    return null;
  }
}

/**
 * Probes which native push capabilities the installed APK implements.
 * An older APK (before relay push shipped) rejects `Push.capabilities()` with
 * Capacitor's UNIMPLEMENTED error, which cleanly maps to all-false instead of
 * crashing startup or settings.
 */
export async function pushCapabilities(
  bridge: PushNotificationPlugin | null,
): Promise<PushCapabilities> {
  const none: PushCapabilities = {
    relayPush: false,
    notificationSettings: false,
    revisionRetract: false,
  };
  if (bridge === null) return none;
  if (typeof bridge.capabilities !== 'function') {
    // Plain unit-test stubs that omit `capabilities` support relay push if
    // `ensureEnrolled` is present. On real Capacitor proxies every property is
    // a function, so older APKs enter the try/catch branch below.
    const hasRelay = typeof bridge.ensureEnrolled === 'function';
    return {
      relayPush: hasRelay,
      notificationSettings: typeof bridge.openNotificationSettings === 'function',
      revisionRetract: hasRelay,
    };
  }
  try {
    const caps = await bridge.capabilities();
    return {
      relayPush: caps?.relayPush === true,
      notificationSettings: caps?.notificationSettings === true,
      revisionRetract: caps?.revisionRetract === true,
    };
  } catch {
    return none;
  }
}

/**
 * The scanner's "this is a QR code" hint. Read off the plugin's own enum
 * when it is there and defaulted to its QR_CODE value otherwise, because
 * the enum is a plain number the plugin forwards to the native side and a
 * missing import must not turn into `undefined` on the wire.
 */
/**
 * Android's TextToSpeech, through the shell's `Speech` plugin
 * (`SpeechPlugin.java`). One playback is a session: `speak` queues every
 * piece from `from` and returns once they are queued; `progress` names the
 * piece starting and `done` how the session ended.
 */
export interface SpeechPlugin {
  voices(): Promise<{ voices: Array<{ id: string; name: string; lang: string; isDefault: boolean }> }>;
  speak(options: {
    session: string;
    pieces: string[];
    from: number;
    voiceId: string;
    rate: number;
    volume: number;
  }): Promise<void>;
  stop(options: { session: string }): Promise<void>;
  addListener(
    event: 'progress',
    handler: (event: { session: string; index: number }) => void,
  ): Promise<{ remove: () => Promise<void> }>;
  addListener(
    event: 'done',
    handler: (event: { session: string; outcome: 'ended' | 'stopped' | 'error'; message?: string }) => void,
  ): Promise<{ remove: () => Promise<void> }>;
}

/**
 * The speech plugin, or null off the shell. Registered rather than
 * imported, like `pushPlugin`: an APK built before it existed answers a
 * proxy whose calls reject, which reads as a phone with no voices.
 */
export async function speechPlugin(): Promise<SpeechPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const register = mod?.registerPlugin as
    | ((name: string) => SpeechPlugin)
    | null
    | undefined;
  if (typeof register !== 'function') return null;
  try {
    return registerCachedPlugin('Speech', register);
  } catch (err) {
    console.warn('native: the speech plugin did not register', err);
    return null;
  }
}

export async function qrCodeHint(): Promise<number> {
  const mod = await loadModule(() => import('@capacitor/barcode-scanner'));
  const hint = (mod?.CapacitorBarcodeScannerTypeHint as { QR_CODE?: number } | null)?.QR_CODE;
  return typeof hint === 'number' ? hint : 0;
}

/** Availability report from `BiometricKeyPlugin.isAvailable()`. */
export interface BiometricKeyAvailability {
  available: boolean;
  strongBoxSupported: boolean;
  reason: string;
}

/** A staged candidate key tracked durably by `BiometricKeyPlugin`. */
export interface BiometricKeyPendingCandidate {
  candidateId: string;
  publicKeyThumbprint: string;
  createdAtMs: number;
  ceremonyId?: string;
}

/** Result from `BiometricKeyPlugin.hasKey()`. */
export interface BiometricKeyHasKeyResult {
  exists: boolean;
  publicKeyJwk?: string;
  publicKeyThumbprint?: string;
  pendingCandidates?: BiometricKeyPendingCandidate[];
}

/** Result from `BiometricKeyPlugin.enrollKey()`. */
export interface BiometricKeyEnrollResult {
  candidateId: string;
  publicKeyJwk: string;
  publicKeyThumbprint: string;
  signature: string;
  keyLevel: 'strongbox' | 'tee';
}

/** Result from `BiometricKeyPlugin.signChallenge()`. */
export interface BiometricKeySignResult {
  signature: string;
}

/**
 * Hardware-backed biometric step-up signing plugin (`BiometricKeyPlugin.java`).
 * Each paired backend gets an isolated Android Keystore EC P-256 key unlocked
 * per signature via `BiometricPrompt.CryptoObject`.
 */
export interface BiometricKeyPlugin {
  isAvailable(): Promise<BiometricKeyAvailability>;
  hasKey(options: { alias: string }): Promise<BiometricKeyHasKeyResult>;
  enrollKey(options: {
    alias: string;
    challenge: string;
    ceremonyId?: string;
    title?: string;
    subtitle?: string;
  }): Promise<BiometricKeyEnrollResult>;
  commitEnrollment(options: { alias: string; candidateId: string }): Promise<{ committed: boolean }>;
  discardEnrollment(options: { alias: string; candidateId: string }): Promise<{ discarded: boolean }>;
  signChallenge(options: {
    alias: string;
    challenge: string;
    title?: string;
    subtitle?: string;
  }): Promise<BiometricKeySignResult>;
  deleteKey(options: { alias: string; expectedThumbprint?: string }): Promise<{ deleted: boolean }>;
}

/**
 * The hardware biometric step-up plugin, or null off the shell or on an APK
 * built before `BiometricKey` existed.
 */
export async function biometricKeyPlugin(): Promise<BiometricKeyPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const cap = mod?.Capacitor as
    | { isPluginAvailable?: (name: string) => boolean }
    | null
    | undefined;
  if (typeof cap?.isPluginAvailable === 'function' && !cap.isPluginAvailable('BiometricKey')) {
    return null;
  }
  const register = mod?.registerPlugin as
    | ((name: string) => BiometricKeyPlugin)
    | null
    | undefined;
  if (typeof register !== 'function') return null;
  try {
    return registerCachedPlugin('BiometricKey', register);
  } catch (err) {
    console.warn('native: the biometric key plugin did not register', err);
    return null;
  }
}

/**
 * One reading of the plugin's process-scoped update flow (`ApkUpdateFlow`),
 * as `state()` answers it and as every `state` event carries it.
 */
export interface ApkFlowState {
  /** `confirm`: Android waits on the person (`confirmInstall`, `cancel`). */
  phase: 'idle' | 'downloading' | 'installing' | 'confirm';
  /** The release in flight; on an `idle` event, the one that just ended. */
  version: string;
  written: number;
  /** -1 or 0 when the server named no size. */
  total: number;
  /** How a flow just ended, on its terminal `idle` event; '' otherwise. */
  outcome: '' | 'failed' | 'canceled';
  /** For `failed`: the download's sentence or Android's own, verbatim. */
  message: string;
}

/** What `ApkUpdatePlugin.state()` answers. */
export interface ApkUpdateState extends ApkFlowState {
  /** Earlier shells only support stable installs on tap. */
  canPrepare?: boolean;
  /** The installed APK's `versionCode`; 0 when Android could not say. */
  versionCode: number;
  versionName: string;
  /** Whether "Install unknown apps" is allowed for this app. */
  canRequestInstalls: boolean;
}

/**
 * In-app APK updates (`ApkUpdatePlugin.java`). The page names a release
 * version and build. The plugin builds the GitHub URL, caches the APK, opens a
 * `PackageInstaller` session and commits it, and publishes every change as
 * a `state` event. `install` and `confirmInstall` run only while the app is
 * in the foreground. `install` rejects with code `permission-needed`,
 * `busy`, `cancelled`, `not-foreground` or `invalid-version`, else with the
 * download's own sentence (also sent as the terminal `state` event).
 */
export interface ApkUpdatePlugin {
  state(): Promise<ApkUpdateState>;
  openInstallSettings(): Promise<{ canRequestInstalls: boolean }>;
  mainBuild(): Promise<{ versionCode: number }>;
  prepare(options: { version: string; versionCode: number }): Promise<void>;
  install(options: { version: string; versionCode?: number }): Promise<void>;
  /** Show Android's confirmation again while the phase is `confirm`. */
  confirmInstall(): Promise<void>;
  /** Cancel a download, or abandon a session waiting on confirmation. */
  cancel(): Promise<{ cancelled: boolean }>;
  addListener(
    event: 'state',
    handler: (event: ApkFlowState) => void,
  ): Promise<{ remove: () => Promise<void> }>;
}

/**
 * The APK update plugin, or null off the shell or on an APK built before
 * `ApkUpdate` existed, which therefore cannot update itself.
 */
export async function apkUpdatePlugin(): Promise<ApkUpdatePlugin | null> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const cap = mod?.Capacitor as
    | { isPluginAvailable?: (name: string) => boolean }
    | null
    | undefined;
  if (typeof cap?.isPluginAvailable === 'function' && !cap.isPluginAvailable('ApkUpdate')) {
    return null;
  }
  const register = mod?.registerPlugin as
    | ((name: string) => ApkUpdatePlugin)
    | null
    | undefined;
  if (typeof register !== 'function') return null;
  try {
    return registerCachedPlugin('ApkUpdate', register);
  } catch (err) {
    console.warn('native: the APK update plugin did not register', err);
    return null;
  }
}

export interface KeyboardPullPlugin {
  move(options: { pixels: number }): Promise<void>;
  finish(options: { hide: boolean; duration: number }): Promise<void>;
}

export async function keyboardPullPlugin(): Promise<KeyboardPullPlugin | null> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const cap = mod?.Capacitor as { isPluginAvailable?: (name: string) => boolean } | undefined;
  if (!cap?.isPluginAvailable?.('KeyboardPull') || typeof mod?.registerPlugin !== 'function') return null;
  try {
    return registerCachedPlugin('KeyboardPull', mod.registerPlugin as (name: string) => KeyboardPullPlugin);
  } catch (err) {
    console.warn('native: the keyboard plugin did not register', err);
    return null;
  }
}

interface FileSavePlugin {
  begin(options: { name: string; mime: string; size: number }): Promise<{ cancelled: boolean }>;
  write(options: { data: string }): Promise<void>;
  finish(options: { commit: boolean }): Promise<void>;
}

export async function fileSavePlugin(): Promise<FileSavePlugin> {
  const mod = await loadModule(() => import('@capacitor/core'));
  const cap = mod?.Capacitor as { isPluginAvailable?: (name: string) => boolean } | undefined;
  if (!cap?.isPluginAvailable?.('FileSave') || typeof mod?.registerPlugin !== 'function') {
    throw new Error('Update the Android app to save files to this device.');
  }
  return registerCachedPlugin('FileSave', mod.registerPlugin as (name: string) => FileSavePlugin);
}
