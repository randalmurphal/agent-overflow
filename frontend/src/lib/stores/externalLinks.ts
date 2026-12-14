import { OpenExternalURL } from './bindings';
import { openBrowserTab } from './browserActions';
import { canPresentNativeBrowser } from './browserCompanion.svelte';
import { addErrorToast } from './toast.svelte';
import { runMode } from '../transport/runMode';
import type { BackendKey } from '../transport/backendKey';
import { errString } from '../utils/errors';
import { isModClick } from '../utils/modClick';
import { parsePreviewTarget } from '../utils/previewLinkExtension';
import { PATH_LINK_HREF_PREFIX } from '../utils/pathLinkExtension';
import { FORGE_ATTACHMENT_HREF_PREFIX } from '../utils/forgeAttachments';
import { isOpenableScheme, urlScheme } from '../markdown';
import { createLifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';

/**
 * What a preview anchor's click does, supplied by `stores/devServers`.
 *
 * Taken by REGISTRATION rather than by import, and for the reason the
 * pane registry arms its focused-pane resolver the same way: that store
 * opens a minted URL through `handleExternalURL` below, so an import back
 * from here would close a ring around two modules that both run at boot.
 * The store installs these in `initDevServers()` and clears them on
 * teardown; with none installed there are no preview anchors in the
 * document either, because the rewrite is armed by the same list frame.
 */
export interface PreviewLinkActions {
  open: (threadId: string, port: number, path: string) => Promise<void>;
  routed: (threadId: string) => boolean;
  allow: (backend: BackendKey, port: number) => Promise<void>;
}

const store = createStore();
const previewActions = store.value<PreviewLinkActions | null>(() => null);

export function installPreviewLinkActions(actions: PreviewLinkActions | null): void {
  previewActions.current = actions;
}

/**
 * An absolute http(s) URL with a host, normalized, or null. The web-only
 * subset: PR pages, dev servers, approval flows, anything that must be a
 * page. For "what a click may hand to the OS" see `openableExternalURL`.
 */
export function safeExternalURL(raw: string | null | undefined): string | null {
  if (!raw) return null;
  const value = raw.trim();
  const schemeMatch = /^https?:\/\//.exec(value);
  if (!schemeMatch) return null;
  const authority = value.slice(schemeMatch[0].length).split(/[/?#]/, 1)[0];
  if (!authority) return null;
  try {
    const url = new URL(value);
    if (url.protocol !== 'https:' && url.protocol !== 'http:') return null;
    return url.host ? url.href : null;
  } catch {
    return null;
  }
}

/**
 * A URL a link click may open, normalized, or null. Every scheme the
 * reader's OS registers a handler for (`mailto:`, `tel:`, `vscode://`,
 * `obsidian://`, …) is theirs to open; the deny-list in
 * `markdown/render/elements/urlSchemes.ts` and `file:` are not, and the
 * backend opener (`internal/externalurl`) refuses the same set. http(s)
 * additionally needs a host.
 */
export function openableExternalURL(raw: string | null | undefined): string | null {
  if (!raw) return null;
  const value = raw.trim();
  const scheme = urlScheme(value);
  if (scheme === null || !isOpenableScheme(scheme)) return null;
  if (scheme === 'http' || scheme === 'https') return safeExternalURL(value);
  try {
    return new URL(value).href;
  } catch {
    return null;
  }
}

/**
 * Narrow a URL to the loopback dev-server subset. Backend triage already
 * classifies command output (internal/triage/dev_server_url.go), but meta
 * is untrusted data by the time it reaches a row, so the affordance
 * re-validates before offering to open anything. Wildcard bind addresses
 * are deliberately NOT accepted here — the backend rewrites 0.0.0.0 / ::
 * to localhost, and a browser cannot navigate to the raw form.
 */
export function loopbackDevServerURL(raw: string | null | undefined): string | null {
  const safeURL = safeExternalURL(raw);
  if (!safeURL) return null;
  try {
    return isLoopbackHostname(new URL(safeURL).hostname) ? safeURL : null;
  } catch {
    return null;
  }
}

/** Compact `host:port` label for a dev-server affordance. */
export function devServerLabel(url: string): string {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}

export async function handleExternalURL(raw: string): Promise<boolean> {
  const safeURL = openableExternalURL(raw);
  if (!safeURL) return false;
  if (!canUseHostOpenExternalURL()) {
    window.open(safeURL, '_blank', 'noopener,noreferrer');
    return true;
  }
  try {
    await OpenExternalURL(safeURL);
    return true;
  } catch (err) {
    addErrorToast(`Failed to open browser: ${errString(err)}`, err);
    return true;
  }
}

export function canUseHostOpenExternalURL(hostname = currentHostname()): boolean {
  if (runMode() === 'client') return false;
  if (!hostname) return false;
  return isLoopbackHostname(hostname);
}

/** Installs the click delegate; App.svelte owns the returned disposer. */
export function installExternalLinkDelegate(): () => void {
  const life = createLifetime();
  if (typeof document === 'undefined') return life.dispose;
  life.listen(document, 'click', handleExternalLinkClick);
  life.listen(document, 'auxclick', handleExternalLinkClick);
  return life.dispose;
}

/**
 * Resolve the external URL an event landed on, or null when the target is
 * not an outbound link. Shared by the click delegate and the right-click
 * menu host so both agree on what counts as external: path links
 * (`agent-overflow:open?path=…`) are an editor affordance and forge
 * attachments (`agent-overflow:forge?…`) are a save-or-download action,
 * neither of them a URL, and anything `openableExternalURL` refuses is left
 * to the browser.
 */
export function externalURLForEventTarget(target: EventTarget | null): string | null {
  if (!(target instanceof Element)) return null;
  const link = target.closest<HTMLAnchorElement>('a[href]');
  if (!link) return null;
  const rawHref = link.getAttribute('href');
  if (rawHref && (rawHref.startsWith(PATH_LINK_HREF_PREFIX)
    || rawHref.startsWith(FORGE_ATTACHMENT_HREF_PREFIX))) return null;
  return openableExternalURL(rawHref);
}

/**
 * The preview anchor a click landed on, or null. The anchor's `href` stays
 * the ORIGINAL `localhost:<port>` URL so copying and inspecting it say what
 * the agent said; where it goes is decided here, from the data attributes
 * the markdown rewrite stamped (`utils/previewLinkExtension.ts`).
 */
function previewLinkForEventTarget(target: EventTarget | null): HTMLElement | null {
  if (!(target instanceof Element)) return null;
  return target.closest<HTMLElement>('[data-preview-port]');
}

function threadIdForTarget(target: EventTarget | null): string {
  if (!(target instanceof Element)) return '';
  return target.closest<HTMLElement>('[data-thread-id]')?.dataset.threadId ?? '';
}

function handleExternalLinkClick(event: MouseEvent): void {
  if (event.defaultPrevented) return;
  if (event.button !== 0 && event.button !== 1) return;

  // The inline Allow port action beside a link that is not shared. It is a
  // real button rather than an anchor, so it is checked before the link
  // resolution below ever runs.
  if (event.button === 0 && event.target instanceof Element) {
    const allow = event.target.closest<HTMLElement>('[data-preview-allow]');
    if (allow) {
      event.preventDefault();
      const port = Number(allow.dataset.previewAllow ?? '');
      if (previewActions.current && Number.isSafeInteger(port)) {
        void previewActions.current.allow(allow.dataset.previewBackend ?? '', port);
      }
      return;
    }
  }

  const preview = previewLinkForEventTarget(event.target);
  if (preview) {
    // Every state swallows the click: the href names a listener on the
    // machine the agent is on, and following it here would load whatever
    // answers on that port of the machine the READER is on, or nothing.
    event.preventDefault();
    if (event.button !== 0) return;
    if ((preview.dataset.previewState ?? '') !== 'open') return;
    const port = Number(preview.dataset.previewPort ?? '');
    const threadId = preview.dataset.previewThread ?? '';
    if (!previewActions.current || !threadId || !Number.isSafeInteger(port)) return;
    void previewActions.current.open(threadId, port, preview.dataset.previewPath ?? '/');
    return;
  }

  const safeURL = externalURLForEventTarget(event.target);
  if (!safeURL) return;

  event.preventDefault();

  // A click can precede the dev-server list or a scope grant. Never let a
  // foreign localhost address fall through to a service on this device.
  const source = threadIdForTarget(event.target);
  const server = parsePreviewTarget(safeURL);
  if (source && server && previewActions.current?.routed(source)) {
    if (event.button === 0) void previewActions.current.open(source, server.port, server.path);
    return;
  }

  // A desktop can present a carried thread in its own private viewer.
  // Other clients and compact layouts use the plain link behaviour.
  // Middle-click is deliberately not in this branch: it means "somewhere
  // other than here" in every browser, and the system browser is that
  // somewhere.
  // A companion page is a browser page, so only a web URL goes there; a
  // handler scheme (mailto:, vscode://) falls through to the OS opener.
  if (event.button === 0 && isModClick(event) && safeExternalURL(safeURL) !== null) {
    const threadId = threadIdForTarget(event.target);
    if (threadId && canPresentNativeBrowser(threadId)) {
      // A new tab carrying the address, which opens the pane even when the
      // thread had no tab and navigates no other tab; a refusal reaches the
      // pane's banner or a toast.
      void openBrowserTab(threadId, { address: safeURL });
      return;
    }
  }

  void handleExternalURL(safeURL);
}

function isLoopbackHostname(hostname: string): boolean {
  const host = hostname.toLowerCase();
  if (host === 'localhost' || host === '::1' || host === '[::1]') return true;
  // A full dotted-quad match, not a `127.` prefix — `127.example.com`
  // is a resolvable public name, not a loopback address. Shorthand
  // forms (`127.1`) never reach here: WHATWG URL parsing normalizes
  // IPv4 hosts to the dotted quad before `.hostname` is read.
  return /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host);
}

function currentHostname(): string {
  if (typeof window === 'undefined') return '';
  return window.location.hostname;
}
