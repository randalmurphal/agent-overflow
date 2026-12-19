<script lang="ts" module>
	import type { MermaidConfig } from 'mermaid';
	import { mermaidRenderConfig } from './mermaidRenderConfig';
	import { registerIdleCacheTrimmer } from '../../../stores/idleCacheTrimRegistry';
	import { randomId } from '../../../utils/randomId';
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
	let mermaidLoad: Promise<MermaidApi> | undefined;

	const store = createStore();
	const wiring = store.wiring((life) => {
		life.add(registerIdleCacheTrimmer(() =>
			_mermaidSvgCache.trimTo({ maxEntries: _MERMAID_IDLE_KEEP, maxWeight: 1024 * 1024 })
		));
	});

	/** Trims the rendered diagram cache when idle. Mermaid loads in a lazy chunk, so this wires itself as it loads. */
	export function wireMermaidCacheTrim(): () => void {
		return wiring();
	}

	wireMermaidCacheTrim();

	function loadMermaid(): Promise<MermaidApi> {
		mermaidLoad ??= import('mermaid').then(({ default: api }) => {
			// The first initialize registers the diagram detectors for detectType.
			api.initialize(mermaidRenderConfig(''));
			return api;
		}).catch((error: unknown) => {
			mermaidLoad = undefined;
			throw error;
		});
		return mermaidLoad;
	}

	// Mermaid queues render() but initialize() changes settings globally.
	// Keep them together. The queue holds only mounted targets. An in-flight
	// request can finish caching its SVG without retaining a detached row.
	type Mount = {
		source: string;
		cacheKey: string;
		config?: MermaidConfig;
		target: SVGElement;
		complete: (result: 'drawn' | 'rejected') => void;
		release: () => void;
	};
	const mounts = store.collection(new Map<string, Mount>());
	const rendering = store.value(() => false);

	function release(id: string) {
		mounts.get(id)?.release();
		mounts.delete(id);
	}

	function cachedSvg(key: string, id: string): string | undefined {
		const entry = _mermaidSvgCache.get(key);
		return entry?.svg.replaceAll(entry.baseId, id);
	}

	async function renderSvg(api: MermaidApi, id: string, source: string, cacheKey: string, config?: MermaidConfig) {
		let kind: string;
		try {
			kind = api.detectType(source);
		} catch {
			// Use default connectors and let Mermaid's full parser decide.
			kind = '';
		}
		api.initialize({ ...mermaidRenderConfig(kind), ...config });
		const { svg } = await api.render(id, source);
		_mermaidSvgCache.set(cacheKey, { svg, baseId: id });
		return svg;
	}

	async function renderDiagrams() {
		rendering.current = true;
		try {
			for (const id of mounts.keys()) {
				try {
					const api = await loadMermaid();
					if (!mounts.has(id)) continue;
					const { source, cacheKey, config } = mounts.get(id)!;
					// An earlier request may have drawn this source while we waited.
					const svg = cachedSvg(cacheKey, id) ?? await renderSvg(api, id, source, cacheKey, config);
					const mount = mounts.get(id);
					if (!mount) continue;
					placeMermaidSvg(mount.target, svg, id);
					mount.complete('drawn');
				} catch (error) {
					const mount = mounts.get(id);
					if (!mount) continue;
					console.warn('Mermaid rendering error:', error);
					mount.complete('rejected');
				} finally {
					// A failed render can leave a temporary error diagram on the page.
					document.getElementById(`d${id}`)?.remove();
					release(id);
				}
			}
		} finally {
			rendering.current = false;
		}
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
	import { untrack } from 'svelte';
	import type { Attachment } from 'svelte/attachments';
	import { useStreamdown } from '../context.svelte';
	import type { Tokens } from '../../parser/engine';
	import { fullscreenIcon } from './icons';
	import SourceText, { RENDER_FAILED_ATTR } from './SourceText.svelte';

	const streamdown = useStreamdown();

	const {
		token,
		id,
		rendered
	}: {
		token: Tokens.Code;
		id: string;
		rendered?: Attachment<HTMLDivElement>;
	} = $props();

	// Loading a Markdown extension can replace the token without changing its text.
	const sourceText = $derived(token.text);
	// A new palette redraws a diagram in place. A rejected source stays
	// readable until the text itself changes.
	let rejected = $derived.by(() => (void sourceText, false));
	let drawn = $derived.by(() => (void sourceText, void streamdown.mermaidConfig, false));
	const failed = $derived(rejected ? { [RENDER_FAILED_ATTR]: '' } : {});

	function draw(target: SVGElement) {
		const sanitizedCode = sanitizeMermaidCode(sourceText);
		const uniqueId = `mermaid-${randomId()}`;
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

		const cached = cachedSvg(cacheKey, uniqueId);
		if (cached) {
			placeMermaidSvg(target, cached, uniqueId);
			drawn = true;
			return;
		}

		mounts.set(uniqueId, {
			source: sanitizedCode,
			cacheKey,
			config: mermaidConfig,
			target,
			complete: (result) => {
				if (result === 'drawn') drawn = true;
				else rejected = true;
			},
			release: untrack(() => streamdown.registerAsyncResource())
		});
		if (!rendering.current) void renderDiagrams();
		return () => release(uniqueId);
	}
</script>

<div data-streamdown-mermaid={id} {...failed} {@attach rejected || drawn ? rendered : undefined}>
	{#if rejected}
		<SourceText text={sourceText} />
	{:else}
		<div class={streamdown.theme.mermaid.base}>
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
			<svg data-mermaid-svg {@attach draw}></svg>
		</div>
	{/if}
</div>

<style>
	/* The source fallback sizes a cold diagram until there is an SVG. */
	svg:empty {
		display: none;
	}

	/* Hide Mermaid's temporary rendering containers */
	:global(div[id^='dmermaid-']) {
		position: absolute !important;
		left: -9999px !important;
		top: -9999px !important;
		visibility: hidden !important;
		pointer-events: none !important;
	}
</style>
