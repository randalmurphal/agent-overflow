<script lang="ts" generics="T">
	import type { Snippet } from 'svelte';

	let {
		children,
		render,
		props
	}: {
		children: Snippet;
		render?: Snippet<[NoInfer<T>]>;
		props: T;
	} = $props();
</script>

{#if render}
	{@render render(props)}
{:else}
	{@render children()}
{/if}
