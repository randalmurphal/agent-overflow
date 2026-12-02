// Pure utility: extract file-path references from a free-text string.
//
// The canonical path-link pipeline runs in Go:
// `internal/pathlinks.ExtractAndValidate` produces a workspace-validated
// `PathRef[]` allowlist on every surface that renders agent prose
// (assistant_text, proposed plans, ask-user-question rows, advisor
// rows). The allowlist rides on `item.meta` under the `pathRefs` key (see
// `internal/pathlinks.MetaKey`); the frontend reads it via
// `getPathRefsFromMeta` and hands it to `pathLinkExtension.ts`, which
// builds a marked inline extension that emits link tokens during the
// initial parse. PROSE can only become a path anchor through that
// allowlist — agent prose can never linkify itself. Explicit
// markdown-link HREFS (`[label](/abs/file.md)`) are the deliberate
// exception: `pathLinkExtension.ts#parsePathShapedHref` rewrites them
// without render-time validation (workspace required; the backend
// stats at click time).
//
// `findPathRanges` below is the local matcher; it has exactly one
// consumer left: `toolCardPreview.ts` uses it for trusted-source
// leading-path detection in tool card headers (the path comes from the
// provider's tool-call args, not free-form agent prose, so no fs check
// is needed). Don't add new callers — anything rendering untrusted
// prose must use the Go-validated allowlist via `getPathRefsFromMeta`.
//
// The shapes we want to match are:
//   path/to/file.ext
//   path/to/file.ext:42
//   path/to/file.ext:42:7
//   ./relative.ts
//   ../parent.ts
//   /Users/me/abs.ts
//
// Things we deliberately do NOT match (these would otherwise produce
// noisy false positives in normal prose):
//   - URLs (`https://...`, `http://...`, `ftp://...`)
//   - Scoped npm packages (`@scope/pkg`)
//   - Email addresses (`user@example.com`)
//   - Bare module names without an extension (`marked`, `vitest`)
//
// The exclusions are anchored by the leading boundary in the regex:
// the path must start at the input boundary or after a "safe" character
// (whitespace, parenthesis, bracket, comma, etc.) — and never directly
// after `:`, `/`, `@`, or alphanumerics, which is enough to filter out
// the shapes above without paying the cost of full URL parsing.
//
// The output is a list of byte-offset ranges into the input string;
// callers can use them to walk the original text, replacing matched
// substrings with linkified anchors. We return everything sorted by
// `start` so consumers can stitch together "between-match" plain text
// in a single pass.

import type { PathRef } from '../types/models';
import { parseJsonObject } from './parseJsonObject';
import { compositeKey } from './compositeKey';

// Memo for `getPathRefsFromMeta`, keyed by the exact meta string.
// Identity stability is the point, not just parse cost: streaming rows
// are replaced on every reveal frame (`items[index] = {...}`), so their
// `$derived` pathRefs re-evaluate per frame while `item.meta` is the
// same string. Returning the SAME array for the same meta lets Svelte's
// derived equality stop propagation — otherwise a fresh array identity
// per frame rebuilds ChatMarkdown's marked extension, and a changed
// `streamdown.extensions` re-lexes every mounted markdown block per
// frame (Block.svelte's `tokens` derived). Bounded LRU; entries are
// small (a handful of validated paths per row).
const PATH_REFS_MEMO_CAP = 128;
interface PathRefsMemoEntry {
  readonly refs: PathRef[] | undefined;
  readonly contentKey: string | undefined;
}
const pathRefsMemo: Map<string, PathRefsMemoEntry> = new Map();

/**
 * THE empty allowlist. Every `getPathRefsFromMeta(...) ?? []` site and
 * every `pathRefs={[]}` prop must use this instead of a fresh literal:
 * `getPathRefsFromMeta` returns `undefined` for rows with no validated
 * paths (the majority), so a fresh `[]` per derivation would mint a new
 * array identity every reveal frame — a new marked extension, a new
 * `extensions` array, and a full re-lex of every mounted block (the
 * exact regression the memos above exist to prevent, on the MAJORITY
 * path). Regression: ChatMarkdown.settleRelex.test.ts.
 */
export const EMPTY_PATH_REFS: PathRef[] = [];

/**
 * Read the Go-validated `pathRefs` allowlist out of an item's meta
 * JSON. Returns `undefined` when the meta has no `pathRefs` key (the
 * common case for pre-pathlinks history rows, and for non-assistant
 * kinds that don't get enriched). Returns a defensively-filtered
 * `PathRef[]` otherwise — entries with missing `path` strings drop
 * silently so a malformed meta can't crash the linkifier.
 *
 * Memoized on the meta string: repeated calls with the same meta return
 * the same array identity (see `pathRefsMemo` above).
 */
export function getPathRefsFromMeta(meta: string | undefined | null): PathRef[] | undefined {
  if (meta === undefined || meta === null || meta === '') return undefined;
  const hit = pathRefsMemo.get(meta);
  if (hit !== undefined) {
    // Refresh recency (Map iteration order is insertion order).
    pathRefsMemo.delete(meta);
    pathRefsMemo.set(meta, hit);
    if (hit.contentKey !== undefined && hit.refs !== undefined) {
      return touchCanonicalPathRefs(hit.contentKey, hit.refs);
    }
    return hit.refs;
  }
  const parsed = parsePathRefsFromMeta(meta);
  const canonical = canonicalizePathRefs(parsed);
  if (pathRefsMemo.size >= PATH_REFS_MEMO_CAP) {
    const oldest = pathRefsMemo.keys().next().value;
    if (oldest !== undefined) pathRefsMemo.delete(oldest);
  }
  pathRefsMemo.set(meta, canonical);
  return canonical.refs;
}

/** Drop cached meta->pathRefs memos on idle/hide so multi-100KB item.meta
 *  strings are not pinned past their timeline window. */
export function clearPathRefsMemo(): void {
  pathRefsMemo.clear();
  pathRefsByContent.clear();
}

/**
 * The workspace a row's prose was written in. Triage records it on rows
 * whose prose holds a markdown image (`pathlinks.WorkspaceMetaKey`), and a
 * relative image path in that prose resolves against it, so the image is
 * the same file after the thread moves to another checkout. `undefined`
 * for rows with no record (no image, imported history, rows settled before
 * the record existed): those resolve against the thread's workspace.
 */
export function getAuthoredWorkspaceFromMeta(meta: string | undefined | null): string | undefined {
  const workspace = parseJsonObject(meta)?.authoredWorkspace;
  return typeof workspace === 'string' && workspace !== '' ? workspace : undefined;
}

// Content-canonical instances for the parsed arrays, keyed by the refs'
// serialized content. The meta-string memo above alone is not enough
// for identity stability: the settle patch merges the codeSpans blob
// into the SAME meta string the allowlist rides on, so a row's meta
// changes at settle while its pathRefs content is byte-identical — and
// a string-keyed miss returning a fresh array identity re-lexes every
// mounted markdown block mid-drain (ChatMarkdown extension rebuild;
// regression: ChatMarkdown.settleRelex.test.ts). Canonicalizing by
// content makes any meta that parses to the same allowlist resolve to
// ONE array instance, so Svelte's derived equality cuts the chain.
const pathRefsByContent: Map<string, PathRef[]> = new Map();

function touchCanonicalPathRefs(key: string, refs: PathRef[]): PathRef[] {
  const canonical = pathRefsByContent.get(key);
  if (canonical) {
    pathRefsByContent.delete(key);
    pathRefsByContent.set(key, canonical);
    return canonical;
  }
  if (pathRefsByContent.size >= PATH_REFS_MEMO_CAP) {
    const oldest = pathRefsByContent.keys().next().value;
    if (oldest !== undefined) pathRefsByContent.delete(oldest);
  }
  pathRefsByContent.set(key, refs);
  return refs;
}

function canonicalizePathRefs(refs: PathRef[] | undefined): PathRefsMemoEntry {
  if (!refs) return { refs: undefined, contentKey: undefined };
  // One flat parts list, three parts per ref: fixed arity is what makes a
  // single-separator join injective over a SEQUENCE of refs, so no record
  // terminator is needed on top of it. `compositeKey` also refuses a path
  // that carries the separator, which the hand-rolled join could only
  // assume.
  const parts: (string | number)[] = [];
  for (const ref of refs) {
    parts.push(ref.path, ref.line ?? '', ref.col ?? '');
  }
  const key = compositeKey(...parts);
  return { refs: touchCanonicalPathRefs(key, refs), contentKey: key };
}

function parsePathRefsFromMeta(meta: string): PathRef[] | undefined {
  const parsed = parseJsonObject(meta);
  if (!parsed) return undefined;
  const raw = parsed.pathRefs;
  if (!Array.isArray(raw)) return undefined;
  const out: PathRef[] = [];
  for (const entry of raw) {
    if (!entry || typeof entry !== 'object') continue;
    const e = entry as Record<string, unknown>;
    if (typeof e.path !== 'string' || e.path === '') continue;
    const ref: PathRef = { path: e.path };
    if (typeof e.line === 'number' && e.line > 0) ref.line = e.line;
    if (typeof e.col === 'number' && e.col > 0) ref.col = e.col;
    out.push(ref);
  }
  return out.length > 0 ? out : undefined;
}

/**
 * One linkified path range.
 */
export interface PathRange {
  /** Inclusive start offset into the input string. */
  start: number;
  /** Exclusive end offset into the input string. */
  end: number;
  /** The path token without the optional `:line:col` suffix. */
  path: string;
  /** 1-indexed line number, or undefined when no line was matched. */
  line?: number;
  /** 1-indexed column, or undefined when no column was matched. */
  col?: number;
}

// Path body: at least one path-segment. Allow letters, digits, `_`,
// `-`, `.`, `~`, `/`, `\\` — `:` is intentionally excluded from the
// body because it terminates the path (start of `:line:col` suffix).
//
// `(?:^|(?<=[\\s(\\[{,;'"\`<>=]))` anchors a leading boundary that's
// either the input start or one of the characters typical text
// surrounding a path. The negative lookbehind cases (`/`, `@`, `:`,
// alphanumeric) are absent from this set, which prevents matching the
// tail of `https://example.com/foo` (the `e` before `x` is alphanumeric)
// and `@scope/pkg` (the `@` is the immediately-preceding char). The
// rejection of `@`-prefixed tokens is intentional here: this regex is
// the local matcher used by `toolCardPreview.ts` against
// trusted-source tool-call args; without fs validation, an
// `@scope/pkg.something` shape can't be told apart from
// `@workspace/file.ts`. Untrusted prose goes through the Go-validated
// allowlist on `item.meta.pathRefs` instead — that path widens to
// `@workspace/...` shapes safely because each entry has already been
// validated by `internal/pathlinks.ExtractAndValidate` against the
// workspace fs.
// The `-endLine` alternative on the suffix is non-capturing — the
// caller (`toolCardPreview.ts`) only opens at the start line, so the
// range bound is consumed (keeping the matched substring aligned with
// the full token) without being exposed.
//
// Keep the supported suffix shapes in lockstep with
// `pathLinkExtension.ts` — both files must accept the same `:line` /
// `:line:col` / `:line-endLine` variants so a future regex tweak to
// one surface doesn't silently leave the other behind.
const PATH_PATTERN =
  /(?:^|(?<=[\s([{,;'"`<>=]))((?:\.{0,2}\/|\/)?[\w.\-~]+(?:\/[\w.\-~]+)+)(?::(\d+)(?:-\d+|:(\d+))?)?/g;

// At least one of these segment shapes must appear so we don't linkify
// trivial-looking strings. The patterns above already require >=1 `/`,
// but a path that starts with neither `./`, `../`, nor `/` AND only
// contains `[\w.-]` is treated as a relative path candidate (e.g.
// `src/lib/foo.ts`). We further require the final segment to contain
// at least one `.` so we keep noise like `path/to/dir` from getting
// linkified — the brief calls out file-path references, not arbitrary
// directory tokens.
//
// Bare import names like `marked` or `vitest` are filtered out by this
// final-segment-with-dot rule because they don't contain `/`.
function looksLikeFilePath(token: string): boolean {
  // Reject obvious non-paths up front.
  if (token.includes('//')) return false; // collapses `://` and `..//`
  // Final segment must include a `.` to look like a file. This is what
  // distinguishes `src/lib/foo.ts` from `src/lib`.
  const lastSlash = token.lastIndexOf('/');
  const finalSegment = lastSlash === -1 ? token : token.slice(lastSlash + 1);
  if (!finalSegment.includes('.')) return false;
  // Reject trailing-dot tokens like `something/else.` — common in
  // prose ("see something/else.") and never a real filename. This
  // mirrors the same rejection on the Go side
  // (`internal/pathlinks/pathlinks.go`).
  if (finalSegment.endsWith('.')) return false;
  // Reject pure version strings that get past the boundary check, e.g.
  // a stray `1.2.3` accidentally adjacent to a slash. These appear in
  // changelogs but aren't files.
  if (/^\d+(?:\.\d+){1,3}$/.test(finalSegment)) return false;
  return true;
}

/**
 * Return every path-range matched in `text`. Results are sorted by
 * `start` ascending and never overlap (the regex `g` flag advances past
 * each match).
 */
export function findPathRanges(text: string): PathRange[] {
  if (!text) return [];
  const out: PathRange[] = [];
  // Reset lastIndex on the shared regex — `g`-flagged patterns are
  // stateful across calls. A fresh start avoids leaking state from
  // a prior caller.
  PATH_PATTERN.lastIndex = 0;
  let match: RegExpExecArray | null;
  while ((match = PATH_PATTERN.exec(text)) !== null) {
    // Groups: 1 = path body, 2 = line, 3 = col. The leading boundary
    // is non-capturing (zero-width lookbehind).
    const [, pathToken, lineRaw, colRaw] = match;
    if (!looksLikeFilePath(pathToken)) continue;
    // `match.index` points to the first character of the path body.
    // `match[0]` is the path body plus optional `:line:col` suffix.
    const matchStart = match.index;
    const matchEnd = match.index + match[0].length;
    out.push({
      start: matchStart,
      end: matchEnd,
      path: pathToken,
      line: lineRaw ? Number(lineRaw) : undefined,
      col: colRaw ? Number(colRaw) : undefined,
    });
  }
  return out;
}
