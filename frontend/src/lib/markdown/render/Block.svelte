<script module lang="ts">
	import type { RowGroup } from './streamingRows.svelte';

	const NO_ROWS: RowGroup = { rows: [], generation: 0 };
</script>

<script lang="ts">
	import { parseIncompleteMarkdown } from '../parser/incompleteMarkdown';
	import { untrack } from 'svelte';
	import { canSeal, rowGroup, renderRowFrame, type StreamingRows } from './streamingRows.svelte';
	import { interactionAncestors } from './documentInteraction';
	import RowTail from './RowTail.svelte';
	import { renderStaticTokenHtml } from './staticHtml';
	import { paragraphClass } from './paragraphSpacing';
	import { codespanClass } from './codespan';
	import Element from './elements/Element.svelte';
	import { panXFade } from '../../utils/panXFade';
	import {
		createIncrementalLexCache,
		incrementalLex,
		snapshotRows,
		markdownAppend,
		markdownText,
		matchesProvenAppend,
		type MarkdownSource,
		type Alignment,
		type DocumentScope,
		type IncrementalLexObserver,
		type ProvenAppend,
		type StreamdownToken
	} from '../parser/index';
	import {
		alignedTokens,
		nextShortLastLine,
		shortLastLine,
		withoutAlignmentMarkers,
		withoutPartialAlignmentCloser
	} from '../parser/extensions/align';
	import LiteralHost from './LiteralHost.svelte';
	import { DIRECT_TEXT_CONTAINERS } from './literalHost';
	import { setBlockScope, useStreamdown } from './context.svelte';
	import { tableCellRenders } from './elements/url';
	import { headingAnchor } from '../parser/documentScope';

	let {
		block: input,
		static: isStatic = false,
		directAppendTail = false,
		streamingRows,
		align = null,
		index
	}: {
		block: MarkdownSource;
		/** Its parseBlocks block index, for its document scope; absent for a
		 * static Block, which renders a whole document. */
		index?: number;
		static?: boolean;
		directAppendTail?: boolean;
		streamingRows?: StreamingRows;
		/** The alignment in force before this block (extensions/align.ts). */
		align?: Alignment;
	} = $props();

	const streamdown = useStreamdown();
	const scopeOf = (): DocumentScope | null => (index === undefined ? null : streamdown.document?.scope(index) ?? null);
	// What an html token reads when it renders comes from this block's scope.
	setBlockScope(scopeOf);
	// Per-instance incremental state: a streaming list block re-lexes only
	// from its last item per update, and sealed items keep their token
	// references so the renderer can keep their DOM. Non-reactive by
	// design — incrementalLex is idempotent for a given (block, extensions),
	// so mutation inside the $derived is safe under re-evaluation.
	const diagnosticContext = streamdown as typeof streamdown & {
		__observeIncrementalLex?: IncrementalLexObserver;
	};
	const lexCache = createIncrementalLexCache(diagnosticContext.__observeIncrementalLex);
	const completer = $derived(
		isStatic || streamdown.parseIncompleteMarkdown === false ? null : parseIncompleteMarkdown
	);
	// Only a static Block renders a whole document, with its markers; any
	// other is one block string from parseBlocks, which never is a marker.
	const lexBlock = (
		source: string,
		cache: typeof lexCache,
		sourceAppend?: ProvenAppend
	): StreamdownToken[] => {
		const scope = scopeOf();
		const run = () => incrementalLex(source, streamdown.extensions, cache, completer, sourceAppend, scope);
		return isStatic ? run() : withoutAlignmentMarkers(run);
	};
	// While streaming inside an alignment, a trailing partial closer line of
	// a paragraph or list is held back: shown, it would vanish once the
	// closer completes. Only the few appends spelling the closer lex twice.
	// The last line comes from the append delta, so the growing block is
	// never scanned.
	const heldLexCache = createIncrementalLexCache();
	let lastLineOf: string | undefined;
	let lastLine: string | null = null;
	const blockLastLine = (block: string, append?: ProvenAppend): string | null => {
		if (lastLineOf === block) return lastLine;
		lastLine = lastLineOf !== undefined && matchesProvenAppend(append, lastLineOf, block)
			? nextShortLastLine(lastLine, append.delta)
			: shortLastLine(block);
		lastLineOf = block;
		return lastLine;
	};
	const tokens = $derived.by(() => {
		const block = markdownText(input);
		const append = markdownAppend(input);
		const blockTokens = lexBlock(block, lexCache, append);
		if (align === null || completer === null)
			return blockTokens;
		const type = blockTokens.at(-1)?.type;
		if (type !== 'paragraph' && type !== 'list') return blockTokens;
		const held = withoutPartialAlignmentCloser(block, align, blockLastLine(block, append));
		return held === block ? blockTokens : lexBlock(held, heldLexCache);
	});
	const id = $props.id();
	// Top-level tokens with the alignment each renders under; null when none
	// is in force, so unaligned content renders exactly as before.
	const aligned = $derived(
		alignedTokens(tokens, align, {
			mdxComponents: streamdown.mdxComponents,
			mdxSnippet: streamdown.snippets.mdx
		})
	);

	const group = $derived.by(() => {
		// rowGroup admits exactly one list or table, never an alignment
		// marker. Reading aligned as well would subscribe to tokens twice.
		if (!streamingRows || align !== null) return;
		const group = rowGroup(tokens);
		return group && { ...group, generation: lexCache.generation, snapshot: snapshotRows(lexCache) };
	});
	const head = $derived(group?.head);
	const frameHtml = $derived(head ? renderRowFrame(head, streamdown) : null);
	// A table can switch owners when its first body row or footer arrives.
	let renderedFrame: string | null | undefined;
	$effect.pre(() => {
		const next = frameHtml;
		if (renderedFrame !== undefined && renderedFrame !== next) {
			untrack(() => streamingRows?.beforeRewrite());
		}
		renderedFrame = next;
	});

	// Sample once per token tree, only if a component row can retire.
	// Subscribing each finished row would wake them all on every append.
	const protectedNodes = $derived(tokens.length && streamdown.element
		? interactionAncestors(streamdown.element.ownerDocument)
		: undefined);
	function canCompactRow(children: StreamdownToken[], index: number): boolean {
		// Only compact inline content. Nested blocks retain their own lifecycle
		// (code highlighting, table scroll position, and nested row retirement).
		if (!canSeal(children)) return false;
		return untrack(() => {
			const row = streamingRows?.current?.rowElement(index, children) ?? streamdown.element;
			return !row || !protectedNodes?.has(row);
		});
	}
</script>

{#snippet rowContents(tokens: StreamdownToken[], index: number, appendTail: boolean, sealed: boolean)}
	<!-- Keep eligibility separate. The parent array changes on each append,
	     but a finished row's eligibility and children normally stay the same. -->
	{@const compact = sealed && streamdown.compactStaticHtml && streamdown.parseIncompleteMarkdown}
	{@const html = compact && canCompactRow(tokens, index) ? renderStaticTokenHtml(tokens, streamdown, id) : null}
	{#if html !== null}
		{@html html}
	{:else}
		{@render renderChildren(tokens, appendTail)}
	{/if}
{/snippet}

{#snippet renderChildren(tokens: StreamdownToken[], appendTail: boolean)}
	{#each tokens as token, index}
		{#if token}
			{@const children = (token as any)?.tokens || []}
			{@const isTextOnlyNode = children.length === 0}
			<!-- Check position first so finished siblings never subscribe to the parent's append flag. -->
			{@const canAppend = index === tokens.length - 1 && appendTail && DIRECT_TEXT_CONTAINERS.has(token.type)}
			{#if token.type === 'text'}
				{#if isTextOnlyNode}
					{#if canAppend}
						<LiteralHost text={token.text || ''} {token} />
					{:else}
						{token.text}
					{/if}
				{:else}
					{@render renderChildren(children, canAppend)}
				{/if}
			{:else if token.type === 'heading' && !streamdown.snippets.heading}
				{#if token.depth === 1}
					<h1 data-streamdown-heading-1={id} data-md-anchor={headingAnchor(token)} class={streamdown.theme.h1.base}>
						{@render renderChildren(children, canAppend)}
					</h1>
				{:else if token.depth === 2}
					<h2 data-streamdown-heading-2={id} data-md-anchor={headingAnchor(token)} class={streamdown.theme.h2.base}>
						{@render renderChildren(children, canAppend)}
					</h2>
				{:else if token.depth === 3}
					<h3 data-streamdown-heading-3={id} data-md-anchor={headingAnchor(token)} class={streamdown.theme.h3.base}>
						{@render renderChildren(children, canAppend)}
					</h3>
				{:else if token.depth === 4}
					<h4 data-streamdown-heading-4={id} data-md-anchor={headingAnchor(token)} class={streamdown.theme.h4.base}>
						{@render renderChildren(children, canAppend)}
					</h4>
				{:else if token.depth === 5}
					<h5 data-streamdown-heading-5={id} data-md-anchor={headingAnchor(token)} class={streamdown.theme.h5.base}>
						{@render renderChildren(children, canAppend)}
					</h5>
				{:else if token.depth === 6}
					<h6 data-streamdown-heading-6={id} data-md-anchor={headingAnchor(token)} class={streamdown.theme.h6.base}>
						{@render renderChildren(children, canAppend)}
					</h6>
				{/if}
			{:else if token.type === 'paragraph' && !streamdown.snippets.paragraph}
				<p
					data-streamdown-paragraph={id}
					class={paragraphClass(streamdown)}
				>
					{@render renderChildren(children, canAppend)}
				</p>
			{:else if token.type === 'blockquote' && !streamdown.snippets.blockquote}
				<blockquote data-streamdown-blockquote={id} class={streamdown.theme.blockquote.base}>
					{@render renderChildren(children, canAppend)}
				</blockquote>
			{:else if token.type === 'codespan' && !token.color && !streamdown.snippets.codespan}
				<code
					data-streamdown-codespan={id}
					class={codespanClass(streamdown.theme.codespan.base, token.text)}
				>
					{token.text}
				</code>
			{:else if token.type === 'list' && (
				(token.ordered && !streamdown.snippets.ol) ||
				(!token.ordered && !streamdown.snippets.ul)
			)}
				{#if token.ordered}
					<ol
						data-streamdown-ol={id}
						start={token.start === 1 ? undefined : token.start}
						style:list-style-type={token.listType}
						class={streamdown.theme.ol.base}
					>
						{@render renderChildren(children, canAppend)}
					</ol>
				{:else}
					<ul data-streamdown-ul={id} class={streamdown.theme.ul.base}>
						{@render renderChildren(children, canAppend)}
					</ul>
				{/if}
			{:else if token.type === 'list_item' && !streamdown.snippets.li}
				<li
					data-streamdown-li={id}
					style:list-style-type={token.task ? 'none' : undefined}
					value={token.task ? null : token.value}
					class={`${streamdown.theme.li.base}${token.task ? ' md-task-list-item' : ''}`}
				>
					{#if token.task}
						<input
							disabled
							type="checkbox"
							checked={token.checked}
							class={streamdown.theme.li.checkbox}
						/>
					{/if}
					{@render rowContents(children, index, canAppend, index < tokens.length - 1)}
				</li>
			{:else if token.type === 'table' && !streamdown.snippets.table}
				<div class={`${streamdown.theme.table.base} pan-x-frame`}>
					<div
						data-streamdown-table={id}
						class={streamdown.theme.table.scroller}
						{@attach panXFade}
					>
						<table class={streamdown.theme.table.table}>
							{@render renderChildren(children, canAppend)}
						</table>
					</div>
				</div>
			{:else if token.type === 'thead' && !streamdown.snippets.thead}
				<thead data-streamdown-thead={id} class={streamdown.theme.thead.base}>
					{@render renderChildren(children, canAppend)}
				</thead>
			{:else if token.type === 'tbody' && !streamdown.snippets.tbody}
				<tbody data-streamdown-tbody={id} class={streamdown.theme.tbody.base}>
					{@render renderChildren(children, canAppend)}
				</tbody>
			{:else if token.type === 'tfoot' && !streamdown.snippets.tfoot}
				<tfoot data-streamdown-tfoot={id} class={streamdown.theme.tfoot.base}>
					{@render renderChildren(children, canAppend)}
				</tfoot>
			{:else if token.type === 'tr' && !streamdown.snippets.tr}
				<tr data-streamdown-tr={id} class={streamdown.theme.tr.base}>
					{@render rowContents(children, index, canAppend, index < tokens.length - 1)}
				</tr>
			{:else if token.type === 'td' && tableCellRenders(token) && !streamdown.snippets.td}
				<td
					data-streamdown-td={id}
					class={streamdown.theme.td.base}
					{...token.colspan > 1 ? { colspan: token.colspan } : {}}
					{...token.rowspan > 1 ? { rowspan: token.rowspan } : {}}
					{...token.align && ['left', 'center', 'right', 'justify', 'char'].includes(token.align)
						? { align: token.align as 'left' | 'center' | 'right' | 'justify' | 'char' }
						: { align: 'left' }}
				>
					{@render renderChildren(children, canAppend)}
				</td>
			{:else if token.type === 'th' && tableCellRenders(token) && !streamdown.snippets.th}
				<th
					data-streamdown-th={id}
					class={streamdown.theme.th.base}
					{...token.colspan > 1 ? { colspan: token.colspan } : {}}
					{...token.rowspan > 1 ? { rowspan: token.rowspan } : {}}
					{...token.align && ['left', 'center', 'right', 'justify', 'char'].includes(token.align)
						? { align: token.align as 'left' | 'center' | 'right' | 'justify' | 'char' }
						: { align: 'left' }}
				>
					{@render renderChildren(children, canAppend)}
				</th>
			{:else if token.type === 'sub' && !streamdown.snippets.sub}
				<sub data-streamdown-sub={id} class={streamdown.theme.sub.base}>
					{@render renderChildren(children, canAppend)}
				</sub>
			{:else if token.type === 'sup' && !streamdown.snippets.sup}
				<sup data-streamdown-sup={id} class={streamdown.theme.sup.base}>
					{@render renderChildren(children, canAppend)}
				</sup>
			{:else if token.type === 'strong' && !streamdown.snippets.strong}
				<strong data-streamdown-strong={id} class={streamdown.theme.strong.base}>
					{@render renderChildren(children, canAppend)}
				</strong>
			{:else if token.type === 'em' && !streamdown.snippets.em}
				<em data-streamdown-em={id} class={streamdown.theme.em.base}>
					{@render renderChildren(children, canAppend)}
				</em>
			{:else if token.type === 'del' && !streamdown.snippets.del}
				<del data-streamdown-del={id} class={streamdown.theme.del.base}>
					{@render renderChildren(children, canAppend)}
				</del>
			{:else if token.type === 'hr' && !streamdown.snippets.hr}
				<hr data-streamdown-hr={id} class={streamdown.theme.hr.base} />
			{:else if token.type === 'br'}
				<br data-streamdown-br={id} />
			{:else if token.type === 'descriptionList' && !streamdown.snippets.descriptionList}
				<dl data-streamdown-description-list={id} class={streamdown.theme.descriptionList.base}>
					{@render renderChildren(children, canAppend)}
				</dl>
			{:else if token.type === 'description' && !streamdown.snippets.description}
				{@render renderChildren(children, canAppend)}
			{:else if token.type === 'descriptionTerm' && !streamdown.snippets.descriptionTerm}
				<dt data-streamdown-description-term={id} class={streamdown.theme.descriptionTerm.base}>
					{@render renderChildren(children, canAppend)}
				</dt>
			{:else if token.type === 'descriptionDetail' && !streamdown.snippets.descriptionDetail}
				<dd
					data-streamdown-description-detail={id}
					class={streamdown.theme.descriptionDetail.base}
				>
					{@render renderChildren(children, canAppend)}
				</dd>
			{:else}
				<Element
					{token}
					codeTextAppend={
						token.type === 'code' ? lexCache.lastCodeTextAppend : undefined
					}
				>
					{#if isTextOnlyNode}
						{#if canAppend}
							<LiteralHost text={('text' in token ? token.text : '') || ''} {token} />
						{:else}
							{'text' in token ? token.text : ''}
						{/if}
					{:else}
						{@render renderChildren(children, canAppend)}
					{/if}
				</Element>
			{/if}
		{/if}
	{/each}
{/snippet}

{#if streamingRows && frameHtml}
	<RowTail {streamingRows} {frameHtml} group={group ?? NO_ROWS} last={directAppendTail}>
		{#snippet renderRows(remaining)}
			{@render renderChildren(remaining, directAppendTail)}
		{/snippet}
	</RowTail>
{:else if aligned !== null}
	{#each aligned as entry, index}
		{@const canAppend = index + 1 === aligned?.length && !entry.nested && directAppendTail}
		{#if entry.align !== null}
			<div
				data-streamdown-align={id}
				class={entry.align === 'right' ? streamdown.theme.align.right : streamdown.theme.align.center}
			>
				{@render renderChildren([entry.token], canAppend)}
			</div>
		{:else}
			{@render renderChildren([entry.token], canAppend)}
		{/if}
	{/each}
{:else}
	{@render renderChildren(tokens, directAppendTail)}
{/if}
