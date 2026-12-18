<script lang="ts" module>
	// Module-level KaTeX HTML cache and loaded KaTeX singleton. `renderToString`
	// is fast (~1 ms for typical expressions) but the split-Streamdown
	// architecture causes each settled math block to remount once when migrating
	// from the volatile tail Streamdown to the committed prefix Streamdown.
	// Caching the module and output makes remounts synchronous with zero blank frame.
	import { registerIdleCacheTrimmer } from '../../../stores/idleCacheTrimRegistry';
	import { createStore } from '../../../utils/store.svelte';
	import { createWeightedLruCache } from '../../../utils/weightedLruCache';

	type KatexModule = Pick<typeof import('katex').default, 'renderToString'>;
	const _KATEX_CACHE_MAX = 500;
	const _KATEX_CACHE_MAX_CHARS = 2 * 1024 * 1024;
	const _KATEX_IDLE_KEEP = 64;
	const _katexHtmlCache = createWeightedLruCache<string, string>({
		maxEntries: _KATEX_CACHE_MAX,
		maxWeight: _KATEX_CACHE_MAX_CHARS,
		weightOf: (key, value) => key.length + value.length
	});
	let loadedKatex: KatexModule | null = null;
	// KaTeX and its stylesheet load together on the first math block, so the
	// stylesheet stays out of the eager CSS and no KaTeX markup paints
	// unstyled. One promise for every mount while it is pending or loaded;
	// a failed load is forgotten, so the next mount tries again.
	let katexLoad: Promise<KatexModule> | null = null;
	const defaultFetchKatex = (): Promise<KatexModule> =>
		Promise.all([import('katex'), import('katex/dist/katex.min.css')]).then(([mod]) => mod.default);
	let fetchKatex: () => Promise<KatexModule> = defaultFetchKatex;
	function loadKatex(): Promise<KatexModule> {
		katexLoad ??= fetchKatex().then(
			(mod) => {
				loadedKatex ??= mod;
				return loadedKatex;
			},
			(error: unknown) => {
				katexLoad = null;
				throw error;
			}
		);
		return katexLoad;
	}

	/** Replaces the KaTeX chunk loader in tests and clears cached module state. */
	export function setKatexLoaderForTest(loader: (() => Promise<KatexModule>) | null): void {
		fetchKatex = loader ?? defaultFetchKatex;
		loadedKatex = null;
		katexLoad = null;
		_katexHtmlCache.clear();
	}

	const store = createStore();
	const wiring = store.wiring((life) => {
		// KaTeX renders synchronously, so a hidden page keeps no rendered HTML;
		// a visible one keeps a warm floor for remounts.
		life.add(registerIdleCacheTrimmer((mode) =>
			mode === 'hidden'
				? _katexHtmlCache.clear()
				: _katexHtmlCache.trimTo({ maxEntries: _KATEX_IDLE_KEEP, maxWeight: 512 * 1024 })
		));
	});

	/** Trims the rendered KaTeX cache when idle. Math loads in a lazy chunk, so this wires itself as it loads. */
	export function wireKatexCacheTrim(): () => void {
		return wiring();
	}

	wireKatexCacheTrim();
</script>

<script lang="ts">
	import { onMount } from 'svelte';
	import type { Attachment } from 'svelte/attachments';
	import { useStreamdown } from '../context.svelte';
	import SourceText, { RENDER_FAILED_ATTR } from './SourceText.svelte';
	import type { MathToken } from '../../parser/index';
	import type { KatexOptions } from 'katex';

	const {
		token,
		id,
		rendered
	}: {
		token: MathToken;
		id: string;
		rendered?: Attachment<HTMLDivElement>;
	} = $props();

	const streamdown = useStreamdown();
	let katexInstance = $state.raw<KatexModule | null>(loadedKatex);
	let loadFailed = $state(false);

	onMount(() => {
		if (katexInstance) return;
		const release = streamdown.registerAsyncResource();
		loadKatex()
			.then(
				(katex) => {
					katexInstance = katex;
				},
				() => {
					loadFailed = true;
				}
			)
			.finally(release);
		return release;
	});

	// KaTeX's HTML; empty until KaTeX loads, null when KaTeX failed to load
	// or rejects the source, which then shows as written.
	const html = $derived.by((): string | null => {
		if (!katexInstance) {
			return loadFailed ? null : '';
		}
		const code = token.text;
		const displayMode = token.displayMode;
		const cacheKey = `${displayMode ? 'b' : 'i'}:${code}`;

		const cached = _katexHtmlCache.get(cacheKey);
		if (cached !== undefined) {
			return cached;
		}

		const config: KatexOptions = {
			output: 'html',
			displayMode,
			...(typeof streamdown.katexConfig === 'function'
				? streamdown.katexConfig(token.isInline)
				: streamdown.katexConfig || {})
		};

		try {
			const result = katexInstance.renderToString(code, config);
			_katexHtmlCache.set(cacheKey, result);
			return result;
		} catch {
			return null;
		}
	});
	const failed = $derived(html === null ? { [RENDER_FAILED_ATTR]: '' } : {});
</script>

<!-- Display math in a paragraph is KaTeX's display box, which is spans
     laid out as a centered block, inside the inline host. -->
{#if token.isInline}
	<span data-streamdown-inline-math={id} class={streamdown.theme.math.inline} {...failed}>
		{#if html === null}<SourceText text={token.text} inline />{:else}{@html html}{/if}
	</span>
{:else}
	<div data-streamdown-block-math={id} style:height="fit-content" style:width="100%" {...failed} {@attach html !== '' ? rendered : undefined}>
		{#if html === null}
			<SourceText text={token.text} />
		{:else}
			<div class="overflow-x-auto">
				<div class={streamdown.theme.math.block}>
					{@html html}
				</div>
			</div>
		{/if}
	</div>
{/if}
