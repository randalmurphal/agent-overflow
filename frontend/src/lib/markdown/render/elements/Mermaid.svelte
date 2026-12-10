<script lang="ts" module>
	import type { MermaidConfig } from 'mermaid';
	import { mermaidRenderConfig } from './mermaidRenderConfig';
	import { registerIdleCacheTrimmer } from '../../../stores/idleCacheTrimRegistry';
	import { createStore } from '../../../utils/store.svelte';
	import { createWeightedLruCache } from '../../../utils/weightedLruCache';

	// Module-level SVG cache and loaded Mermaid singleton. `mermaid.render` is
	// expensive (hundreds of ms for non-trivial diagrams) and its output is
	// deterministic for a given (sanitized source, theme) pair. The split-Streamdown
	// architecture (ChatMarkdown's prefix/tail) remounts a diagram once at the
	// moment its closing fence arrives — caching makes that remount free.
	type CachedMermaidSvg = {
		svg: string;
		baseId: string;
	};
	const _MERMAID_CACHE_MAX = 100;
	const _MERMAID_CACHE_MAX_CHARS = 4 * 1024 * 1024;
	const _MERMAID_IDLE_KEEP = 16;
	const _mermaidSvgCache = createWeightedLruCache<string, CachedMermaidSvg>({
		maxEntries: _MERMAID_CACHE_MAX,
		maxWeight: _MERMAID_CACHE_MAX_CHARS,
		weightOf: (key, entry) => key.length + entry.svg.length
	});
	type MermaidApi = typeof import('mermaid').default;
	let loadedMermaid: MermaidApi | null = null;
	const defaultFetchMermaid = (): Promise<MermaidApi> => import('mermaid').then((mod) => mod.default);
	let fetchMermaid: () => Promise<MermaidApi> = defaultFetchMermaid;

	/** Replaces the Mermaid chunk loader in tests and clears cached module state. */
	export function setMermaidLoaderForTest(loader: (() => Promise<MermaidApi>) | null): void {
		fetchMermaid = loader ?? defaultFetchMermaid;
		loadedMermaid = null;
		_mermaidSvgCache.clear();
	}

	const store = createStore();
	const wiring = store.wiring((life) => {
		life.add(registerIdleCacheTrimmer((mode) =>
			mode === 'hidden'
				? _mermaidSvgCache.clear()
				: _mermaidSvgCache.trimTo({ maxEntries: _MERMAID_IDLE_KEEP, maxWeight: 1024 * 1024 })
		));
	});

	/** Trims the rendered diagram cache when idle. Mermaid loads in a lazy chunk, so this wires itself as it loads. */
	export function wireMermaidCacheTrim(): () => void {
		return wiring();
	}

	wireMermaidCacheTrim();

	function loadMermaid(): Promise<MermaidApi> {
		if (loadedMermaid) return Promise.resolve(loadedMermaid);
		return fetchMermaid().then((loaded) => {
			if (!loadedMermaid) {
				// The first initialize registers the diagram detectors that
				// `detectType` reads; render re-initializes per diagram kind.
				loaded.initialize(mermaidRenderConfig(''));
				loadedMermaid = loaded;
			}
			return loadedMermaid ?? loaded;
		});
	}

	const MERMAID_HTML_ENTITIES: Record<string, string> = {
		'&lt;': '<',
		'&gt;': '>',
		'&amp;': '&',
		'&quot;': '"',
		'&#39;': "'",
		'&apos;': "'",
		'&nbsp;': ' ',
		'&hellip;': '...',
		'&mdash;': '--',
		'&ndash;': '-',
		'&lsquo;': "'",
		'&rsquo;': "'",
		'&ldquo;': '"',
		'&rdquo;': '"'
	};
	const MERMAID_HTML_ENTITY_RE = /&(lt|gt|amp|quot|#39|apos|nbsp|hellip|mdash|ndash|lsquo|rsquo|ldquo|rdquo);/g;

	function sanitizeMermaidCode(code: string): string {
		try {
			let sanitized = code;
			// 1. Remove Byte Order Mark (BOM)
			sanitized = sanitized.replace(/^\uFEFF/, '');
			// 2. Normalize Unicode (NFC form for consistent rendering)
			sanitized = sanitized.normalize('NFC');
			// 3. Remove invisible/zero-width characters
			sanitized = sanitized.replace(/[\u200B-\u200F\u2028-\u202F\u205F-\u206F]/g, '');
			// 4. Remove control characters (except tab, line feed, carriage return)
			sanitized = sanitized.replace(/[^\P{Cc}\t\n\r]/gu, '');
			// 5. Normalize line endings to LF
			sanitized = sanitized.replace(/\r\n?/g, '\n');
			// 6. Decode common HTML entities that might appear in Mermaid code
			if (sanitized.includes('&')) {
				sanitized = sanitized.replace(MERMAID_HTML_ENTITY_RE, (m) => MERMAID_HTML_ENTITIES[m] ?? m);
			}
			// 7. Convert smart quotes and other quote variants to standard quotes
			sanitized = sanitized
				.replace(/[\u2018\u2019]/g, "'")
				.replace(/[\u201C\u201D]/g, '"')
				.replace(/[\u2013\u2014]/g, '-')
				.replace(/\u2026/g, '...');
			// 8. Trim leading/trailing whitespace from each line and remove empty lines
			sanitized = sanitized
				.split('\n')
				.map((line) => line.trim())
				.filter((line) => line.length > 0)
				.join('\n');
			// 9. Normalize multiple spaces/tabs to single space
			sanitized = sanitized.replace(/[ \t]+/g, ' ');
			// 10. Handle over-escaped characters
			sanitized = sanitized.replace(/\\\\(?![\\"])/g, '\\');
			// 11. Remove non-breaking spaces and other special spaces
			sanitized = sanitized.replace(/[\u00A0\u1680\u180E\u2000-\u200A\u202F\u205F\u3000]/g, ' ');
			// 12. Ensure proper spacing around commas
			sanitized = sanitized.replace(/,([^\s])/g, ', $1');
			// 13. Clean up Mermaid-specific issues
			sanitized = sanitized.replace(/;+\s*$/gm, '');
			sanitized = sanitized.replace(
				/([A-Za-z0-9_]+)(--|-->|-\.-|-\.->|==|==>|=\.=>|=\.->)/g,
				'$1 $2'
			);
			// 14. Final cleanup: trim and ensure single trailing newline
			sanitized = sanitized.trim();
			if (sanitized && !sanitized.endsWith('\n')) {
				sanitized += '\n';
			}
			return sanitized;
		} catch (error) {
			console.warn('Error during Mermaid code sanitization:', error);
			return code;
		}
	}

	/** Places Mermaid's SVG inside `target` and gives `target` the root's
	 * size attributes (`viewBox`, `width`, `style` max-width), which size
	 * the diagram on the page. The attributes are read from the element the
	 * HTML parser just built: Mermaid's labels are HTML (`<br>`), so the
	 * markup is not well-formed XML and an XML parse of it has no root. */
	export function placeMermaidSvg(target: SVGElement, svgString: string, id: string): void {
		target.innerHTML = svgString;
		target.id = id;
		const rendered = target.firstElementChild;
		if (!rendered) return;
		for (const attribute of Array.from(rendered.attributes)) {
			if (attribute.name !== 'id') target.setAttribute(attribute.name, attribute.value);
		}
	}
</script>

<script lang="ts">
	import { onMount } from 'svelte';
	import { useStreamdown } from '../context.svelte';
	import type { Tokens } from '../../parser/engine';
	import { fullscreenIcon } from './icons';
	import SourceText, { RENDER_FAILED_ATTR } from './SourceText.svelte';

	const streamdown = useStreamdown();

	const {
		token,
		id
	}: {
		token: Tokens.Code;
		id: string;
	} = $props();

	let mermaid = $state.raw<MermaidApi | null>(loadedMermaid);
	// The source Mermaid last rejected; that source shows as written.
	let rejected = $state<string | null>(null);
	const failed = $derived(rejected === token.text ? { [RENDER_FAILED_ATTR]: '' } : {});
	onMount(async () => {
		if (mermaid) return;
		const resolveAsync = streamdown.registerAsyncResource?.();
		try {
			mermaid = await loadMermaid();
		} finally {
			resolveAsync?.();
		}
	});

	const renderMermaid = async (api: MermaidApi, code: string, element: HTMLElement) => {
		let uniqueId = '';
		try {
			// Sanitize the code first
			const sanitizedCode = sanitizeMermaidCode(code);

			let chartHash = 0;
			for (let i = 0; i < code.length; i++) {
				chartHash = ((chartHash << 5) - chartHash + code.charCodeAt(i)) | 0;
			}

			uniqueId = `mermaid-${Math.abs(chartHash)}-${Date.now()}-${Math.random().toString(36).substring(2, 9)}`;

			// `streamdown.mermaidConfig` is a context GETTER; read it once.
			const mermaidConfig = streamdown.mermaidConfig;
			const themeKey = (mermaidConfig?.theme as string | undefined) || 'base';
			const themeVariables = mermaidConfig?.themeVariables as
				| Record<string, unknown>
				| undefined;
			const paletteKey = themeVariables
				? JSON.stringify(
						Object.keys(themeVariables)
							.sort()
							.map((k) => [k, String(themeVariables[k])])
					)
				: '';
			const cacheKey = `${themeKey}|${paletteKey}:${sanitizedCode}`;

			let svgString: string;
			const cached = _mermaidSvgCache.get(cacheKey);
			if (cached) {
				svgString = cached.svg.split(cached.baseId).join(uniqueId);
			} else {
				let diagramType = '';
				try {
					diagramType = api.detectType(sanitizedCode);
				} catch {
					diagramType = '';
				}
				const defaultConfig: MermaidConfig = {
					...mermaidRenderConfig(diagramType),
					...mermaidConfig
				};

				api.initialize(defaultConfig);

				const result = await api.render(uniqueId, sanitizedCode);
				svgString = result.svg;
				_mermaidSvgCache.set(cacheKey, { svg: svgString, baseId: uniqueId });
			}

			const svgTarget = element.querySelector('[data-mermaid-svg]') as SVGElement;
			if (svgTarget) placeMermaidSvg(svgTarget, svgString, uniqueId);
		} catch (err) {
			console.warn('Mermaid rendering error:', err);
			rejected = code;
		} finally {
			// Mermaid can leave a detached-from-flow error container `#d<uniqueId>`
			// appended to document.body after a failed render; remove it explicitly.
			if (uniqueId && typeof document !== 'undefined') {
				document.getElementById(`d${uniqueId}`)?.remove();
			}
		}
	};
</script>

<div data-streamdown-mermaid={id} {...failed}>
	{#if rejected === token.text}
		<SourceText text={token.text} />
	{:else if mermaid}
		{@const api = mermaid}
		<div
			class={streamdown.theme.mermaid.base}
			{@attach (node) => {
				// An attachment returns a cleanup or nothing; the render is
				// fire-and-forget, exactly as it has always been.
				void renderMermaid(api, token.text, node);
			}}
		>
			<div class={streamdown.theme.mermaid.buttons}>
				<!--
					The one surviving diagram control. It carries no handler of
					its own: the host intercepts the click in the capture phase
					and routes it to its own expand surface (Agent Overflow's
					`StreamdownMermaidHost` → `DiagramModal`, pinned by
					`markdown/mermaidExpandIntercept.test.ts`). The library's
					inline panzoom/fullscreen/download chrome was deleted with
					it — a `position: fixed` overlay lands off-screen inside a
					containment-scoped virtualizer row, so the host's modal was
					always the real surface.
				-->
				<button class={streamdown.theme.components.button} aria-label="Toggle expand">
					{@render (streamdown.icons?.fullscreen || fullscreenIcon)()}
				</button>
			</div>
			<svg data-mermaid-svg></svg>
		</div>
	{:else}
		<div class={streamdown.theme.mermaid.base}></div>
	{/if}
</div>

<style>
	/* Hide Mermaid's temporary rendering containers */
	:global(div[id^='dmermaid-']) {
		position: absolute !important;
		left: -9999px !important;
		top: -9999px !important;
		visibility: hidden !important;
		pointer-events: none !important;
	}
</style>
