import { fenceLanguage, type Tokens } from '../../../markdown';
import { addToast } from '../../../stores/toast.svelte';
import { copyToClipboard, reportCopyFailure } from '../../../utils/clipboard';
import { reportFrontendDiagnostic } from '../../../utils/frontendErrorCapture';
import { maskSpriteRef } from '../../../utils/maskSprite';
import { spanSegments, type EncodedLine } from '../../../utils/syntaxSpans';
import { contentKey } from '../../../utils/fnv1a';
import { getCachedBlockSpansByContentKey } from './codeSpanCache';
import {
  CODE_WRAP_TOGGLE_EVENT,
  isCodeBlockUnwrappedByKey,
  setCodeBlockUnwrapped,
} from './codeWrapState';
import { CODE_RUN_CLASS, CODE_RUN_LABEL, isRunnableShellLang, runCodeBlock } from './codeRun';

type StreamdownContext = ReturnType<
  (typeof import('../../../markdown'))['useStreamdown']
>;

type CompletedCodeBlockRenderer = {
  render: (id: string) => string;
};

type CompletedRendererIdentity = {
  streamdown: StreamdownContext;
  lang: string;
  source: string;
};

// A completed code component may hold an authoritative local result which is
// deliberately absent from the cross-mount cache (a transient partial result
// or a failed highlight rendered plain). CompactBlocks owns the one DOM
// replacement, so the component publishes a synchronous renderer instead of
// replacing itself first. Entries live only as long as their mounted owner.
const completedCodeBlockRenderers = new Map<
  StreamdownContext,
  Map<string, Map<string, Map<object, CompletedCodeBlockRenderer>>>
>();
let completedRendererIdentities = new WeakMap<object, CompletedRendererIdentity>();

export function publishCompletedCodeBlockRenderer(
  owner: object,
  streamdown: StreamdownContext,
  lang: string,
  source: string,
  render: (id: string) => string,
): void {
  clearCompletedCodeBlockRenderer(owner);
  const byLang = completedCodeBlockRenderers.get(streamdown) ?? new Map();
  completedCodeBlockRenderers.set(streamdown, byLang);
  const bySource = byLang.get(lang) ?? new Map();
  byLang.set(lang, bySource);
  const byOwner = bySource.get(source) ?? new Map();
  bySource.set(source, byOwner);
  byOwner.set(owner, { render });
  completedRendererIdentities.set(owner, { streamdown, lang, source });
}

export function clearCompletedCodeBlockRenderer(owner: object): void {
  const identity = completedRendererIdentities.get(owner);
  if (!identity) return;
  completedRendererIdentities.delete(owner);
  const byLang = completedCodeBlockRenderers.get(identity.streamdown);
  const bySource = byLang?.get(identity.lang);
  const byOwner = bySource?.get(identity.source);
  byOwner?.delete(owner);
  if (byOwner?.size === 0) bySource?.delete(identity.source);
  if (bySource?.size === 0) byLang?.delete(identity.lang);
  if (byLang?.size === 0) completedCodeBlockRenderers.delete(identity.streamdown);
}

export function resetCompletedCodeBlockRenderersForTest(): void {
  completedCodeBlockRenderers.clear();
  completedRendererIdentities = new WeakMap();
}

/**
 * The registry key of a block's language: a numbered block (a file
 * excerpt, `Tokens.Code.firstLine`) renders a gutter an unnumbered one of
 * the same text has not, so the two never share a completed renderer.
 */
export function codeRendererLang(lang: string, firstLine: number | undefined): string {
  return firstLine ? `${lang}#${firstLine}` : lang;
}

/**
 * The line numbers of a numbered block, one per line from `firstLine`, as
 * the gutter beside its `pre` shows them: chrome, never copied or found.
 * Its lines never wrap, so each number stays beside its line.
 */
export function codeLineNumbers(firstLine: number, text: string): string {
  let count = 1;
  for (let at = text.indexOf('\n'); at !== -1; at = text.indexOf('\n', at + 1)) count++;
  const numbers: number[] = [];
  for (let line = 0; line < count; line++) numbers.push(firstLine + line);
  return numbers.join('\n');
}

/** Overlay toggle label: the action it performs from the current state. */
export function codeWrapLabel(unwrapped: boolean): string {
  return unwrapped ? 'Wrap lines' : 'Unwrap lines';
}

const COPY_BUTTON_CLASS = [
  'inline-flex shrink-0 items-center justify-center rounded-md text-text-secondary',
  'transition-colors cursor-pointer hover:text-text-primary',
  'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/50',
  'disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:bg-transparent',
  'disabled:hover:text-text-secondary h-7 w-7 compact:h-9 compact:w-9 bg-transparent hover:bg-surface-2/60',
].join(' ');

const CODE_OVERLAY_CLASS = [
  'ao-code-overlay absolute top-1 right-1 z-10 flex items-center gap-0.5',
  'opacity-0 transition-opacity duration-150 ease-out',
  'focus-within:opacity-100 compact:opacity-100',
].join(' ');

const HTML_ESCAPE_PROBE_RE = /[&<>"']/;
const HTML_ESCAPE_RE = /[&<>"']/g;
const HTML_ESCAPE_MAP: Record<string, string> = {
  '&': '&amp;',
  '<': '&lt;',
  '>': '&gt;',
  '"': '&quot;',
  "'": '&#39;',
};

function escapeHtml(value: unknown): string {
  const str = String(value ?? '');
  if (!HTML_ESCAPE_PROBE_RE.test(str)) return str;
  return str.replace(HTML_ESCAPE_RE, (ch) => HTML_ESCAPE_MAP[ch]);
}

function attribute(name: string, value: unknown): string {
  return ` ${name}="${escapeHtml(value)}"`;
}

function copyIconRef(): string {
  return maskSpriteRef(
    'static-code-copy',
    24,
    24,
    'fill="none" stroke="black" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"',
    '<rect width="14" height="14" x="8" y="8" rx="2" ry="2"/>' +
      '<path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>',
  );
}

function checkIconRef(): string {
  return maskSpriteRef(
    'static-code-check',
    24,
    24,
    'fill="none" stroke="black" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"',
    '<path d="M20 6 9 17l-5-5"/>',
  );
}

function wrapIconRef(): string {
  return maskSpriteRef(
    'static-code-wrap',
    24,
    24,
    'fill="none" stroke="black" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"',
    '<path d="m16 16-3 3 3 3"/>' +
      '<path d="M3 12h14.5a1 1 0 0 1 0 7H13"/>' +
      '<path d="M3 19h6"/>' +
      '<path d="M3 5h18"/>',
  );
}

function runIconRef(): string {
  return maskSpriteRef(
    'static-code-run',
    24,
    24,
    'fill="none" stroke="black" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"',
    '<path d="M5 5a2 2 0 0 1 3.008-1.728l11.997 6.998a2 2 0 0 1 .003 3.458l-12 7A2 2 0 0 1 5 19z"/>',
  );
}

let cachedRunButtonHtml: string | undefined;
function runButtonHtml(): string {
  if (cachedRunButtonHtml !== undefined) return cachedRunButtonHtml;
  const ref = runIconRef();
  return (cachedRunButtonHtml = '<button type="button"' +
    attribute('aria-label', CODE_RUN_LABEL) + attribute('title', CODE_RUN_LABEL) +
    attribute('class', `${CODE_RUN_CLASS} ${COPY_BUTTON_CLASS}`) +
    ' data-icon-button data-static-code-run>' +
    '<span aria-hidden="true"' +
      attribute('style', `width:13px;height:13px;-webkit-mask-image:${ref};mask-image:${ref}`) +
      ' class="lucide-icon lucide lucide-play inline-block shrink-0 opacity-80"></span>' +
    '</button>');
}

let cachedCopyIconHtml: string | undefined;
function copyIconHtml(): string {
  if (cachedCopyIconHtml !== undefined) return cachedCopyIconHtml;
  const ref = copyIconRef();
  return (cachedCopyIconHtml = '<span aria-hidden="true" data-static-code-copy-icon' +
    attribute('style', `width:13px;height:13px;-webkit-mask-image:${ref};mask-image:${ref}`) +
    ' class="lucide-icon lucide lucide-copy inline-block shrink-0 opacity-80"></span>');
}

let cachedWrapIconHtml: string | undefined;
function wrapIconHtml(): string {
  if (cachedWrapIconHtml !== undefined) return cachedWrapIconHtml;
  const ref = wrapIconRef();
  return (cachedWrapIconHtml = '<span aria-hidden="true"' +
    attribute('style', `width:13px;height:13px;-webkit-mask-image:${ref};mask-image:${ref}`) +
    ' class="lucide-icon lucide lucide-text-wrap inline-block shrink-0 opacity-80"></span>');
}

/**
 * Serializes the settled code host from the same materialized lines and span
 * view as the live component. The volatile host keeps Svelte's per-line tree
 * because its final line changes. A completed block changes at most once more
 * when its exact highlight result arrives, so retaining thousands of keyed
 * each-block reactions behind immutable lines only wastes renderer memory.
 */
export function renderStaticCodeBlockHtml(
  token: Tokens.Code,
  id: string,
  streamdown: StreamdownContext,
  lines: readonly string[],
  lineSpans: (index: number) => EncodedLine | null,
  unwrapped: boolean,
): string {
  const code: string[] = [];
  for (let lineIndex = 0; lineIndex < lines.length; lineIndex++) {
    if (lineIndex > 0) code.push('\n');
    for (const segment of spanSegments(lines[lineIndex], lineSpans(lineIndex))) {
      if (segment.className) {
        code.push(
          '<span' + attribute('class', segment.className) + '>' +
            escapeHtml(segment.text) +
          '</span>',
        );
      } else {
        code.push(escapeHtml(segment.text));
      }
    }
  }

  const wrapLabel = codeWrapLabel(unwrapped);
  const numbered = !!token.firstLine;
  return '<div class="streamdown-code-host relative" data-code-source=""' +
    attribute('data-code-lang', token.lang ?? '') +
    (unwrapped || numbered ? ' data-code-unwrapped=""' : '') +
    '><div' +
      attribute('data-streamdown-code', id) +
      attribute('class', streamdown.theme.code.base) +
    '><div style="height: fit-content; width: 100%;"' +
      attribute('class', numbered ? `${streamdown.theme.code.container} md-code-numbered` : streamdown.theme.code.container) +
    '>' +
    (numbered
      ? '<span class="md-code-line-numbers" aria-hidden="true" data-find-skip="">' + codeLineNumbers(token.firstLine!, token.text) + '</span>'
      : '') +
    '<pre' + attribute('class', streamdown.theme.code.pre) + '><code>' +
      code.join('') +
    '</code></pre></div></div>' +
    '<div' + attribute('class', CODE_OVERLAY_CLASS) + '>' +
      (isRunnableShellLang(fenceLanguage(token.lang)) ? runButtonHtml() : '') +
      (numbered
        ? ''
        : '<button type="button"' +
          attribute('aria-label', wrapLabel) + attribute('title', wrapLabel) +
          attribute('class', COPY_BUTTON_CLASS) +
          ' data-icon-button data-static-code-wrap>' +
          wrapIconHtml() +
          '</button>') +
      '<button type="button" aria-label="Copy code" title="Copy code"' +
        attribute('class', COPY_BUTTON_CLASS) +
        ' data-icon-button data-static-code-copy>' +
        copyIconHtml() +
      '</button>' +
    '</div></div>';
}

/**
 * Lets the completed-block owner bypass a code component when its exact
 * highlight result is already cached. A cache miss returns null so the real
 * host mounts, performs the request, and keeps Streamdown's async-settle gate
 * authoritative. The host publishes a per-record retry when its own result is
 * ready; an unrelated live code request must not hold every completed island.
 */
export function renderCachedStaticCodeBlockHtml(
  token: Tokens.Code,
  id: string,
  streamdown: StreamdownContext,
): string | null {
  const lang = fenceLanguage(token.lang);
  const completed = completedCodeBlockRenderers
    .get(streamdown)
    ?.get(codeRendererLang(lang, token.firstLine))
    ?.get(token.text)
    ?.values()
    .next().value;
  if (completed) {
    return completed.render(id);
  }
  const sourceKey = contentKey(token.text);
  const spans = lang ? getCachedBlockSpansByContentKey(lang, sourceKey) : null;
  if (lang && spans === null) return null;
  const lines = token.text.split('\n');
  return renderStaticCodeBlockHtml(
    token,
    id,
    streamdown,
    lines,
    (index) => spans?.[index] ?? null,
    isCodeBlockUnwrappedByKey(lang, sourceKey),
  );
}

let delegateInstalled = false;
const copyResetTimers = new WeakMap<HTMLButtonElement, ReturnType<typeof setTimeout>>();

function reportStaticCodeCopyFailure(error: unknown): void {
  reportCopyFailure('[static-code-copy] handler failed', error);
  addToast('error', 'Failed to copy');
}

function codeButtonFor(target: EventTarget | null, selector: string): HTMLButtonElement | null {
  const element = target instanceof Element
    ? target
    : target instanceof Node
      ? target.parentElement
      : null;
  return element?.closest<HTMLButtonElement>(selector) ?? null;
}

function setCopiedState(button: HTMLButtonElement, copied: boolean): void {
  const icon = button.querySelector<HTMLElement>('[data-static-code-copy-icon]');
  if (!icon) {
    throw new Error('static code copy button lost its icon');
  }
  const label = copied ? 'Copied' : 'Copy code';
  button.setAttribute('aria-label', label);
  button.title = label;
  const ref = copied ? checkIconRef() : copyIconRef();
  icon.style.setProperty('-webkit-mask-image', ref);
  icon.style.setProperty('mask-image', ref);
  icon.classList.toggle('lucide-copy', !copied);
  icon.classList.toggle('lucide-check', copied);
}

async function handleStaticCodeCopy(event: MouseEvent): Promise<void> {
  const button = codeButtonFor(event.target, 'button[data-static-code-copy]');
  if (!button) return;
  const host = button.closest<HTMLElement>('.streamdown-code-host');
  const code = host?.querySelector('pre > code');
  if (!host || !code) {
    reportCopyFailure('[static-code-copy] handler failed', new Error('code host is incomplete'));
    addToast('error', 'Failed to copy');
    return;
  }

  const text = code.textContent ?? '';
  // Match CopyButton: an empty code block has nothing to copy and does not
  // enter the transient "Copied" state.
  if (!text) return;

  const ok = await copyToClipboard(text, event);
  if (!ok) {
    addToast('error', 'Failed to copy');
    return;
  }
  setCopiedState(button, true);
  const previousTimer = copyResetTimers.get(button);
  if (previousTimer) clearTimeout(previousTimer);
  const timer = setTimeout(() => {
    copyResetTimers.delete(button);
    if (!button.isConnected) return;
    try {
      setCopiedState(button, false);
    } catch (error) {
      reportStaticCodeCopyFailure(error);
    }
  }, 2000);
  copyResetTimers.set(button, timer);
}

/**
 * Flips one settled block between wrapped and unwrapped. The DOM attribute
 * drives the cascade for this mount; the keyed record survives retirement
 * and virtualizer remounts (see codeWrapState.ts). The code element's
 * textContent equals the fence source by the copy contract, so it is the
 * source for the key.
 */
function handleStaticCodeWrap(event: MouseEvent): void {
  const button = codeButtonFor(event.target, 'button[data-static-code-wrap]');
  if (!button) return;
  const host = button.closest<HTMLElement>('.streamdown-code-host');
  const code = host?.querySelector('pre > code');
  if (!host || !code) {
    // Console line paired with the report: a non-loopback session cannot
    // persist diagnostics, so the console is then the only evidence.
    console.warn('[static-code-wrap] handler failed: code host is incomplete');
    reportFrontendDiagnostic('[static-code-wrap] handler failed', 'code host is incomplete');
    addToast('error', 'Failed to change line wrapping');
    return;
  }
  const next = !host.hasAttribute('data-code-unwrapped');
  host.toggleAttribute('data-code-unwrapped', next);
  host.dispatchEvent(new CustomEvent(CODE_WRAP_TOGGLE_EVENT, { bubbles: true }));
  const label = codeWrapLabel(next);
  button.setAttribute('aria-label', label);
  button.title = label;
  setCodeBlockUnwrapped(
    fenceLanguage(host.dataset.codeLang),
    code.textContent ?? '',
    next,
  );
}

/**
 * Runs one settled shell block. The code element's textContent equals the
 * fence source by the copy contract, so it is the command.
 */
function handleStaticCodeRun(event: MouseEvent): void {
  const button = codeButtonFor(event.target, 'button[data-static-code-run]');
  if (!button) return;
  const code = button.closest<HTMLElement>('.streamdown-code-host')?.querySelector('pre > code');
  if (!code) {
    console.warn('[static-code-run] handler failed: code host is incomplete');
    reportFrontendDiagnostic('[static-code-run] handler failed', 'code host is incomplete');
    addToast('error', 'Failed to run the command');
    return;
  }
  void runCodeBlock(button, code.textContent ?? '');
}

/** One document listener replaces one Svelte button set per settled fence. */
export function ensureStaticCodeDelegate(): void {
  if (delegateInstalled) return;
  document.addEventListener('click', (event) => {
    handleStaticCodeRun(event);
    handleStaticCodeWrap(event);
    void handleStaticCodeCopy(event).catch(reportStaticCodeCopyFailure);
  });
  delegateInstalled = true;
}
