<script lang="ts">
	import Block from './Block.svelte';
	import type { CommittedBlocks } from './committedDocument';
	import CompactBlocks, { type BlockLexer, type PreparedBlock } from './CompactBlocks.svelte';
	import { StreamdownContext, type StreamdownProps } from './context.svelte';
	import {
		lex,
		lexCommittedBlock,
		type DocumentScope,
		type Extension,
		sameScopeReads,
		parseBlocks,
		blockAlignment,
		type BlockRevision,
		createParseBlocksCache,
		canExtendIsolatedBlock,
		joinProvenAppends,
		markdownAppend,
		markdownText,
		matchesProvenAppend,
		type MarkdownSource,
		type ProvenAppend,
		type Alignment,
		type IncrementalLexObserver,
		type IncrementalLexPath,
		updateParseBlockStringMaterialization
	} from '../parser/index';
	import { acquireCachedHtmlFragment } from './htmlFragmentCache';
	import { renderStaticTokenHtml } from './staticHtml';
	import { observePanXIn, unobservePanXIn } from '../../utils/panXFade';
	import { reconcileParagraphGapsInRoot } from './paragraphSpacing';
	import { retainDocumentPointers } from './documentInteraction';
	import { onMount, untrack } from 'svelte';

	let {
		content: input = '',
		parsed,
		alignStart = null,
		class: className,
		parseIncompleteMarkdown,
		allowedLinkPrefixes = ['*'],
		allowedImagePrefixes = ['*'],
		colorScheme,
		theme,
		mermaidConfig = {},
		katexConfig,
		translations,
		renderHtml,
		diagnostics = false,
		icons,
		children,
		extensions,
		document: documentContext = null,
		mdxComponents,
		components,
		static: isStatic,
		isolatedVolatileTail = false,
		compactStaticHtml = false,
		streamingRows,
		trimFirstBlockMargin = false,
		trimLastBlockMargin = false,
		staticRenderers,
		staticWorkScheduler,
		onsettled,
		...snippets
	}: Omit<StreamdownProps, 'content'> & {
		content: MarkdownSource;
		parsed?: CommittedBlocks;
	} = $props();

	const content = $derived(markdownText(input));

	// Divergence entry 20 (mermaidConfig half): the context getter must serve
	// a memoized object. Upstream rebuilt its value on EVERY read, from every
	// template effect of every element component, re-invoked on each streaming
	// delta — and a fresh identity per read defeats every downstream equality
	// check (the mermaid render cache keys on it). One $derived per config
	// change; the getter below serves the cached object.
	//
	// The theme half of that entry is gone: the host hands in one flat table
	// and `get theme()` returns the prop itself, so there is nothing to merge
	// and nothing to memoize.
	const resolvedMermaidConfig = $derived({ ...mermaidConfig });

	type IncrementalLexMetrics = {
		calls: number;
		inputCodeUnits: number;
		byPath: Record<IncrementalLexPath, { calls: number; inputCodeUnits: number }>;
	};
	// Allocated once, at init, and deliberately not reactive: the counters
	// accumulate for the component's whole life, so re-creating them when
	// `diagnostics` flips would zero the history. `untrack` states that.
	const incrementalLexMetrics: IncrementalLexMetrics | undefined = untrack(() => diagnostics)
		? {
			calls: 0,
			inputCodeUnits: 0,
			byPath: {
				full: { calls: 0, inputCodeUnits: 0 },
				'list-append': { calls: 0, inputCodeUnits: 0 },
				'table-append': { calls: 0, inputCodeUnits: 0 },
				'code-append': { calls: 0, inputCodeUnits: 0 },
			},
		}
		: undefined;
	const observeIncrementalLex: IncrementalLexObserver | undefined = incrementalLexMetrics
		? (path, inputLength) => {
			incrementalLexMetrics.calls++;
			incrementalLexMetrics.inputCodeUnits += inputLength;
			const pathMetrics = incrementalLexMetrics.byPath[path];
			pathMetrics.calls++;
			pathMetrics.inputCodeUnits += inputLength;
		}
		: undefined;

	let rootEl = $state.raw<HTMLDivElement>();
	const streamdown = new StreamdownContext({
		get element() {
			return rootEl;
		},
		get content() {
			return content;
		},
		get compactStaticHtml() {
			return compactStaticHtml;
		},
		get parseIncompleteMarkdown() {
			return parseIncompleteMarkdown;
		},
		get allowedLinkPrefixes() {
			return allowedLinkPrefixes;
		},
		get allowedImagePrefixes() {
			return allowedImagePrefixes;
		},
		get colorScheme() {
			return colorScheme;
		},
		get snippets() {
			return snippets;
		},
		get theme() {
			return theme;
		},
		get mermaidConfig() {
			return resolvedMermaidConfig;
		},
		get katexConfig() {
			return katexConfig;
		},
		get renderHtml() {
			return renderHtml;
		},
		get translations() {
			return translations;
		},
		get diagnostics() {
			return diagnostics;
		},
		get children() {
			return children;
		},
		get extensions() {
			return extensions;
		},
		get document() {
			return documentContext;
		},
		get icons() {
			return icons;
		},
		get mdxComponents() {
			return mdxComponents;
		},
		get components() {
			return components;
		},
		get staticRenderers() {
			return staticRenderers;
		},
		get staticWorkScheduler() {
			return staticWorkScheduler;
		}
	});
	if (observeIncrementalLex) {
		Object.defineProperty(streamdown, '__observeIncrementalLex', {
			value: observeIncrementalLex,
		});
	}

	const id = $props.id();

	// Per-instance incremental state: append-only content updates re-lex only
	// the last couple of blocks instead of the whole document.
	// Only a committed root can share the document's block parse. Keep
	// live content out of this dependency graph on every other root.
	const compact = $derived(!isStatic && compactStaticHtml && parseIncompleteMarkdown === false);
	const shared = $derived(parsed && compact &&
		alignStart === null && parsed.cache.source.content === content && parsed.extensions === extensions
		? parsed : undefined);
	const blocksCache = $derived(shared?.cache ?? createParseBlocksCache());
	const isolatedBlockValues = [''];
	let skippedAppend: ProvenAppend | undefined;
	let documentParseCalls = 0;
	let documentPublications = 0;
	let lastEvaluationPath = 'none';
	type DocumentBlocksState = {
		readonly values: readonly string[];
		readonly lastBlockAppend?: ProvenAppend;
	} & (
		| { readonly path: 'static' | 'single-block' }
		| (BlockRevision & { readonly path: CommittedBlocks['path'] })
	);
	let lastDocumentBlocksState: DocumentBlocksState | undefined;
	// parseBlocks mutates one cache-owned array so a long document does not
	// allocate and diff a copy of every sealed block on each tail update. The
	// fresh state wrapper is the reactive publication; its `values` array stays
	// stable while parseBlocks updates only the last blocks in place. Only
	// a parsed publication can identify the cache revision it represents.
	const blocksState = $derived.by((): DocumentBlocksState => {
		if (isStatic) {
			isolatedBlockValues[0] = '';
			skippedAppend = undefined;
			lastDocumentBlocksState = undefined;
			lastEvaluationPath = 'static';
			return { values: [content], path: 'static' };
		}
		if (shared) {
			lastEvaluationPath = shared.path;
			documentPublications++;
			return shared;
		}
		const text = markdownText(input);
		const contentAppend = markdownAppend(input);
		const isolated = parseIncompleteMarkdown === true && isolatedVolatileTail;
		const previous = skippedAppend?.next ?? blocksCache.source.content;
		const append = (isolated || skippedAppend) && matchesProvenAppend(contentAppend, previous, text)
			? contentAppend : undefined;
		// Block has seen every word. The document parser needs everything
		// since its last visit, including any same-line renders it skipped.
		const documentAppend = skippedAppend && append ? joinProvenAppends(skippedAppend, append) : contentAppend;
		if (isolated && append && blocksCache.alignStart === alignStart &&
			!/[\r\n]/.test(append.delta) && canExtendIsolatedBlock(blocksCache, streamdown.extensions)) {
			isolatedBlockValues[0] = text;
			skippedAppend = documentAppend;
			lastEvaluationPath = 'single-block';
			documentPublications++;
			// A correction can return to the last parsed source. It must
			// replace the skipped words even if parseBlocks says unchanged.
			lastDocumentBlocksState = undefined;
			return {
				values: isolatedBlockValues,
				lastBlockAppend: append,
				path: 'single-block'
			};
		}
		documentParseCalls++;
		const values = parseBlocks(text, streamdown.extensions, blocksCache, documentAppend, alignStart);
		skippedAppend = undefined;
		updateParseBlockStringMaterialization(
			blocksCache,
			compactStaticHtml && parseIncompleteMarkdown === false
		);
		lastEvaluationPath = blocksCache.lastPath;
		const single = isolated && canExtendIsolatedBlock(blocksCache);
		isolatedBlockValues[0] = single ? text : '';
		const rendered = single ? isolatedBlockValues : values;
		if (blocksCache.lastPath === 'unchanged' && lastDocumentBlocksState?.values === rendered) {
			return lastDocumentBlocksState;
		}
		documentPublications++;
		return lastDocumentBlocksState = {
			cache: blocksCache,
			generation: blocksCache.generation,
			values: rendered,
			lastBlockAppend: single ? contentAppend : blocksCache.lastBlockAppend,
			path: blocksCache.lastPath
		};
	});

	// A block lexes alone, without the alignment before it, so a marker
	// block (a closer would lex as text) is not rendered at all.
	const alignmentOf = (index: number): Alignment | 'marker' =>
		blocksState.path === 'single-block' ? alignStart : blockAlignment(blocksCache, index);
	const compactRevision = $derived(
		compact && 'cache' in blocksState ? blocksState : undefined
	);

	// The committed/volatile seam needs to know whether the committed root's
	// final rendered block is a paragraph. Publish the actual render lexer type,
	// not parseBlocks' boundary token: inline extensions can turn a boundary
	// paragraph into math/MDX/etc. An aligned block publishes `align`, and
	// trailing markers, which render nothing, are passed over. This runs only
	// for completed content and is memoized by the final block, so the
	// volatile per-word path pays nothing.
	type FinalBlock = {
		block: string;
		extensions: Extension[] | undefined;
		scope: DocumentScope | null;
		reads: ReadonlySet<string> | null;
		type: string | undefined;
	};
	let lastTyped: FinalBlock | undefined;

	// CompactBlocks calls this at the start of reconciliation, when it
	// still owns the last painted rows. Share the tokens for that one
	// update. The marker cache keeps only the type and its dependencies.
	function prepareLastBlock(target: HTMLElement, lexBlock?: BlockLexer): PreparedBlock | undefined {
		function mark(type?: string) {
			if (target.dataset.streamdownLastBlock === type) return;
			if (type === undefined) delete target.dataset.streamdownLastBlock;
			else target.dataset.streamdownLastBlock = type;
		}

		const previous = lastTyped;
		lastTyped = undefined;
		if (isStatic || parseIncompleteMarkdown !== false) {
			mark();
			return;
		}
		const values = blocksState.values;
		let index = values.length - 1;
		while (index >= 0 && blockAlignment(blocksCache, index) === 'marker') index--;
		const block = values[index];
		if (block === undefined || blockAlignment(blocksCache, index) !== null) {
			mark(block === undefined ? undefined : 'align');
			return;
		}
		const extensions = streamdown.extensions;
		const scope = documentContext?.scope(index) ?? null;
		if (previous && previous.block === block && previous.extensions === extensions &&
			sameScopeReads(previous.scope, scope, previous.reads)) {
			previous.scope = scope;
			lastTyped = previous;
			mark(previous.type);
			return;
		}
		const lexed = lexBlock ? lexBlock(index, block, scope) : lexCommittedBlock(block, extensions, scope);
		lastTyped = { block, extensions, scope, type: lexed.tokens[0]?.type, reads: lexed.reads };
		mark(lastTyped.type);
		return { index, lexed };
	}

	$effect(() => {
		if (rootEl && !compactRevision) prepareLastBlock(rootEl);
	});

	// Structural :first-child/:last-child selectors schedule invalidation for
	// every sibling mutation below the root, including syntax-span churn inside
	// a code block. Keep the edge markers separate from the class names
	// that the element renderer replaces when its theme changes.
	let markedFirstBlock: Element | null = null;
	let trimmedFirstBlock: Element | null = null;
	let trimmedLastBlock: Element | null = null;
	let trimScheduled = false;

	function moveMarker(name: string, previous: Element | null, next: Element | null) {
		if (previous !== next) {
			previous?.removeAttribute(name);
			next?.setAttribute(name, '');
		}
		return next;
	}

	function directBlock(root: HTMLElement, fromEnd: boolean): Element | null {
		let candidate = fromEnd ? root.lastElementChild : root.firstElementChild;
		while (candidate && !candidate.classList.contains('md-blk')) {
			candidate = fromEnd ? candidate.previousElementSibling : candidate.nextElementSibling;
		}
		return candidate;
	}
	function reconcileTrimmedBlocks(root: HTMLElement): void {
		if (parseIncompleteMarkdown !== true && (!compactStaticHtml || isStatic)) {
			reconcileParagraphGapsInRoot(root);
		}
		const firstBlock = directBlock(root, false);
		markedFirstBlock = moveMarker('data-sd-first-block', markedFirstBlock, firstBlock);
		trimmedFirstBlock = moveMarker('data-sd-trim-first-block', trimmedFirstBlock, trimFirstBlockMargin ? firstBlock : null);
		trimmedLastBlock = moveMarker('data-sd-trim-last-block', trimmedLastBlock, trimLastBlockMargin ? directBlock(root, true) : null);
	}
	$effect(() => {
		// CompactBlocks schedules its own DOM replacements, including
		// configuration-only changes that leave the source untouched.
		const single = !compact && blocksState.path === 'single-block';
		const trimFirst = trimFirstBlockMargin;
		const trimLast = trimLastBlockMargin;
		const root = rootEl;
		if (!root) return;
		if (
			single
			&& markedFirstBlock !== null
			&& markedFirstBlock.parentNode === root
			&& markedFirstBlock.previousElementSibling === null
			&& markedFirstBlock.nextElementSibling === null
			&& (trimFirst ? trimmedFirstBlock === markedFirstBlock : trimmedFirstBlock === null)
			&& (trimLast ? trimmedLastBlock === markedFirstBlock : trimmedLastBlock === null)
		) {
			return;
		}
		scheduleTrim();
	});

	function scheduleTrim() {
		if (trimScheduled) return;
		trimScheduled = true;
		// Descendant effects can replace both edges in the same flush.
		queueMicrotask(() => {
			trimScheduled = false;
			if (rootEl) reconcileTrimmedBlocks(rootEl);
		});
	}

	// onsettled fires whenever this Streamdown's async resources have all
	// resolved. Two firing rules, gated by `armed` (true after one
	// microtask post-onMount so children's $effects/onMounts have run and
	// registered any work):
	//
	// 1. First arming: if pendingAsyncCount is already 0, fire immediately
	//    — there was no async work to wait for (plain text, fully-cached
	//    highlighter / katex / mermaid).
	// 2. After first fire: re-fire on every transition from >0 to 0.
	//    Streaming chunks can re-introduce pending work (a new code fence
	//    arrives mid-stream and needs highlighter.load); consumers can
	//    debounce on their side if they only care about the first.
	//
	// The microtask defer protects against a mount-time race where the
	// parent's $effect would observe pendingAsyncCount === 0 before child
	// $effects had run and called registerAsyncResource(). In Svelte 5,
	// child $effects flush before the parent's, so by the next microtask
	// after onMount all children have registered.
	let settledArmed = $state(false);
	let prevPending = 0;
	let firstFireDone = false;
	onMount(() => {
		queueMicrotask(() => {
			settledArmed = true;
		});
	});
	onMount(() => {
		if (!diagnostics || !rootEl) return;
		const root = rootEl as HTMLElement & {
			__aoStreamdownDiagnostics?: unknown;
		};
		const snapshot = {
			get content() { return content; },
			get blocks() { return blocksCache.blocks; },
			get raws() { return blocksCache.raws; },
			get lastPath() { return lastEvaluationPath; },
			get trailingBlock() { return blocksCache.trailingBlock; },
			get parseIncompleteMarkdown() { return parseIncompleteMarkdown; },
			get documentParseCalls() { return documentParseCalls; },
			get documentPublications() { return documentPublications; },
			get incrementalLexMetrics() { return incrementalLexMetrics; },
		};
		Object.defineProperty(root, '__aoStreamdownDiagnostics', {
			configurable: true,
			value: snapshot,
		});
		return () => {
			if (root.__aoStreamdownDiagnostics === snapshot) {
				delete root.__aoStreamdownDiagnostics;
			}
		};
	});
	$effect(() => {
		if (!settledArmed) return;
		const curr = streamdown.pendingAsyncCount;
		if (!firstFireDone) {
			if (curr === 0) {
				firstFireDone = true;
				onsettled?.();
			}
			prevPending = curr;
			return;
		}
		if (prevPending > 0 && curr === 0) {
			onsettled?.();
		}
		prevPending = curr;
	});
	const staticCompactHtml = $derived(
		isStatic && compactStaticHtml
			? renderStaticTokenHtml(lex(blocksState.values[0], streamdown.extensions), streamdown, '', alignStart)
			: null
	);
	let removeStaticHtml: (() => void) | undefined;
	function placeStaticHtml(html: string | null): void {
		removeStaticHtml?.();
		removeStaticHtml = undefined;
		const root = untrack(() => rootEl);
		if (!root || html === null) return;
		const fragment = acquireCachedHtmlFragment(root.ownerDocument, html);
		const inserted = Array.from(fragment.childNodes);
		root.append(fragment);
		observePanXIn(inserted);
		removeStaticHtml = () => {
			unobservePanXIn(inserted);
			for (let i = 0; i < inserted.length; i++) inserted[i].remove();
		};
	}
	// A changed html replaces the placed nodes before the DOM update.
	$effect.pre(() => {
		if (staticCompactHtml !== null || removeStaticHtml) {
			placeStaticHtml(staticCompactHtml);
			scheduleTrim();
		}
	});
	// The pre effect's first run precedes the root, so the root places the
	// initial html itself. Untracked: later changes belong to the pre effect.
	function holdRoot(node: HTMLDivElement): () => void {
		rootEl = node;
		untrack(() => placeStaticHtml(staticCompactHtml));
		const releasePointers = retainDocumentPointers(node.ownerDocument);
		return () => {
			releasePointers();
			placeStaticHtml(null);
			rootEl = undefined;
		};
	}
</script>

<div
	{@attach holdRoot}
	class={className}
	data-reading-anchor-unstable={parseIncompleteMarkdown ? '' : undefined}
>
	{#if isStatic}
		{#if staticCompactHtml === null}
			<Block static={isStatic} block={blocksState.values[0]} align={alignStart} />
		{/if}
	{:else}
		{#if compactRevision}
			<CompactBlocks
				root={rootEl}
				revision={compactRevision}
				{prepareLastBlock}
				{scheduleTrim}
				{streamingRows}
			/>
		{:else}
			{#each blocksState.values as block, index (`${id}-block-${index}`)}
				{@const align = alignmentOf(index)}
				{#if align !== 'marker'}
				<Block
					static={isStatic}
					block={index === blocksState.values.length - 1 ? blocksState.lastBlockAppend ?? block : block}
					streamingRows={isolatedVolatileTail && index === 0 ? streamingRows : undefined}
					{index}
					{align}
					directAppendTail={
						parseIncompleteMarkdown === true && index === blocksState.values.length - 1
					}
				/>
				{/if}
			{/each}
		{/if}
	{/if}
	</div>
