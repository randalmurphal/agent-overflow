import { DENIED_LINK_SCHEMES as DENIED_SCHEMES } from '../../../generated/linkConstants';

/**
 * URL scheme policy for rendered links.
 *
 * Any absolute URL renders as a live anchor unless its scheme is on the
 * deny-list below. The list names schemes that execute or read something
 * on the reader's machine when followed, not schemes that are merely
 * unfamiliar: `mailto:`, `tel:`, `vscode://`, `obsidian://`, `slack://`
 * and every other handler the OS registers are the reader's to open.
 *
 * The list is `internal/externalurl/schemes.go`'s, generated, which the
 * RPC side refuses from and which says why each scheme is on it.
 */
export const DENIED_LINK_SCHEMES: ReadonlySet<string> = new Set(DENIED_SCHEMES);

/**
 * `file:` is neither denied nor openable as a link: a host that can open
 * files claims it during parsing (`utils/pathLinkExtension.ts`) and the
 * click lands on the editor gate. Unclaimed, it renders as a non-navigable
 * reference so the webview never hands a file URL to the OS opener, which
 * on Windows executes the target.
 */
export const FILE_SCHEME = 'file';

/**
 * Lower-cased scheme of an absolute URL string, or null when there is
 * none. A one-letter scheme (`C:\x`, `c:/x`) is a Windows drive path,
 * not a URL, and answers null.
 */
export function urlScheme(url: string): string | null {
  const match = /^([a-zA-Z][a-zA-Z0-9+.-]*):/.exec(url);
  if (!match || match[1].length === 1) return null;
  return match[1].toLowerCase();
}

/**
 * Whether a link with this href may render as a live anchor, scheme-wise.
 * Callers still parse the URL; this answers only the policy question.
 */
export function isOpenableScheme(scheme: string): boolean {
  return scheme !== FILE_SCHEME && !DENIED_LINK_SCHEMES.has(scheme);
}
