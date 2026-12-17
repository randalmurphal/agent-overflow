<script lang="ts">
	import { getAllContexts, mount, type Snippet } from 'svelte';
	import { unmountComponent, type Mounted } from './unmountComponent';
	import Slot from './elements/Slot.svelte';
	import type { Row, RowGroup, StreamingRows } from './streamingRows.svelte';

	let { streamingRows, group, frameHtml, last, renderRows }: {
		streamingRows: StreamingRows;
		group: RowGroup;
		frameHtml: string;
		last: boolean;
		renderRows: Snippet<[Row[]]>;
	} = $props();
	const context = getAllContexts();
	const owner = $derived(streamingRows);
	let remaining = $state.raw<Row[]>([]);
	let start = 0;
	let anchor: Comment | undefined;
	let instance: Mounted | undefined;
	function stop() {
		if (instance) {
			unmountComponent(instance);
			instance = undefined;
			remaining = [];
		}
		anchor?.remove();
		anchor = undefined;
	}

	// Components such as images need the original block's context even
	// though the compact renderer owns the table or list.
	$effect.pre(() => {
		const slot = owner;
		slot.current = {
			get frameHtml() { return frameHtml; },
			get group() { return group; },
			get last() { return last; },
			rowElement(index, tokens) {
				const parent = anchor?.parentElement;
				if (!parent) return;
				// Only top-level rows have a direct DOM index. Nested rows
				// share the interaction guard of the enclosing block.
				if (remaining[index]?.tokens !== tokens) return parent;
				return parent.children[start + index];
			},
			stop,
			render(target, first) {
				start = first;
				remaining = group.rows.slice(first);
				if (instance) return;
				// Place rows at the anchor and share the document's event
				// delegation. Rebinding listeners on the list or tbody on
				// every row forces a costly WebKit update.
				const root = target.getRootNode();
				anchor = target.appendChild(target.ownerDocument.createComment(''));
				instance = mount(Slot, {
					target: root instanceof Document || root instanceof ShadowRoot ? root : target,
					anchor, context, props: { children: suffix, props: null }
				});
			}
		};
		return () => {
			stop();
			slot.current = undefined;
		};
	});
</script>

{#snippet suffix()}
	{@render renderRows(remaining)}
{/snippet}
