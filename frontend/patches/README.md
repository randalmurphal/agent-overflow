# Frontend pnpm patches

Active dependency patches live in this directory. Never edit `node_modules`
directly.

## Svelte (`svelte@5.57.0.patch`)

Each hunk carries a `PATCH(agent-overflow <marker>)` comment and a regression
suite in `frontend/src/test/integration/svelte-patch-*.test.ts`.

| Marker | Purpose | Upstream status | Regression suite | Drop condition |
|---|---|---|---|---|
| `destroy-pass-errors` | Collect teardown errors across sibling `destroy_effect` loops and rethrow after completing cleanup so one throwing cleanup cannot leak sibling subscriptions or detached DOM. | Open PR (`sveltejs/svelte#18566`, issue `#18415`) | [`svelte-patch-destroy-pass.test.ts`](../src/test/integration/svelte-patch-destroy-pass.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `each-key-repair` | Repair duplicate keys in keyed `{#each}` blocks to unique keys and report once via `reportError` instead of throwing mid-flush and wedging the batch. | Deliberate divergence (upstream throws by design) | [`svelte-patch-each-key-repair.test.ts`](../src/test/integration/svelte-patch-each-key-repair.test.ts) | Re-evaluate on each Svelte upgrade; keep while duplicate keys would otherwise abort flushes. |
| `flip-phases` | Split FLIP animation updates into phased abort, measure, and apply loops so keyed list reorders pay one layout pass instead of N interleaved read/write passes. | Local optimization | [`svelte-patch-flip-phases.test.ts`](../src/test/integration/svelte-patch-flip-phases.test.ts) | Drop when upstream batches FLIP aborts, measurements, and animation starts. |
| `flush-loop-caps` | Cap `flushSync` and `flush_tasks` loops and rethrow unhandled `infinite_loop_guard` errors when `invoke_error_boundary` sees a destroyed anchor so a flush cycle fails fast instead of hanging the renderer. | Local safety bound | [`svelte-patch-flush-caps.test.ts`](../src/test/integration/svelte-patch-flush-caps.test.ts) | Drop when upstream bounds both synchronous loops and stops swallowing destroyed-anchor errors. |
| `ownerless-roots` | Create `$effect.root` without capturing the ambient component `ctx` or parent effect so long-lived store roots created during render cannot retain dead component instances. | Deliberate divergence | [`svelte-patch-ownerless-roots.test.ts`](../src/test/integration/svelte-patch-ownerless-roots.test.ts) | Drop if upstream makes `$effect.root` ownerless. |
| `reconnect-dedupe` | Prevent `get()` on a disconnected dirty `$derived` from registering the derived twice in newly added dependencies, which otherwise retains detached DOM after unmount. | Local leak fix | [`svelte-patch-reconnect-dedupe.test.ts`](../src/test/integration/svelte-patch-reconnect-dedupe.test.ts) | Drop when the suite passes on an unpatched Svelte release. |
| `root-detach-unlink` | Clear a detached root's sibling links when its parent effect re-runs, so a root `mount()`ed inside an effect (CompactBlocks' component islands) keeps updating instead of being left permanently dirty by a traversal that walked into it through a stale `next`. | Local fix | [`svelte-patch-root-detach.test.ts`](../src/test/integration/svelte-patch-root-detach.test.ts) | Drop when the suite passes on an unpatched Svelte release. |

### Retained Svelte tripwires for upstreamed hunks

These hunks were dropped once upstream fixed the underlying leak; their
regression suites stay enabled to guard against regressions on future upgrades.

| Former hunk | Upstream fix | Regression suite |
|---|---|---|
| `event-slot-release` | `sveltejs/svelte#18569` (landed in Svelte 5.57.0) | [`svelte-patch-event-slot.test.ts`](../src/test/integration/svelte-patch-event-slot.test.ts) |
| `zombie-mint` | `sveltejs/svelte#18517` (landed in Svelte 5.56.5) | [`svelte-patch-zombie-leak.test.ts`](../src/test/integration/svelte-patch-zombie-leak.test.ts) |

### Upgrading Svelte

When bumping `svelte`:

1. Test the new unpatched version against every
   `src/test/integration/svelte-patch-*.test.ts` suite first. Note that
   `svelte-patch-flush-caps.test.ts` imports the patch-added `flush-caps.js`
   helper via `svelte-patch-fixtures/svelteInternalRuntime.js` and checks the
   versioned patch filename in error messages, so check upstream loop bounds
   separately before dropping that hunk and update those path checks when
   re-rolling.
2. Drop any hunk whose suite passes unpatched, keeping its regression suite as
   a tripwire.
3. Re-roll only the hunks that still fail, update the patch filename and this
   table, and re-run every `svelte-patch-*.test.ts` suite.

## Other dependency patches

| Patch file | Purpose | Verification / drop condition |
|---|---|---|
| `@lucide__svelte@1.28.0.patch` | Render Lucide icons as CSS-mask `<span>` elements instead of scaled inline `<svg>` roots to eliminate per-icon Blink transform cache churn and SMIL time-container copies. | Verified by soak rig layout/compositor probes. Re-evaluate on Lucide or Blink upgrades. |
| `tailwindcss@4.3.3.patch` | Replace preflight `border: 0 solid` shorthand with separated width/style and color rules (in `index.css` and `preflight.css`) so Blink does not copy `NinePieceImageData` for unused `border-image-*` resets on every element. | Re-evaluate on Tailwind or Blink upgrades; keep while preflight emits the shorthand and Blink allocates `NinePieceImageData` for it. |
