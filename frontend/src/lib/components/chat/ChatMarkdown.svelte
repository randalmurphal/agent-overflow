<script lang="ts" module>
  import { CHAT_IMAGE_PREFIXES, CHAT_LINK_PREFIXES } from './markdown/chatLinkPrefixes';

  const ALLOWED_LINK_PREFIXES: string[] = [...CHAT_LINK_PREFIXES];
  const ALLOWED_IMAGE_PREFIXES: string[] = [...CHAT_IMAGE_PREFIXES];
</script>

<script lang="ts">
  import { threadMachine } from '../../stores/attachedBackends.svelte';
  // Streaming-aware markdown renderer.
  //
  // Powered by `lib/markdown/`, which mounts a Svelte component tree
  // directly off marked tokens — every paragraph, code block, math block,
  // diagram, etc. is its own keyed Svelte child. The DOM is reactive but
  // node identity is preserved across content updates, so:
  //   - text selection survives streaming chunks
  //   - highlighted code blocks don't flash back to plain text
  //     between updates
  //   - mermaid SVGs render once and stay mounted
  //   - katex output isn't re-typeset on every chunk
  //
  // Replaces the legacy `marked → DOMPurify → {@html}` wholesale-replace
  // pipeline plus our hand-rolled `enhanceMarkdown` post-processor for
  // highlight / mermaid / katex / copy buttons. The library handles all
  // four natively as opt-in components.
  //
  // **Path linkification** is now part of the initial markdown parse:
  // `pathLinkExtension.ts` builds a marked inline extension that turns
  // each server-validated path in `pathRefs` into a real markdown `link`
  // token. By the time the DOM exists, the anchor is already settled —
  // no post-render walker, no visible "shift" when streaming ends. A
  // document-level click delegate (installed by markdownEnhance.ts)
  // intercepts clicks on `agent-overflow:open?path=…` hrefs and forwards
  // to the `OpenInEditor` binding.
  //
  // **Forge attachments** arrive by CONTEXT, not by prop: the PR a body
  // belongs to is the review pane's fact, and five call sites under it
  // would otherwise thread the same value through two intermediate
  // components. With the context set, image and link tokens pointing at
  // forge-hosted media are claimed by `forgeAttachmentExtension.ts` and
  // rendered by `markdown/ForgeAttachmentHost.svelte`. Media a forge
  // wrote inside an HTML wrapper is one html block with no token to
  // claim, so the sanitizer marks it instead and
  // `markdown/EmbeddedHtmlHost.svelte` hydrates the marks. Without the
  // context (agent chat, settings previews) nothing changes.
  //
  // **Markdown-aware copy** still runs through the document-level copy
  // delegate, reading `.markdown-body` and serializing the selected
  // range back to markdown. Outer wrapper still carries that class.
  // The clipboard also gets a `text/html` flavor built from that same
  // markdown (`utils/markdownClipboard.ts`), so a paste into a rich
  // target keeps the structure this component renders.

  import { getContext, untrack } from 'svelte';
  import {
    Streamdown,
    StreamingRows,
    alignmentAtEnd,
    CommittedDocument,
    type CommittedBlocks,
    sanitizeEmbeddedHtmlToken,
    type Alignment,
    type DocumentContext,
    type DocumentForge,
    type DocumentReading,
    type MarkdownSource,
    markdownAppend,
    markdownText,
    type Tokens,
  } from '../../markdown';
  import { chatMarkdownExtensions, chatMarkdownForgeOptions, chatMarkdownTrackerOptions } from './markdown/chatMarkdownOptions';
  import {
    CHAT_MARKDOWN_PRESENCE_CONTEXT,
    CHAT_MARKDOWN_SETTLED_CONTEXT,
  } from './markdownSettledContext';
  import { chatMarkdownTheme } from './markdown/streamdownTheme';
  import { resolveMermaidThemeConfig } from './markdown/mermaidTokens';
  import { getResolvedTheme } from '../../stores/themeMode.svelte';
  import {
    STREAMDOWN_STATIC_RENDERERS,
    STREAMDOWN_STATIC_WORK_SCHEDULER,
    streamdownComponentsFor,
  } from './markdown/streamdownConfig';
  import { MarkdownFenceUnwrapper } from './markdown/unwrapMarkdownFence';
  import ClaimableCodeHost from './markdown/ClaimableCodeHost.svelte';
  import { provideCodeClaim, type CodeClaim } from './markdown/codeClaim';
  import {
    ensureForgeAttachmentClickDelegate,
    ensureMarkdownCopyDelegate,
    ensurePathLinkClickDelegate,
  } from '../../stores/markdownEnhance';
  import { buildPathLinkExtension, type PathLinkMode } from '../../utils/pathLinkExtension';
  import { buildPreviewLinkExtension } from '../../utils/previewLinkExtension';
  import {
    FORGE_ATTACHMENT_SOURCE_CONTEXT,
    type ForgeAttachmentSourceReader,
  } from './markdown/forgeAttachmentContext';
  import {
    previewLinkTargetFor,
    previewRewriteKey,
  } from '../../stores/devServers.svelte';
  import { EMPTY_PATH_REFS } from '../../utils/pathLinkify';
  import StreamdownImageHost from './markdown/StreamdownImageHost.svelte';
  import EmbeddedHtmlHost from './markdown/EmbeddedHtmlHost.svelte';
  import {
    captureStreamingAssistantSelection,
    captureStreamingFrame,
  } from './markdown/streamingAssistantSelection';
  import { ensureStaticCodeDelegate } from './markdown/staticCodeBlock';
  import { ensureFragmentLinkDelegate } from './markdown/fragmentLinks';
  import { registerFootnoteSource } from './markdown/footnoteDefinitions';
  import type { PathRef } from '../../types/models';
  import { StreamingBoundarySplitter } from '../../markdown/boundary';
  import { getSettings } from '../../stores/settings.svelte';
  import { scopeGrant } from '../../transport/scopes';
  import { canPreviewFiles } from '../../stores/filePreviews';
  import { isHarnessSession } from '../../transport/harnessMode';
  import { setLiveCodeRowContext, type LiveCodeRowRef } from './markdown/liveCodeRowContext';

  let {
    source,
    streaming = false,
    workspacePath = '',
    imageWorkspacePath,
    pathRefs,
    threadId = '',
    liveCodeRow,
    embeddedHtml = false,
    trackerMedia = false,
    codeClaim = null,
    class: className = '',
  }: {
    /** A complete replacement or a producer-verified append carrying its new text. */
    source: MarkdownSource;
    streaming?: boolean;
    /** Absolute base directory the path-link pipeline resolves against.
     *  Pass `pane.thread.workspacePath` from per-thread surfaces. It
     *  gates BOTH halves of the extension: relative prose paths resolve
     *  against it at click time, and markdown-link href rewriting
     *  (`[x](/abs/file.md)` → file link) requires it for every
     *  shape — a surface with no workspace (PR bodies and review comments)
     *  gets no href rewriting at all, so third-party
     *  root-relative links can never become file links there. */
    workspacePath?: string;
    /** The workspace this prose was written in, when its row recorded one
     *  (`getAuthoredWorkspaceFromMeta(item.meta)`): relative image paths
     *  resolve against it instead of `workspacePath`, so an image stays
     *  the same file after the thread moves to another checkout. */
    imageWorkspacePath?: string;
    /** Server-validated allowlist of file paths to linkify in prose.
     *  Only paths in this list get the prose `agent-overflow:` link
     *  treatment — this component never invents prose links. Choosing
     *  a value on a new surface: `undefined` disables prose
     *  linkification, while a present `workspacePath` still enables
     *  explicit local-link and local-image href rewriting. `[]` has the
     *  same behavior; use EMPTY_PATH_REFS rather than a fresh literal. */
    pathRefs?: PathRef[];
    /** The thread this prose belongs to, when it belongs to one. Enables the
     *  `localhost:<port>` link rewrite: which machine those ports are on, and
     *  whether this page can reach them, is a property of the THREAD, not of
     *  the surface. Surfaces with no thread (settings previews, PR bodies)
     *  leave every link exactly as written. */
    threadId?: string;
    /** The streaming assistant row this prose is, when it is one: its code
     *  blocks paint from the spans the backend pushes for the row's fences
     *  (liveCodeSpans.svelte.ts). */
    liveCodeRow?: LiveCodeRowRef;
    /** Render forge-authored embedded HTML. OFF for agent chat output by
     *  design: only forge-content surfaces (PR/MR descriptions, review
     *  comments) pass true. `<details>/<summary>` and the safe inline
     *  pairs become native tokens, and remaining HTML renders through the
     *  allowlist sanitizer, which keeps what the forge keeps. See
     *  `markdown/parser/extensions/embeddedHtml.ts`. */
    embeddedHtml?: boolean;
    /** Ticket text: a tracker's `media:` images and attachments show as
     *  chips naming the file (utils/trackerMedia.ts). Such a surface reads
     *  no forge source. */
    trackerMedia?: boolean;
    /** Fenced blocks the host renders itself, in place (codeClaim.ts). */
    codeClaim?: CodeClaim | null;
    class?: string;
  } = $props();

  setLiveCodeRowContext(() => liveCodeRow);
  provideCodeClaim(() => codeClaim);
  // With a claim, code islands ask it first and a claimed block never
  // retires to static HTML.
  function streamdownComponents(parseIncomplete: boolean) {
    const base = streamdownComponentsFor(parseIncomplete);
    return codeClaim ? { ...base, code: ClaimableCodeHost } : base;
  }
  const staticRenderers = $derived.by(() => {
    const claim = codeClaim;
    if (!claim) return STREAMDOWN_STATIC_RENDERERS;
    return {
      code: (...args: Parameters<typeof STREAMDOWN_STATIC_RENDERERS.code>) => (claim.claims(args[0]) ? null : STREAMDOWN_STATIC_RENDERERS.code(...args)),
    };
  });
  const canReadFiles = $derived(scopeGrant('files:read', threadMachine(threadId, null)) === 'granted');
  const filePreview = $derived(canPreviewFiles(threadMachine(threadId, null)));
  const diagnostics = isHarnessSession();

  // Aggregation hook for the chat warm-gate "is the visible
  // async-typesetting context settled?" signal. MessageTimeline
  // setContext()s a one-shot mark function on every armWarmup() so
  // every ChatMarkdown rendered inside the timeline tree contributes
  // to the same aggregation boolean. Non-timeline ChatMarkdowns
  // (settings preview, design canvas, etc.) get `undefined` here and
  // simply skip the signal.
  const markSettled = getContext<(() => void) | undefined>(
    CHAT_MARKDOWN_SETTLED_CONTEXT,
  );
  const handleSettled = (): void => {
    markSettled?.();
  };

  // Live presence registration for the warm gate: while at least one
  // ChatMarkdown is mounted in the timeline, async typesetting may still
  // be coming and the settled signal must be earned via `onsettled`;
  // with none mounted the timeline reports settled-by-absence. The
  // $effect cleanup unregisters on unmount.
  const registerPresence = getContext<(() => () => void) | undefined>(
    CHAT_MARKDOWN_PRESENCE_CONTEXT,
  );
  $effect(() => registerPresence?.());

  // Install document-level delegates once per page lifetime. Subsequent
  // ChatMarkdown mounts are no-ops; subsequent calls from other surfaces
  // share the same listeners.
  $effect(() => {
    ensureMarkdownCopyDelegate();
    ensurePathLinkClickDelegate();
    ensureForgeAttachmentClickDelegate();
    ensureStaticCodeDelegate();
    ensureFragmentLinkDelegate();
  });

  // Marked inline extension derived from the validated allowlist. The
  // extension is rebuilt when `pathRefs` / `workspacePath` change. A
  // missing allowlist disables prose linkification only; explicit local
  // hrefs and image srcs still normalize whenever the surface has a
  // workspace. The shared empty array keeps that fallback identity stable
  // across streaming frames. Link affordances follow what this page can
  // do on the thread's machine; images load in every mode because the
  // bytes come over the transport (see buildPathLinkExtension).
  // buildPathLinkExtension returns undefined when every half is inert.
  const pathLinkMode = $derived<PathLinkMode>(
    canReadFiles ? 'files' : filePreview ? 'html' : 'off',
  );
  // A string, so a row whose recorded workspace equals the thread's does
  // not rebuild the extension when the record arrives at settle.
  const imageWorkspace = $derived(imageWorkspacePath || workspacePath);
  const pathLinkExtension = $derived(
    buildPathLinkExtension(pathRefs ?? EMPTY_PATH_REFS, workspacePath, pathLinkMode, imageWorkspace),
  );

  // `localhost:<port>` rewriting, for prose about a machine that is not the
  // one reading it. Two derivations rather than one, because the store's
  // answer is refreshed on every discovery tick and only a FEW of those
  // ticks change what a link renders as: the key is a short string that
  // stands still across the rest, and the untracked build below runs only
  // when it moves. Rebuilding the extension per tick would re-lex every
  // block of every message in the timeline.
  const previewKey = $derived(previewRewriteKey(threadId));
  const previewLinkExtension = $derived.by(() => {
    const key = previewKey;
    if (key === '') return undefined;
    return untrack(() => buildPreviewLinkExtension(previewLinkTargetFor(threadId)));
  });

  // Forge attachments, for a surface that renders one PR's content
  // (`ReviewPane` setContexts the source for its whole subtree). Every field
  // is read out as a SCALAR before the extension is built: the review store
  // hands back a fresh object whenever the PR detail is replaced, and an
  // object dependency would re-lex every block of every rendered body on
  // each PR update frame. Primitives compare equal, so the build below runs
  // only when the PR, its computer, its web URL or the HTML mode changes.
  const readForgeSource = getContext<ForgeAttachmentSourceReader | undefined>(
    FORGE_ATTACHMENT_SOURCE_CONTEXT,
  );
  const forgeSource = $derived(readForgeSource?.() ?? null);
  const forgeForge = $derived(forgeSource?.pr.forge ?? '');
  const forgeHost = $derived(forgeSource?.pr.host ?? '');
  const forgeNamespace = $derived(forgeSource?.pr.namespace ?? '');
  const forgeRepo = $derived(forgeSource?.pr.repo ?? '');
  const forgeNumber = $derived(forgeSource?.pr.number ?? 0);
  const forgeBackend = $derived(forgeSource?.backend ?? '');
  const forgeWebBase = $derived(forgeSource?.webBase ?? '');
  // What the forge answered about the names this body mentions, as of now:
  // a new reader per change of the PR's facts, which re-derives only the
  // document context below, never the extensions. A block whose lex read
  // none of the changed facts keeps its DOM (`sameScopeReads`).
  const forgeFacts = $derived(forgeForge === 'github' || forgeForge === 'gitlab' ? (forgeSource?.facts ?? null) : null);
  // The forge attachment extensions, and the same claim for media the
  // parser never sees as a token: a forge wrapper (`<p align="center"><img
  // …>`, `<a href><img>`, a screenshot table, a `<details>` body) is ONE
  // html block, so the sanitizer runs the same destination hooks per
  // `<img>`/`<video>`/`<source>` and `EmbeddedHtmlHost` mounts a real
  // attachment host over each claim. Built by chatMarkdownOptions.ts, which
  // find's projection (markdownFindText.ts) builds its parse from too. The
  // derivation keys on the scalars above, so the extension and function
  // identities are stable across renders for one PR: a fresh closure per
  // render would invalidate the renderer's per-block caches on every frame.
  // Ticket text (`trackerMedia`) takes the tracker's claim in their place.
  const forgeOptions = $derived.by(() =>
    trackerMedia
      ? chatMarkdownTrackerOptions(embeddedHtml)
      : chatMarkdownForgeOptions(
          forgeForge === 'github' || forgeForge === 'gitlab'
            ? {
                pr: { forge: forgeForge, host: forgeHost, namespace: forgeNamespace, repo: forgeRepo, number: forgeNumber },
                backend: forgeBackend,
                webBase: forgeWebBase,
              }
            : null,
          embeddedHtml,
        ),
  );
  const renderEmbeddedHtml = $derived.by(() => {
    const options = forgeOptions.html;
    // `reading` is the token's block's, so its text reads the PR's facts.
    return (token: Tokens.HTML | Tokens.Tag, reading?: DocumentReading | null) => sanitizeEmbeddedHtmlToken(token, options, reading);
  });

  const extensions = $derived.by(() => {
    const list = chatMarkdownExtensions({
      forge: forgeOptions,
      preview: previewLinkExtension,
      pathLink: pathLinkExtension,
    });
    return list.length > 0 ? list : undefined;
  });

  // The path-link prefix carries a per-page-load nonce so only links
  // emitted by our marked extension pass Streamdown's `transformUrl`
  // gate. The default `*` sentinel only scopes http/https URLs (see
  // streamdown's url.js); custom schemes need an exact prefix match
  // on the canonical href. Agent prose like
  // `[click](agent-overflow:open?path=/etc/passwd)` cannot satisfy
  // the nonce-prefixed form and is rejected before any anchor is
  // rendered.
  const allowedLinkPrefixes = ALLOWED_LINK_PREFIXES;
  const allowedImagePrefixes = ALLOWED_IMAGE_PREFIXES;

  // Diagram palette. Without a `mermaidConfig` the renderer falls back
  // to mermaid's built-in `'dark'`/`'default'` themes, which
  // are the only colors in the app that come from nowhere near the token
  // layer. `markdown/mermaidTokens.ts` resolves our tokens to concrete
  // sRGB and pins `theme: 'base'` so mermaid derives everything from
  // them. Streamdown's context exposes this to `Mermaid.svelte`; ChatMarkdown owns it because the CONTEXT is
  // created here — `StreamdownMermaidHost` is a child of it and has no
  // door back up.
  //
  // Deliberately a `$derived`, not an `$effect`: evaluation is pulled by
  // the first read, which is mermaid's own render (after its async
  // `import('mermaid')` resolves). The document class it reads against is
  // stamped by App.svelte's `$effect.pre`, a root render effect that runs
  // ahead of every descendant user effect in the flush.
  //
  // This invalidates on EVERY settings write (`getResolvedTheme` and the
  // font read inside the resolver both go through the wholesale-replaced
  // settings object). That is fine and load-bearing: the resolver's memo
  // returns the SAME object for an unchanged palette identity, which is
  // what stops `Mermaid.svelte`'s `{@attach}` from
  // re-rendering every visible diagram on an unrelated save.
  const mermaidConfig = $derived(resolveMermaidThemeConfig(getResolvedTheme()));

  const markdownFenceUnwrapper = new MarkdownFenceUnwrapper();
  const processed = $derived(markdownFenceUnwrapper.render(source, streaming));

  // Streaming-only block-boundary memoization. Lazily allocated only while
  // streaming so settled messages retain zero splitter / alignment-cache graphs.
  let boundarySplitter: StreamingBoundarySplitter | null = null;

  const splitDerived = $derived.by(() => {
    if (!streaming) {
      boundarySplitter = null;
      return { prefix: markdownText(processed), tail: '' };
    }
    boundarySplitter ??= new StreamingBoundarySplitter();
    return boundarySplitter.split(processed);
  });
  // Keep tail updates out of the prefix parser and committed Streamdown.
  const committedPrefix = $derived(markdownText(splitDerived.prefix));
  const volatileTail = $derived(splitDerived.tail);

  // The prefix and its final settled text share one block parse. Alignment
  // and definitions continue into the volatile tail, which lexes separately.
  const committed = new CommittedDocument();
  // The optional proof saves a prefix comparison when text changes.
  // Expiring it on the next tail update cannot change the parsed blocks.
  const committedBlocks = $derived(
    committed.parse(committedPrefix, extensions, untrack(() => markdownAppend(splitDerived.prefix))),
  );
  const tailAlignStart = $derived(alignmentAtEnd(committedBlocks.cache));
  const documentForge = $derived<DocumentForge>(forgeForge === 'github' || forgeForge === 'gitlab' ? forgeForge : null);
  const documentContext = $derived(committed.context(committedBlocks, streaming, documentForge, forgeFacts));

  // The message root survives both a leaf replacement and a block commit.
  // Mounting the root itself must not trigger a selection capture.
  let markdownRoot: HTMLElement | undefined;
  function holdMarkdownRoot(node: HTMLElement): () => void {
    markdownRoot = node;
    return () => {
      markdownRoot = undefined;
    };
  }
  let renderedPrefix = '';
  let pending: { restoreFrame: (() => void) | null } | undefined;
  function preserveInteraction(change: 'tail' | 'frame' = 'frame') {
    const root = markdownRoot;
    if (!root) return;
    // A frame change can follow a text change in the same flush. Keep
    // the first selection, before any part of the old row disappeared.
    if (pending) {
      if (change === 'frame') pending.restoreFrame ??= captureStreamingFrame(root);
      return;
    }
    const restoreSelection = captureStreamingAssistantSelection(root, change);
    const restoreFrame = change === 'frame' ? captureStreamingFrame(root) : null;
    if (!restoreSelection && !restoreFrame) return;
    const snapshot = { restoreFrame };
    pending = snapshot;
    // Wait for both the row flush and the effects that place its children.
    queueMicrotask(() => queueMicrotask(() => {
      pending = undefined;
      if (root.isConnected && root === markdownRoot) {
        snapshot.restoreFrame?.();
        restoreSelection?.();
      }
    }));
  }
  $effect.pre(() => {
    // Even a change confined to the tail can replace the last text node.
    const prefix = markdownText(splitDerived.prefix);
    const changed = prefix !== renderedPrefix;
    renderedPrefix = prefix;
    if (changed || streaming) preserveInteraction(changed ? 'frame' : 'tail');
  });

  // Publish the source this surface renders, so a footnote chip's popup can
  // resolve `[^1]` to its `[^1]: body` definition. The body renders nowhere
  // (the parser drops the definition block) and the ref token's own
  // back-reference is empty across block boundaries, so the SOURCE is the
  // only answer — see `markdown/footnoteDefinitions.ts`. An attachment
  // rather than an `$effect`, because the registration is per NODE and must
  // not make the root element a reactive dependency of anything: the
  // selection-preserving `$effect.pre` above reads `markdownRoot` and
  // re-running it on bind would be a live hazard. The reader closes over
  // `processed` lazily, so a streaming delta re-registers nothing.
  const publishFootnoteSource = (node: HTMLElement) =>
    registerFootnoteSource(node, () => markdownText(processed));

  // With streaming disabled only committed blocks appear. Low-power mode
  // still renders the live block, just without the animated reveal.
  // Keep its container mounted across empty separators. Replacing this
  // sibling makes WebKit lay out even a large preceding table again.
  const liveTail = $derived(streaming && getSettings().streamingEnabled);
  const hasVisibleTail = $derived(liveTail && markdownText(volatileTail).length > 0);
  const streamingRows = $derived(liveTail ? new StreamingRows(preserveInteraction) : undefined);
  // A forge lists its footnotes after the body.
  const footnoteSection = $derived(documentContext?.footnoteSection ?? null);
</script>

<!--
  Both Streamdown instances share identical theme / extensions / safety
  config; only `content` and `parseIncompleteMarkdown` differ between
  the committed prefix (parsed once, completed) and the volatile tail
  (re-parses with incomplete-markdown auto-close while streaming).
  The snippet keeps the props in one place so a future tweak (theme,
  link allowlist, host component) can't silently miss one half.

  The volatile tail uses deferred hosts for math and mermaid: KaTeX and
  mermaid render only on the committed prefix, so a half-typed matrix /
  diagram in the tail never enters typesetting mid-chunk. Without this,
  per-chunk KaTeX re-renders produced contentRO height deltas the
  stick-to-bottom spring chased across the viewport. Code and prose
  still stream live (code blocks keep their throttled backend-span
  path, prose keeps incremental markdown).

  `wrapperClass` (`md-committed` / `md-volatile`) marks each Streamdown's
  root div. The committed instance also stamps its already-rendered last outer
  block type there, so app.css can pair it with the volatile root's direct
  first `<p>` and re-establish a paragraph→paragraph gap without a
  descendant-sensitive `:has()` selector.
  The two instances are separate
  containers, so the adjacent-sibling `p + p` spacing rule can't match
  across them and a p→p gap (paragraphs are `margin: 0`) would otherwise
  collapse until the next block commits. Non-paragraph seams need no rule —
  their blocks' intrinsic margins collapse across the (plain) container
  boundary to the correct gap on their own. A settled (non-streaming)
  message renders as a single `md-committed` container and never matches
  the seam rule.
-->
<!-- Declared outside the component so it can be passed CONDITIONALLY: with
     `embeddedHtml` off the snippet must be absent, or the compact static
     renderer would hand every html token to a component island on surfaces
     that render no HTML at all. -->
{#snippet embeddedHtmlFragment({
  token,
  content,
}: {
  token: Tokens.HTML | Tokens.Tag;
  content: string;
})}
  <EmbeddedHtmlHost {token} {content} />
{/snippet}

{#snippet streamdownInstance(
  content: MarkdownSource,
  parseIncompleteMarkdown: boolean,
  wrapperClass: string,
  trimFirstBlockMargin = false,
  trimLastBlockMargin = false,
  alignStart: Alignment = null,
  document: DocumentContext | null = null,
  rows?: StreamingRows,
  parsed?: CommittedBlocks,
)}
  <Streamdown
    class={wrapperClass}
    {content}
    {parsed}
    {alignStart}
    {document}
    {parseIncompleteMarkdown}
    isolatedVolatileTail={parseIncompleteMarkdown}
    {diagnostics}
    theme={chatMarkdownTheme}
    {mermaidConfig}
    {allowedLinkPrefixes}
    {allowedImagePrefixes}
    colorScheme={forgeOptions.colorScheme?.()}
    renderHtml={embeddedHtml ? renderEmbeddedHtml : false}
    html={embeddedHtml ? embeddedHtmlFragment : undefined}
    compactStaticHtml={true}
    streamingRows={rows}
    {trimFirstBlockMargin}
    {trimLastBlockMargin}
    {staticRenderers}
    staticWorkScheduler={STREAMDOWN_STATIC_WORK_SCHEDULER}
    {extensions}
    onsettled={handleSettled}
    components={streamdownComponents(parseIncompleteMarkdown)}
  >
    {#snippet image({ token, src })}
      <StreamdownImageHost {token} {src} {threadId} backend={threadMachine(threadId, null)} />
    {/snippet}
  </Streamdown>
{/snippet}

<div
  {@attach holdMarkdownRoot}
  data-computer={threadMachine(threadId, null)}
  {@attach publishFootnoteSource}
  class={['markdown-body', className]}
>
  {#if committedPrefix || streamingRows?.current}
    {@render streamdownInstance(
      committedPrefix,
      false,
      'md-committed',
      true,
      (!hasVisibleTail || !!streamingRows?.current?.last) && !footnoteSection,
      null,
      documentContext,
      streamingRows,
      committedBlocks,
    )}
  {/if}
  {#if liveTail || (!streaming && !committedPrefix)}
    {@render streamdownInstance(
      volatileTail,
      streaming,
      'md-volatile',
      !committedPrefix && !streamingRows?.current,
      !footnoteSection,
      tailAlignStart,
      documentContext?.after ?? null,
      streamingRows,
    )}
  {/if}{#if footnoteSection}
    {@render streamdownInstance(
      footnoteSection,
      false,
      'md-footnotes',
      false,
      true,
      null,
      documentContext?.after ?? null,
    )}
  {/if}
</div>
