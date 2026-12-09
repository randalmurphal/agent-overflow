<script lang="ts">
	import Block from './Block.svelte';
	import CompactBlocks from './CompactBlocks.svelte';
	import { StreamdownContext, type StreamdownProps } from './context.svelte';
	import {
		lex,
		lexCapture,
		sameScopeReads,
		parseBlocks,
		blockAlignment,
		createParseBlocksCache,
		matchesProvenAppend,
		type Alignment,
		type DocumentScope,
		type Extension,
		type IncrementalLexObserver,
		type IncrementalLexPath,
		updateParseBlockStringMaterialization
	} from '../parser/index';
	import { acquireCachedHtmlFragment } from './htmlFragmentCache';
	import { renderStaticTokenHtml } from './staticHtml';
	import { observePanXIn } from '../../utils/panXFade';
	import { reconcileParagraphGapsInRoot } from './paragraphSpacing';
	import { onMount, untrack } from 'svelte';

	let {
		content = '',
		contentAppend,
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
		streamdown = $bindable(),
		renderHtml,
		diagnostics = false,
		element = $bindable(),
		icons,
		children,
		extensions,
		document: documentContext = null,
		mdxComponents,
		components,
		static: isStatic,
		isolatedVolatileTail = false,
		compactStaticHtml = false,
		trimFirstBlockMargin = false,
		trimLastBlockMargin = false,
		staticRenderers,
		staticWorkScheduler,
		onsettled,
		...snippets
	}: StreamdownProps = $props();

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

	streamdown = new StreamdownContext({
		get element() {
			return element;
		},
		get content() {
			return content;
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
	const blocksCache = createParseBlocksCache();
	const isolatedBlockValues = [''];
	let isolatedBlockSource: string | null = null;
	let isolatedBlockEndsWithNewline = false;
	let isolatedBlockAppendSafe = false;
	let documentParseCalls = 0;
	let documentPublications = 0;
	let lastEvaluationPath = 'none';
	type DocumentBlocksState = {
		values: string[];
		lastBlockAppend: typeof blocksCache.lastBlockAppend;
		path: string;
	};
	let lastDocumentBlocksState: DocumentBlocksState | undefined;
	const parseRecordAllowsSameLineBypass = () => {
		if (streamdown.extensions?.some(({ level, applyInBlockParsing }) =>
			level === 'block' && applyInBlockParsing
		)) return false;
		const trailing = blocksCache.trailingBlock;
		if (!trailing) return false;
		if (trailing.kind === 'paragraph' ||
			trailing.kind === 'line-block' ||
			trailing.kind === 'list' ||
			trailing.kind === 'list-line'
		) return true;
		// Once a fence line contains a non-closer byte, more bytes on that
		// physical line cannot close it. Partial closer runs must keep passing
		// through parseBlocks so the byte which completes the fence is seen.
		return trailing.kind === 'fence' && trailing.state.phase === 'invalid';
	};
	// parseBlocks mutates one cache-owned array so a long document does not
	// allocate and diff a copy of every sealed block on each tail update. The
	// fresh state wrapper is the reactive publication; its `values` array stays
	// stable while parseBlocks updates only the last blocks in place.
	// The static branch renders `content` whole and nothing reads `values` on
	// that path; it publishes this shared empty array rather than give the same
	// field two shapes.
	const NO_BLOCKS: string[] = [];
	const NO_ALIGNMENTS: (Alignment | 'marker')[] = [];
	const blocksState = $derived.by(() => {
		if (isStatic) {
			isolatedBlockSource = null;
			isolatedBlockEndsWithNewline = false;
			isolatedBlockAppendSafe = false;
			lastDocumentBlocksState = undefined;
			lastEvaluationPath = 'static';
			return { values: NO_BLOCKS, lastBlockAppend: undefined, path: 'static' };
		}
		const appendMatchesIsolatedBlock = isolatedBlockSource !== null &&
			matchesProvenAppend(contentAppend, isolatedBlockSource, content);
		// Document splitting may be skipped only after parseBlocks established an
		// outer block shape whose own append record proves same-line stability.
		// One physical line is not enough: the simple-table grammar can split a
		// partial row at a pipe and expose the remaining cells as another block.
		const useIsolatedBlock = parseIncompleteMarkdown === true &&
			isolatedVolatileTail &&
			isolatedBlockAppendSafe &&
			appendMatchesIsolatedBlock &&
			!isolatedBlockEndsWithNewline &&
			!/[\r\n]/.test(contentAppend?.delta ?? '');
		if (useIsolatedBlock) {
			isolatedBlockValues[0] = content;
			isolatedBlockSource = content;
			lastEvaluationPath = 'single-block';
			documentPublications++;
			return lastDocumentBlocksState = {
				values: isolatedBlockValues,
				lastBlockAppend: appendMatchesIsolatedBlock ? contentAppend : undefined,
				path: 'single-block'
			};
		}
		documentParseCalls++;
		const values = parseBlocks(
			content,
			streamdown.extensions,
			blocksCache,
			contentAppend,
			alignStart
		);
		updateParseBlockStringMaterialization(
			blocksCache,
			compactStaticHtml && parseIncompleteMarkdown === false
		);
		isolatedBlockAppendSafe = values.length === 1 && parseRecordAllowsSameLineBypass();
		isolatedBlockSource = isolatedBlockAppendSafe ? content : null;
		if (isolatedBlockAppendSafe && content.length > 0) {
			const lastCode = content.charCodeAt(content.length - 1);
			isolatedBlockEndsWithNewline = lastCode === 10 || lastCode === 13;
		} else {
			isolatedBlockEndsWithNewline = false;
		}
		lastEvaluationPath = blocksCache.lastPath;
		if (blocksCache.lastPath === 'unchanged' && lastDocumentBlocksState?.values === values) {
			return lastDocumentBlocksState;
		}
		documentPublications++;
		return lastDocumentBlocksState = {
			values,
			lastBlockAppend: blocksCache.lastBlockAppend,
			path: blocksCache.lastPath
		};
	});

	// A block lexes alone, without the alignment before it, so a marker
	// block (a closer would lex as text) is not rendered at all.
	const alignmentOf = (index: number): Alignment | 'marker' =>
		blocksState.path === 'single-block' ? alignStart : blockAlignment(blocksCache, index);
	const compactAlignments = $derived.by(() => {
		if (isStatic || !compactStaticHtml || parseIncompleteMarkdown !== false) return NO_ALIGNMENTS;
		return blocksState.values.map((_, index) => alignmentOf(index));
	});

	// The committed/volatile seam needs to know whether the committed root's
	// final rendered block is a paragraph. Publish the actual render lexer type,
	// not parseBlocks' boundary token: inline extensions can turn a boundary
	// paragraph into math/MDX/etc. An aligned block publishes `align`, and
	// trailing markers, which render nothing, are passed over. This runs only
	// for completed content and is memoized by the final block, so the
	// volatile per-word path pays nothing.
	let lastTypedBlock: string | undefined;
	let lastTypedExtensions: typeof streamdown.extensions | undefined;
	let lastTypedScope: DocumentScope | null = null;
	let lastTypedReads: ReadonlySet<string> | null = null;
	let lastTypedLexed: ReturnType<typeof lexCapture> | null = null;
	let cachedLastBlockType: string | undefined;
	const lastRenderedBlockType = $derived.by(() => {
		if (isStatic || parseIncompleteMarkdown !== false) return undefined;
		const values = blocksState.values;
		let index = values.length - 1;
		while (index >= 0 && blockAlignment(blocksCache, index) === 'marker') index--;
		const block = values[index];
		if (block === undefined) return undefined;
		if (blockAlignment(blocksCache, index) !== null) return 'align';
		const currentExtensions = streamdown.extensions;
		const scope = documentContext?.scope(index) ?? null;
		// A new scope keeps the type when every key the lex read resolves
		// as before: a host fact or definition the block does not read
		// lexes nothing.
		if (block === lastTypedBlock && currentExtensions === lastTypedExtensions && sameScopeReads(lastTypedScope, scope, lastTypedReads)) {
			lastTypedScope = scope;
			return cachedLastBlockType;
		}
		lastTypedBlock = block;
		lastTypedExtensions = currentExtensions;
		lastTypedScope = scope;
		const lexed = lexCapture(block, currentExtensions ?? [], null, null, scope);
		lastTypedLexed = lexed;
		lastTypedReads = lexed.reads;
		cachedLastBlockType = lexed.tokens[0]?.type;
		return cachedLastBlockType;
	});

	function getPrelexedBlock(
		block: string,
		extensions: Extension[],
		scope: DocumentScope | null
	): ReturnType<typeof lexCapture> | null {
		if (
			lastTypedLexed !== null &&
			block === lastTypedBlock &&
			((lastTypedExtensions === undefined && extensions.length === 0) || extensions === lastTypedExtensions) &&
			scope === lastTypedScope
		) {
			return lastTypedLexed;
		}
		return null;
	}

	// The root element, for the trim effect below and the static HTML
	// placement. Not reactive: the attachment sets it before the trim effect
	// first runs and places the initial static HTML itself, so neither effect
	// re-runs because the root mounted.
	let rootEl: HTMLDivElement | undefined;

	// Structural :first-child/:last-child selectors schedule invalidation for
	// every sibling mutation below the root, including syntax-span churn inside
	// a code block. Publish the two actual edge blocks as classes instead. The
	// host states whether this Streamdown owns the message edge, and this
	// component knows when its direct rendered blocks change.
	let markedFirstBlock: Element | null = null;
	let trimmedFirstBlock: Element | null = null;
	let trimmedLastBlock: Element | null = null;
	let trimGeneration = 0;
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
		if (markedFirstBlock !== firstBlock) {
			markedFirstBlock?.classList.remove('sd-first-block');
			firstBlock?.classList.add('sd-first-block');
			markedFirstBlock = firstBlock;
		}
		const first = trimFirstBlockMargin ? firstBlock : null;
		const last = trimLastBlockMargin ? directBlock(root, true) : null;
		if (trimmedFirstBlock !== first) {
			trimmedFirstBlock?.classList.remove('sd-trim-first-block');
			first?.classList.add('sd-trim-first-block');
			trimmedFirstBlock = first;
		}
		if (trimmedLastBlock !== last) {
			trimmedLastBlock?.classList.remove('sd-trim-last-block');
			last?.classList.add('sd-trim-last-block');
			trimmedLastBlock = last;
		}
	}
	$effect(() => {
		void content;
		const state = blocksState;
		const trimFirst = trimFirstBlockMargin;
		const trimLast = trimLastBlockMargin;
		const root = rootEl;
		if (!root) {
			++trimGeneration;
			return;
		}
		if (
			state.path === 'single-block'
			&& markedFirstBlock !== null
			&& markedFirstBlock.parentNode === root
			&& markedFirstBlock.previousElementSibling === null
			&& markedFirstBlock.nextElementSibling === null
			&& (trimFirst ? trimmedFirstBlock === markedFirstBlock : trimmedFirstBlock === null)
			&& (trimLast ? trimmedLastBlock === markedFirstBlock : trimmedLastBlock === null)
		) {
			return;
		}
		const generation = ++trimGeneration;
		// CompactBlocks and component renderers update in descendant effects.
		// A microtask stays in this paint while running after that flush.
		queueMicrotask(() => {
			if (generation === trimGeneration && rootEl === root) {
				reconcileTrimmedBlocks(root);
			}
		});
	});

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
		if (!diagnostics || !element) return;
		const root = element as HTMLElement & {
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
			? renderStaticTokenHtml(lex(content, streamdown.extensions), streamdown, '', alignStart)
			: null
	);
	let removeStaticHtml: (() => void) | undefined;
	function placeStaticHtml(html: string | null): void {
		removeStaticHtml?.();
		removeStaticHtml = undefined;
		const root = rootEl;
		if (!root || html === null) return;
		const fragment = acquireCachedHtmlFragment(root.ownerDocument, html);
		const inserted = Array.from(fragment.childNodes);
		root.append(fragment);
		observePanXIn(inserted);
		removeStaticHtml = () => {
			for (let i = 0; i < inserted.length; i++) inserted[i].remove();
		};
	}
	// A changed html replaces the placed nodes before the DOM update.
	$effect.pre(() => {
		placeStaticHtml(staticCompactHtml);
	});
	// The pre effect's first run precedes the root, so the root places the
	// initial html itself. Untracked: later changes belong to the pre effect.
	function holdRoot(node: HTMLDivElement): () => void {
		rootEl = node;
		untrack(() => placeStaticHtml(staticCompactHtml));
		return () => {
			placeStaticHtml(null);
			rootEl = undefined;
		};
	}
</script>

<div
	bind:this={element}
	{@attach holdRoot}
	class={className}
	data-streamdown-last-block={lastRenderedBlockType}
	data-reading-anchor-unstable={parseIncompleteMarkdown ? '' : undefined}
>
	{#if isStatic}
		{#if staticCompactHtml === null}
			<Block static={isStatic} block={content} align={alignStart} />
		{/if}
	{:else}
		{#if compactStaticHtml && parseIncompleteMarkdown === false}
			<CompactBlocks
				root={element}
				blocks={blocksState.values}
				alignments={compactAlignments}
				revision={blocksState}
				{getPrelexedBlock}
			/>
		{:else}
			{#each blocksState.values as block, index (`${id}-block-${index}`)}
				{@const align = alignmentOf(index)}
				{#if align !== 'marker'}
				<Block
					static={isStatic}
					{block}
					{index}
					{align}
					append={
						index === blocksState.values.length - 1
							? blocksState.lastBlockAppend
							: undefined
					}
					directAppendTail={
						parseIncompleteMarkdown === true && index === blocksState.values.length - 1
					}
					{compactStaticHtml}
				/>
				{/if}
			{/each}
		{/if}
	{/if}
	</div>
