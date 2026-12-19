# Frontend pnpm patches

Active dependency patches live in this directory. Never edit `node_modules`
directly.

## Svelte (`svelte@5.60.2.patch`)

Each hunk carries a `PATCH(agent-overflow <marker>)` comment and a regression
suite in `frontend/src/test/integration/svelte-patch-*.test.ts`.

| Marker | Purpose | Upstream status | Regression suite | Drop condition |
|---|---|---|---|---|
| `batch-throw-cleanup` | Unlink a committed `Batch` and schedule any orphaned follow-up batch when a commit callback or queued effect throws in `Batch.#process_step()`, and clear `eager_block_effects` in a `finally` block in `flush_queued_effects()`, so a throwing effect cannot leave a zombie `first_batch` whose `records` map retains every later `$derived` and detached DOM subtree. | Local fix (upstream 5.60.2 discards zombie batches on `#traverse` throws via `#18221`, not on commit/effect throws) | [`svelte-patch-batch-throw-cleanup.svelte.test.ts`](../src/test/integration/svelte-patch-batch-throw-cleanup.svelte.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `destroy-pass-errors` | Collect teardown errors across sibling `destroy_effect` loops and rethrow after completing cleanup so one throwing cleanup cannot leak sibling subscriptions or detached DOM. | Open PR (`sveltejs/svelte#18566`, issue `#18415`) | [`svelte-patch-destroy-pass.test.ts`](../src/test/integration/svelte-patch-destroy-pass.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `each-key-repair` | Repair duplicate keys in keyed `{#each}` blocks to unique keys and report once via `reportError` instead of throwing mid-flush and wedging the batch. | Deliberate divergence (upstream throws by design) | [`svelte-patch-each-key-repair.test.ts`](../src/test/integration/svelte-patch-each-key-repair.test.ts) | Re-evaluate on each Svelte upgrade; keep while duplicate keys would otherwise abort flushes. |
| `each-outro-cursor` | Advance the keyed list's removal scan past finished exits before a returning row releases them. Otherwise unlinking the first remaining row strands the rest of the list. | Local fix | [`svelte-patch-waapi-release.test.ts`](../src/test/integration/svelte-patch-waapi-release.test.ts), [`ProjectThreadList.browser.test.ts`](../src/lib/components/sidebar/ProjectThreadList.browser.test.ts) | Drop when both tests pass on an unpatched Svelte release. |
| `flip-phases` | Split FLIP reorder updates into phased abort, measure, and apply loops across every animated block in a flush, and read every exiting row's post-absolute rect before any transform write, so keyed list changes pay one layout pass instead of N interleaved read/write passes. | Local optimization (upstream defers animation creation and phases exit size capture, not these two loops) | [`svelte-patch-flip-phases.test.ts`](../src/test/integration/svelte-patch-flip-phases.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `flush-loop-caps` | Cap `flushSync` and `flush_tasks` loops and rethrow unhandled `infinite_loop_guard` errors when `invoke_error_boundary` sees a destroyed anchor so a flush cycle fails fast instead of hanging the renderer. | Local safety bound | [`svelte-patch-flush-caps.test.ts`](../src/test/integration/svelte-patch-flush-caps.test.ts) | Drop when upstream bounds both synchronous loops and stops swallowing destroyed-anchor errors. |
| `ownerless-roots` | Create `$effect.root` without capturing the ambient component `ctx` or parent effect so long-lived store roots created during render cannot retain dead component instances. | Deliberate divergence | [`svelte-patch-ownerless-roots.test.ts`](../src/test/integration/svelte-patch-ownerless-roots.test.ts) | Drop if upstream makes `$effect.root` ownerless. |
| `root-detach-unlink` | Clear a detached root's sibling links when its parent effect re-runs, so a root `mount()`ed inside an effect (CompactBlocks' component islands) keeps updating instead of being left permanently dirty by a traversal that walked into it through a stale `next`. | Local fix | [`svelte-patch-root-detach.test.ts`](../src/test/integration/svelte-patch-root-detach.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `set-style-attr` | Write `style` attribute updates in `set_css_text` via `element.setAttribute('style', value)` instead of `element.style.cssText = value`, avoiding per-element `InlineCSSStyleProperties` / `MutableStyleProperties` allocations so WebKit hits `inlineStyleCache` and `MatchedDeclarationsCache`. | Local optimization | [`svelte-patch-set-style-attr.test.ts`](../src/test/integration/svelte-patch-set-style-attr.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `waapi-webkit-release` | Clear `onfinish`, `oncancel`, `effect`, and `timeline` on every cancelled or finished WAAPI `Animation` (dummy, intro, outro, and FLIP) in `transitions.js` and abort in-flight FLIP animations on effect teardown in `effects.js`, so WebKit's `DocumentTimeline` cannot retain finished `WebAnimation`, `KeyframeEffect`, `JSEventListener`, and detached DOM subtrees. | Local fix | [`svelte-patch-waapi-release.test.ts`](../src/test/integration/svelte-patch-waapi-release.test.ts) | Drop when the suite passes on an unpatched Svelte release. |

### Retained Svelte tripwires for upstreamed hunks

These hunks were dropped once upstream fixed the underlying leak; their
regression suites stay enabled to guard against regressions on future upgrades.

| Former hunk | Upstream fix | Regression suite |
|---|---|---|
| `reconnect-dedupe` | Landed by Svelte 5.60.2: `reconnect()` registers through `add_reaction`, which skips a reaction the dep already holds | [`svelte-patch-reconnect-dedupe.test.ts`](../src/test/integration/svelte-patch-reconnect-dedupe.test.ts) |
| `event-slot-release` | `sveltejs/svelte#18569` (landed in Svelte 5.57.0) | [`svelte-patch-event-slot.test.ts`](../src/test/integration/svelte-patch-event-slot.test.ts) |
| `zombie-mint` | `sveltejs/svelte#18517` (landed in Svelte 5.56.5) | [`svelte-patch-zombie-leak.test.ts`](../src/test/integration/svelte-patch-zombie-leak.test.ts) |

### Upgrading Svelte

When bumping `svelte`:

1. Test the new unpatched version against every
   `src/test/integration/svelte-patch-*.test.ts` suite first.
   `svelte-patch-flush-caps.test.ts` imports the patch-added `flush-caps.js`
   helper via `svelte-patch-fixtures/svelteInternalRuntime.js`, so it cannot
   run unpatched; check upstream's `flushSync` and `flush_tasks` loop bounds
   in the source before dropping that hunk.
2. Drop any hunk whose suite passes unpatched, keeping its regression suite as
   a tripwire.
3. Re-roll only the hunks that still fail, update the patch filename and this
   table, and re-run every `svelte-patch-*.test.ts` suite.

## Other dependency patches

| Patch file | Purpose | Verification / drop condition |
|---|---|---|
| `@lucide__svelte@1.28.0.patch` | Render Lucide icons as CSS-mask `<span>` elements backed by shared stylesheet classes (`.ao-lucide-N` in `<style data-mask-sprite-styles="lucide">`) instead of scaled inline `<svg>` roots or inline `mask-image: url(#...)` styles, eliminating Blink transform cache / SMIL churn and WebKit `Style::CachedImage` / `MatchedDeclarationsCache` retention. | Verified by soak rig layout/compositor probes and `ao-darwin-harness` WKWebView runs. Re-evaluate on Lucide, Blink, or WebKit upgrades. |
| `@xterm__addon-webgl@0.19.0.patch` | Release a focused WebGL renderer’s [cursor blink timer](https://github.com/xtermjs/xterm.js/commit/7a6e724bfe7093beae13e2f2ea1f6e5df5d5847b) and its [context recovery timeout](https://github.com/xtermjs/xterm.js/commit/534ce1365b1570bd0b8112dbc9892ea058be3ae0) on disposal. The source and the ESM bundle used by Vite carry the same two changes. | Drop when both timer cases in [`terminalWebglLifecycle.browser.test.ts`](../src/lib/components/terminal/terminalWebglLifecycle.browser.test.ts) pass with the unpatched add-on. |
| `tailwindcss@4.3.3.patch` | Replace preflight `border: 0 solid` shorthand with separated width/style and color rules (in `index.css` and `preflight.css`) so Blink does not copy `NinePieceImageData` for unused `border-image-*` resets on every element. | Re-evaluate on Tailwind or Blink upgrades; keep while preflight emits the shorthand and Blink allocates `NinePieceImageData` for it. |
