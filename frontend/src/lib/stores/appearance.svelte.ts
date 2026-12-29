// The frontend's appearance selection and the theme files behind it.
// appearanceFiles.ts owns residency: a local desktop/controller watches its
// editable directory; a browser/phone owns an IndexedDB copy that survives
// computer removal. Explicit imports replace files, never preferences.
//
// ENTITY. "Appearance" is one app-global value (the mode plus one theme id
// per axis) over one directory of files, so this is a plain module store in
// the shape of `settings.svelte.ts`, not an `entityStore` and not a
// `keyedSignalRegistry`: there is no key, and the only backend resource is a
// watcher the BACKEND owns for the process lifetime, so there is nothing to
// acquire and nothing to release.
//
// TWO CAPABILITIES, NOT ONE FLAG. The theme RPCs target the DESKTOP's own
// config dir and are classified SEPARATELY: `GetThemeFiles` is LAN-allowed,
// while `SetAppearance` and `SetWindowBackgroundColor` are local-only. A
// remote browser or a view-only `--connect` session therefore READS the themes
// directory perfectly well and is REFUSED every write. Collapsing both into
// one `available` boolean inverted the per-client residency the spec promises
// (docs/architecture/theme-system.md §6.1): every `theme:changed` refetch adopted the
// desktop's selection, clobbered the client's own choice, and re-armed a write
// path that could only fail. So the two are tracked apart:
//
//   readAvailable; did `GetThemeFiles` answer? (themes, dir, file warnings)
//   writesRefused: is `SetAppearance` known refused, or was this session
//                   not on the host (`hasScope('host')`)? Both writes are
//                   host-scoped: the file is the desktop's own.
//
// A remote frontend keeps localStorage as the sole source of its selection.
// Its library migrates once from the legacy first host, then updates only by
// explicit import. Nothing clears writesRefused: a refusal is structural.
//
// LOCALSTORAGE IS THIS CLIENT'S DURABLE COPY of the selection, written on
// every change even where the RPCs work: it is what a browser session
// re-reads next launch. It is NOT what the first-paint boot script reads:
// that is `theme/themeApply.svelte.ts`'s own `agent-overflow:theme:boot`
// stamp, written from the APPLIED cascade. Two keys on purpose: one records
// what was chosen, the other what it looked like.
//
// GENERATIONS. Two tokens, a fresh object each time, keep concurrent answers
// from lying:
//
//   loadGeneration; replaced when a `GetThemeFiles` is issued. A landing
//                     answer whose token is not the newest is DROPPED, so two
//                     overlapping `theme:changed` refetches cannot land out of
//                     order and leave the older file content on screen.
//   writeGeneration: replaced by every local selection write. An in-flight
//                     refetch that was issued before it still contributes its
//                     FILES, but no longer adopts the wire's SELECTION: it
//                     read the file before the user's pick was persisted, and
//                     adopting it would silently revert the pick with nothing
//                     to heal it.

import { untrack } from 'svelte';
import { BUILTIN_CODE_THEME_ID, BUILTIN_UI_THEME_ID } from '../theme/builtins';
import {
  parseTheme,
  type ParsedTheme,
  type ThemeWarning,
} from '../theme/themeParse';
import { HOME_BACKEND } from '../transport/backendKey';
import { hasScope, pageGrantsResolved } from '../transport/scopes';
import { isScopeRefusal } from '../transport/scopeRefusal';
import { appendFNV1a32, FNV_OFFSET_BASIS_32 } from '../utils/fnv1a';
import { errString } from '../utils/errors';
import { readStorageValue, writeStorageValue } from '../utils/webStorage';
import { createStore } from '../utils/store.svelte';
import { SetAppearance, SetWindowBackgroundColor, ThemeAppearance } from './bindings';
import { readAppearanceFiles, usesFrontendAssetLibrary } from './appearanceFiles';
import { onFrontendAssetsChanged } from './frontendAssets';
import type { ThemeFiles } from './bindings';
import {
  getProtocolMismatchFor,
  isProtocolMismatchError,
  onTransportStatusChange,
} from './transportStatus.svelte';
import { wailsEventOn } from './wailsEvents';

/** Mode enum, mirroring `internal/theme`'s `allowedModes`. */
export type AppearanceMode = 'system' | 'light' | 'dark';

/**
 * Defaults mirror `internal/theme`'s DefaultAppearance, and they are the
 * built-in ids themselves rather than a second spelling of them: a rename in
 * `theme/builtins.ts` that this file did not follow would resolve to a theme
 * that does not exist and fall back with a warning.
 */
export const DEFAULT_UI_THEME = BUILTIN_UI_THEME_ID;
export const DEFAULT_CODE_THEME = BUILTIN_CODE_THEME_ID;

/**
 * The selection as the frontend holds it: every field present, so no
 * consumer has to re-apply a default the backend already applies.
 */
export interface AppearanceSelection {
  readonly mode: AppearanceMode;
  readonly uiTheme: string;
  readonly codeTheme: string;
  /**
   * Cached native-window ground, `#rrggbb`. Maintained by the applier, never
   * user-edited: see `internal/theme`'s Appearance doc comment.
   */
  readonly windowBackground: string;
}

const DEFAULT_SELECTION: AppearanceSelection = {
  mode: 'system',
  uiTheme: DEFAULT_UI_THEME,
  codeTheme: DEFAULT_CODE_THEME,
  windowBackground: '',
};

/** This client's durable copy of the selection. */
const STORAGE_KEY = 'agent-overflow:appearance';

// Must initialize before readLocalSelection runs at module evaluation. A
// temporal-dead-zone error inside that guarded read silently discards a valid
// saved selection. The host file happened to mask that bug on desktop.
const ID_PATTERN = /^[a-z0-9][a-z0-9-]{0,63}$/;
const HEX_PATTERN = /^#[0-9a-fA-F]{6}$/;

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------

const store = createStore();

// Read from storage at load and again at reset, so a reset starts from what
// storage holds, as a load does. The narrow boxes below restore after it.
const selection = store.raw<AppearanceSelection>(readLocalSelection);
/**
 * The mode, in a box of its own.
 *
 * Deliberately not derived from `selection` at the read site: `themeMode`'s
 * `getResolvedTheme()` is read by every palette consumer in the app, and
 * reading the whole selection box there made the applier's `windowBackground`
 * cache write (a value no consumer of the MODE can observe) wake every one
 * of them for a full re-resolve plus a `CSS.supports` pass that settled
 * identical. One narrow box costs one assignment per mode change.
 */
const selectionMode = store.state<AppearanceMode>(() => selection.current.mode);
const selectionUiTheme = store.state<string>(() => selection.current.uiTheme);
const selectionCodeTheme = store.state<string>(() => selection.current.codeTheme);
const themes = store.raw<readonly ParsedTheme[]>(() => []);
const fileWarnings = store.raw<readonly string[]>(() => []);
const directory = store.state(() => '');
const readAvailable = store.state(() => true);
const writesRefused = store.state(() => false);
const loaded = store.state(() => false);
/** A transient load failure, as a sentence. Null when there is nothing wrong. */
const loadError = store.state<string | null>(() => null);
// A digest of what the theme files say: it moves when an answer actually
// CHANGED a file's content, never merely because an answer arrived. It is the
// third component of the palette identity, and every move remounts every
// mermaid diagram ({#key}) and re-atlases every terminal, so a boot with no
// user themes, or a `theme:changed` for an unrelated file, must not move it.
const filesStamp = store.state(() => digestFiles([]));

const loadGeneration = store.value<object>(() => ({}));
const writeGeneration = store.value<object>(() => ({}));
const windowPaint = store.value<{ hex: string; done: Promise<void> } | null>(() => null);

export function getAppearance(): AppearanceSelection {
  return selection.current;
}

/**
 * The selected mode alone. `themeMode.svelte.ts` reads this rather than
 * `getAppearance().mode`: see `selectionMode`'s comment.
 */
export function getAppearanceMode(): AppearanceMode {
  return selectionMode.current;
}

/** Narrow UI/code theme boxes so `windowBackground` sync writes never wake theme apply. */
export function getAppearanceUiTheme(): string {
  return selectionUiTheme.current;
}

export function getAppearanceCodeTheme(): string {
  return selectionCodeTheme.current;
}

export function getAppearanceThemes(): readonly ParsedTheme[] {
  return themes.current;
}

/** Backend-side file warnings (unreadable, oversized, badly named). */
export function getAppearanceFileWarnings(): readonly string[] {
  return fileWarnings.current;
}

/** Absolute path of `<configDir>/themes`, or '' in a degraded session. */
export function getThemeDirectory(): string {
  return directory.current;
}

/**
 * False when this session has no themes directory to read: the theme files
 * RPC was refused by scope (`settings:read`), so only the built-ins are
 * selectable. Says nothing about whether the selection can be PERSISTED: that
 * is {@link isAppearanceWritable}.
 */
export function isThemeDirectoryAvailable(): boolean {
  return readAvailable.current;
}

/**
 * Whether this session can persist a selection to the desktop's config dir.
 * False in a view-only session and after any refused write; the selection
 * still applies and is still remembered in `localStorage`.
 */
export function isAppearanceWritable(): boolean {
  return !writesBlocked();
}

/** A transient failure to read the theme files, as a user-facing sentence. */
export function getAppearanceLoadError(): string | null {
  return loadError.current;
}

/**
 * Whether the first load attempt has completed: successfully, refused, or
 * failed. The applier gates its FIRST write on this: until the answer is in,
 * a selected user theme resolves to the built-in fallback, and writing that
 * would overwrite the boot script's cached first-paint CSS with the very
 * flash the stamp exists to prevent.
 */
export function isAppearanceLoaded(): boolean {
  return loaded.current;
}

export function getAppearanceFilesStamp(): string {
  return filesStamp.current;
}

function writesBlocked(): boolean {
  return writesRefused.current || !hasScope('host') || getProtocolMismatchFor(HOME_BACKEND) !== null;
}

// ---------------------------------------------------------------------------
// localStorage
// ---------------------------------------------------------------------------

function isMode(value: unknown): value is AppearanceMode {
  return value === 'system' || value === 'light' || value === 'dark';
}

function normalizeSelection(raw: Partial<Record<keyof AppearanceSelection, unknown>>): AppearanceSelection {
  const mode = isMode(raw.mode) ? raw.mode : DEFAULT_SELECTION.mode;
  const uiTheme =
    typeof raw.uiTheme === 'string' && ID_PATTERN.test(raw.uiTheme)
      ? raw.uiTheme
      : DEFAULT_SELECTION.uiTheme;
  const codeTheme =
    typeof raw.codeTheme === 'string' && ID_PATTERN.test(raw.codeTheme)
      ? raw.codeTheme
      : DEFAULT_SELECTION.codeTheme;
  const windowBackground =
    typeof raw.windowBackground === 'string' && HEX_PATTERN.test(raw.windowBackground)
      ? raw.windowBackground
      : '';
  return { mode, uiTheme, codeTheme, windowBackground };
}

function readLocalSelection(): AppearanceSelection {
  const raw = readStorageValue(STORAGE_KEY);
  if (!raw) return DEFAULT_SELECTION;
  try {
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed !== 'object' || parsed === null) return DEFAULT_SELECTION;
    return normalizeSelection(parsed as Record<string, unknown>);
  } catch {
    return DEFAULT_SELECTION;
  }
}

function writeLocalSelection(value: AppearanceSelection): void {
  // The config file is the durable copy where there is one, and a browser
  // session that cannot persist just re-picks next launch.
  writeStorageValue(STORAGE_KEY, JSON.stringify(value));
}

/** The ONE selection write. Keeps the narrow mode box from ever drifting. */
function setSelection(next: AppearanceSelection): void {
  selection.current = next;
  if (selectionMode.current !== next.mode) selectionMode.current = next.mode;
  if (selectionUiTheme.current !== next.uiTheme) selectionUiTheme.current = next.uiTheme;
  if (selectionCodeTheme.current !== next.codeTheme) selectionCodeTheme.current = next.codeTheme;
  writeLocalSelection(next);
}

// ---------------------------------------------------------------------------
// Content identity
// ---------------------------------------------------------------------------

interface WireThemeFile {
  readonly id: string;
  readonly raw: string;
}

/**
 * A digest of what the files SAY, not of the fact that an answer arrived.
 *
 * The SELECTION is deliberately not folded in. The palette identity is
 * `uiTheme|codeTheme|filesStamp`, so a selection change already moves it
 * through its first two components; adding it here would move the stamp as
 * well and charge a selection change two remounts instead of one.
 */
function digestFiles(files: readonly WireThemeFile[]): string {
  // Length-prefixed, so no separator has to be chosen that a raw file could
  // contain: `{id: 'ab', raw: 'c'}` and `{id: 'a', raw: 'bc'}` hash apart.
  let hash = FNV_OFFSET_BASIS_32;
  for (const file of files) {
    hash = appendFNV1a32(hash, `${file.id.length}:${file.id}${file.raw.length}:${file.raw}`);
  }
  return `${files.length}:${hash.toString(16)}`;
}

// ---------------------------------------------------------------------------
// Load
// ---------------------------------------------------------------------------

function applyFiles(files: ThemeFiles, adoptSelection: boolean): void {
  const accepted: WireThemeFile[] = [];
  const parsed: ParsedTheme[] = [];
  const rejected: string[] = [];
  for (const file of files.themes ?? []) {
    if (!file || typeof file.id !== 'string' || typeof file.raw !== 'string') continue;
    // The id becomes a selection value, a catalog key and a CSS-adjacent
    // lookup, and the store is the last line before all three: the same
    // doctrine `normalizeSelection` applies to the selection itself.
    if (!ID_PATTERN.test(file.id)) {
      rejected.push(
        `"${file.id.slice(0, 64)}" is not a usable theme id (lowercase letters, digits and dashes, 64 characters at most), so that file was skipped.`,
      );
      continue;
    }
    accepted.push({ id: file.id, raw: file.raw });
    parsed.push(parseTheme(file.id, file.raw));
  }

  themes.current = parsed;
  directory.current = files.dir ?? '';
  fileWarnings.current = [...(files.warnings ?? []), ...rejected];
  if (adoptSelection) {
    setSelection(normalizeSelection((files.appearance ?? {}) as Record<string, unknown>));
  }
  readAvailable.current = true;
  loaded.current = true;
  loadError.current = null;
  filesStamp.current = digestFiles(accepted);
}

/**
 * The read was REFUSED: this session has no themes directory at all. Latching
 * is correct here: `GetThemeFiles` is the LAN-allowed half of the pair, so a
 * session refused the read is refused both writes too.
 */
function degradeRefused(): void {
  themes.current = [];
  directory.current = '';
  fileWarnings.current = [];
  readAvailable.current = false;
  writesRefused.current = true;
  loaded.current = true;
  loadError.current = null;
  filesStamp.current = digestFiles([]);
}

/**
 * The read FAILED: a dropped socket, a timeout, a backend error.
 *
 * Nothing latches. A WebSocket blip during boot is not a reason to stop
 * persisting for the rest of the session, and it is not evidence that the
 * themes directory is gone: whatever files were already loaded stay in use,
 * the failure becomes user-facing state, and the next `theme:changed` or
 * transport reconnect retries.
 */
function degradeFailed(err: unknown): void {
  loaded.current = true;
  loadError.current = `The theme files could not be read (${errString(err)}). The app is using what it last loaded.`;
}

/**
 * Loads the theme files and the selection. Never rejects: an unavailable RPC
 * degrades to built-ins, and any other failure is reported as state and
 * retried later; a theme system that cannot load must not stop the app from
 * rendering.
 */
export async function loadAppearance(): Promise<void> {
  const generation = {};
  loadGeneration.current = generation;
  const writesAtIssue = writeGeneration.current;
  try {
    const files = await readAppearanceFiles();
    if (generation !== loadGeneration.current) return;
    // The FILES always land; the SELECTION only when this answer is still the
    // newest word on it: not when the session cannot persist a selection at
    // all (the wire's copy is then another machine's), and not when a local
    // pick was made after this request went out (the answer predates it).
    applyFiles(files, !writesBlocked() && writeGeneration.current === writesAtIssue);
  } catch (err) {
    if (generation !== loadGeneration.current) return;
    if (isScopeRefusal(err)) {
      degradeRefused();
      return;
    }
    console.warn('theme files could not be read; keeping the loaded themes', err);
    degradeFailed(err);
  }
}

/**
 * Subscribes to the backend's themes-directory watcher, and to the transport
 * edge behind it.
 *
 * Every watcher fire refetches, which is the agent-edit loop: write the file,
 * see the app repaint. The reconnect leg is what makes that loop survive an
 * outage; a `theme:changed` emitted while the socket was down is simply gone,
 * so the app would otherwise render a stale palette until something else
 * happened to reload.
 */
export function installAppearanceEvents(): () => void {
  const stopWatcher = wailsEventOn('theme:changed', () => {
    if (!usesFrontendAssetLibrary()) void loadAppearance();
  });
  const stopLocal = onFrontendAssetsChanged((kind) => {
    if (kind === 'themes' && usesFrontendAssetLibrary()) void loadAppearance();
  });
  let wasDown = false;
  const stopEdge = onTransportStatusChange((snapshot) => {
    if (snapshot.status !== 'connected') {
      wasDown = true;
      return;
    }
    if (!wasDown) return;
    wasDown = false;
    void loadAppearance();
  });
  return () => {
    stopWatcher();
    stopLocal();
    stopEdge();
  };
}

// ---------------------------------------------------------------------------
// Write
// ---------------------------------------------------------------------------

/** The keys `patch` replaced whose live value is still the one this write
 * set, with the values they had before it. A key written since is not this
 * write's to restore. */
function replacedKeys(
  previous: AppearanceSelection,
  patch: Partial<AppearanceSelection>,
  written: AppearanceSelection,
  live: AppearanceSelection,
): Partial<AppearanceSelection> {
  const picked: Record<string, unknown> = {};
  for (const key of Object.keys(patch) as (keyof AppearanceSelection)[]) {
    if (live[key] === written[key]) picked[key] = previous[key];
  }
  return picked as Partial<AppearanceSelection>;
}

/**
 * Applies a partial selection optimistically and persists it.
 *
 * The optimistic write is what makes a theme swap feel instant: the applier
 * re-resolves from this state, not from the RPC's answer. A refused or failed
 * write restores the keys this call replaced and no write has changed since,
 * OVER LIVE STATE, in the shape `settings.svelte.ts` established:
 * `syncWindowBackground` is a second writer on the same object, so restoring
 * a whole pre-call snapshot would revert a mode change that landed while
 * this RPC was in flight.
 */
export async function setAppearance(patch: Partial<AppearanceSelection>): Promise<void> {
  const previous = selection.current;
  const next = normalizeSelection({ ...previous, ...patch });
  if (
    next.mode === previous.mode &&
    next.uiTheme === previous.uiTheme &&
    next.codeTheme === previous.codeTheme &&
    next.windowBackground === previous.windowBackground
  ) {
    return;
  }
  // Supersede the selection half of any refetch already in flight: it read the
  // file before this pick existed.
  writeGeneration.current = {};
  setSelection(next);

  await pageGrantsResolved();
  if (writesBlocked()) return;
  // Aborted by the reset between tests (nothing resets this store in the
  // app): the answer then belongs to no selection here.
  const { signal } = store.lifetime;
  try {
    await SetAppearance(toWire(next));
  } catch (err) {
    if (signal.aborted) return;
    if (isScopeRefusal(err)) {
      // A read-only session: keep the local choice (it is the only copy that
      // can exist here) and stop trying to persist it.
      writesRefused.current = true;
      return;
    }
    if (isProtocolMismatchError(err)) {
      // Protocol mismatch: keep the local choice without rolling back while
      // the mismatch banner owns recovery.
      return;
    }
    console.error('Failed to save appearance:', err);
    writeGeneration.current = {};
    setSelection(normalizeSelection({ ...selection.current, ...replacedKeys(previous, patch, next, selection.current) }));
  }
}

function toWire(value: AppearanceSelection): ThemeAppearance {
  return new ThemeAppearance({
    mode: value.mode,
    uiTheme: value.uiTheme,
    codeTheme: value.codeTheme,
    // Absent means "no cached value yet" on the Go side, so an empty string
    // must not be sent as a value that would fail the hex check.
    ...(value.windowBackground ? { windowBackground: value.windowBackground } : {}),
  });
}

/**
 * Paints the native window ground and caches it for the NEXT launch's window
 * construction, but only when it actually moved.
 *
 * Both halves are deliberate and deliberately separate (see
 * `app_appearance.go#SetWindowBackgroundColor`): the RPC is the live repaint, the
 * persisted value is what `internal/boot/desktop.go` reads before a webview exists.
 * The change guard is what keeps this off the write path entirely for the
 * overwhelmingly common case of a theme that did not move the ground:
 * without it, every re-resolve would be an RPC and a file write.
 */
export async function syncWindowBackground(hex: string): Promise<void> {
  if (!HEX_PATTERN.test(hex)) return;
  if (untrack(writesBlocked)) return;
  // A return to the cached color must still supersede an in-flight paint.
  // Serialize the RPCs so a slow paint can never land after a newer one.
  const active = windowPaint.current;
  if (active) {
    active.hex = hex;
    return active.done;
  }
  // Read untracked: App.svelte calls this inside its applied-theme $effect,
  // so subscribing that effect to `selection` would re-fire on any failed
  // SetAppearance rollback and spin in a microtask loop.
  if (hex === untrack(() => selection.current.windowBackground)) return;
  const paint = { hex, done: Promise.resolve() };
  windowPaint.current = paint;
  paint.done = paintWindow(paint, store.lifetime.signal);
  return paint.done;
}

async function paintWindow(paint: { hex: string }, signal: AbortSignal): Promise<void> {
  try {
    for (;;) {
      const hex = paint.hex;
      try {
        await SetWindowBackgroundColor(hex);
      } catch (err) {
        if (isProtocolMismatchError(err)) return;
        if (!isScopeRefusal(err)) {
          console.warn('Failed to paint the native window background:', err);
        }
        // The cache is still useful after a failed paint. A refused write
        // below latches the refusal for subsequent calls.
      }
      if (signal.aborted) return;
      if (hex === paint.hex) await setAppearance({ windowBackground: hex });
      if (signal.aborted || hex === paint.hex || writesBlocked()) return;
    }
  } finally {
    if (!signal.aborted) windowPaint.current = null;
  }
}

// ---------------------------------------------------------------------------
// Warnings
// ---------------------------------------------------------------------------

/**
 * Every parse warning the loaded files produced, whether or not the file is
 * selected. Settings → Theme renders these grouped per file, which is
 * what answers the "my theme does nothing" case for a file that is not the
 * one applied: the applier only ever sees the two selected.
 */
export function getThemeParseWarnings(): readonly ThemeWarning[] {
  const out: ThemeWarning[] = [];
  for (const theme of themes.current) out.push(...theme.warnings);
  return out;
}
