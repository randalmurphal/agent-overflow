# Codebase Health Playbook

Reference for preventing structural entropy, correctness drift, CPU bottlenecks
and memory bloat across the Go backend and Svelte 5 frontend. Use this guide
when auditing unfamiliar code, designing new subsystems, investigating CPU or
RAM growth, or planning cleanup waves.

Complements [`refactoring-principles.md`](refactoring-principles.md) (rules for
a single behavior-preserving slice) and [`conventions.md`](conventions.md)
(day-to-day coding conventions).

## Goals and operating model

Structural cleanup and runtime performance share one cause: unowned lifetimes,
leaky boundaries and invisible resource costs accumulate whenever the easy path
in code is the unsafe path. Both efforts follow five rules.

1. **Enforce at the lowest layer that can hold the rule.** Prefer, in order:
   1. Types, constructors and generated contracts that make the bad state
      unrepresentable.
   2. Compiler, linter and static tests whose failure message names the exact
      replacement helper or primitive.
   3. Single-parse AST or dependency-graph ratchets checked in CI.
   4. Short routing prose in guides (never rely on prose alone for a recurring
      bug class).
2. **Use site-level shrink-only ratchets, then drain them to zero.** Record
   legacy exceptions by exact site (`file|symbol|kind`), never by a coarse total
   count that lets new violations trade places with deleted ones. Require
   `head` to be a subset of `base`, drain each baseline to zero, and delete the
   baseline file once empty so the rule stays strict permanently.
3. **Keep change types separate.** Do not mix three kinds of work in one PR:
   - **Mechanical sweep:** one pattern across many files, zero behavior change.
   - **Primitive introduction:** add a clean shared helper, tests and guard.
   - **Ownership slice:** extract or rewire a boundary, accompanied by an
     explicit list of legacy seams deleted in the same change.
4. **Apply proportionality and structural fixes.** Weigh real likelihood,
   severity and recovery cost against code and test complexity. Never leave
   data loss, corruption or security bugs unaddressed, and prefer removing an
   invalid state over adding defensive guards around it. If a guard is not worth
   a focused test, do not add it.
5. **Measure before optimizing, and preserve product feel.** Profile real
   engines (`WKWebView`, Chromium CDP, Go `pprof`, OS memory tools) before
   editing hot paths. Every optimization must keep interactive latency, scroll
   feel and visual fidelity intact; changes that trade user-visible snappiness
   for memory require explicit product sign-off.

## Transferable anti-pattern taxonomy

Each table defines the **structural signature** to watch for even in untouched
modules or other codebases, the **failure mechanism**, the **canonical
primitive**, and what is **currently guarded vs. still open**.

### A. Go concurrency, lifetimes, errors and boundaries

| Pattern and structural signature | Failure mechanism | Canonical primitive / fix | Current guard and open gap |
|---|---|---|---|
| **Detached `context.Background()` / `context.TODO()`** inside request, session, watcher or RPC methods. | Work survives shutdown, thread switch or client disconnect, leaking goroutines, file handles and DB reads. | Thread caller `ctx` or derive from an owning `workgroup.Group` / component shutdown context. | Guarded: `internal/treecheck/context_background_budget_test.go` (prod roots drained). Gap: finish draining remaining test sites. |
| **Unowned `go func(...)`** without a structured join or lifecycle owner. | Shutdown races on closed stores, panics after `t.Cleanup`, and leaked background workers. | `internal/workgroup` (`Go` / `GoNamed`) or explicit `sync.WaitGroup` joined before teardown. | Guarded: `internal/treecheck/raw_goroutine_budget_test.go` (prod roots drained). Gap: remaining legacy test goroutines. |
| **Silent error discard (`_ = ...`) and unchecked `Close()`** on files, pipes, streams or rollback paths. | Masks write/flush failures, leaves truncated files or double-closes descriptors; read-only `Close()` noise hides real write-close errors. | Return errors to the owning caller; check `Close()` on writable files (`internal/atomicfile` for atomic replaces); log or surface cleanup failures explicitly. | Guarded: `golangci-lint` (`errcheck`, `staticcheck`, `ineffassign`, `govet`) in CI (`--new-from-rev`), `internal/treecheck/raw_file_writes_test.go`. Gap: finish final `internal/app` test lint drain and promote `.golangci.yml` to whole-tree enforcement. |
| **Storage driver leakage (`database/sql`, `sql.ErrNoRows`)** imported outside the persistence package. | Couples business logic to driver internals, splits error translation and bypasses store invariants. | Expose domain sentinels (`store.ErrNotFound`) and store methods; keep `database/sql` inside `internal/store`. | Guarded: `internal/treecheck/database_sql_boundary_test.go`. Gap: none for `database/sql`; extend boundary checks to provider-internal leaks as needed. |
| **Post-construction setter bags (`Set*`) and untyped global event taps.** | Creates half-initialized objects, order-dependent startup bugs and implicit cross-package coupling. | Immutable constructor config structs (as in `triage.NewRouter(RouterConfig)`) and typed event emission (`a.emitKeyed`). | Guarded: `internal/treecheck/event_channel_spelling_test.go`, `wire_conventions_test.go`. Gap: giant `Deps` structs, remaining package-level hook `var`s and raw `os.Getenv` reads outside a typed diagnostic env package. |
| **Duplicate OS/filesystem/string helpers** re-implemented per package (0700 dirs, 0600 files, path normalization, truncation). | Subtle drift across platforms (Windows/WSL permissions, symlink handling, UTF-8 boundaries). | Consolidate into small leaf packages: `internal/appdirs` (`EnsurePrivateDir`, `ChmodSensitiveFile`), `internal/stringsx`, `internal/workspacepath`. | Guarded: `internal/treecheck/lint_passes_test.go` bans duplicate helper patterns. Gap: keep folding minor helpers (`closer`, small caches) when two callers converge. |
| **Wall-clock `time.Sleep` in tests, unjoined test handlers, and Linux `fork`/`exec` `/proc` races.** | Flaky CI under CPU contention, slow test suites, post-return `t.Logf` panics on hijacked sockets, and pre-exec zombie processes stalling adoption loops for full timeouts. | `internal/testutil/waitfor` (`Until` / `Within`), `testing/synctest` bubbles, explicit channel barriers, joined `httptest` handlers, and checking process exit state (`Z`/`X`) before `PF_FORKNOEXEC`. | Guarded: `internal/treecheck/test_sleep_budget_test.go`, `waitfor_test.go`. Gap: finish draining `internal/app/app_[r-z]*_test.go` sleeps and remaining flaky timing waits. |

### B. Go memory, SQLite and allocator health

| Pattern and structural signature | Failure mechanism | Canonical primitive / fix | Current guard and open gap |
|---|---|---|---|
| **Unbounded C-style or pure-Go slab allocator retention** (`modernc.org/memory` / SQLite scratch pools never decommitted on macOS/Linux). | Process `phys_footprint` / RSS stays permanently pinned at historical high-water mark long after heavy queries finish. | Bound global hot-byte budget, trigger Darwin `MADV_FREE_REUSABLE` / `MADV_FREE_REUSE` and Linux `MADV_DONTNEED` decommit, and run idle allocator trim (`internal/memtrim`). | Guarded: `internal/memtrim`, `internal/procrss`, soak checks (`docs/architecture/soak-rig.md`). Gap: automated CI footprint-regression gate for backend soak presets. |
| **SQLite schema and query amplification:** prefix-redundant composite indexes, `LIKE '%...%'` full scans, full-thread `ListItems`, one prepared statement per `IN (...)` list length, and replaying 180+ migrations on every fresh open. | Multiplies write I/O and cache pressure, blows up prepared-statement memory, and slows fresh DB open and test harness boot by an order of magnitude. | Drop prefix-redundant indexes, use FTS5 or two-phase indexed global search, page timeline queries, reuse normalized single-statement list queries, and bootstrap fresh DBs from generated `internal/store/schema_head.sql`. | Guarded: `internal/store/schema_index_guard_test.go`, `schema_head_test.go`. Gap: static check for unbounded `IN (...)` statement proliferation and unindexed `LIKE` scans. |
| **Unbounded in-memory caches, rings and oversized reusable parser objects** (maps without eviction, tree-sitter parsers/trees kept after a huge file). | Steady RSS growth over multi-hour sessions; one giant file leaves a permanent multi-MB allocation in a reusable pool. | Bounded weighted caches with explicit memory budgets, idle trim hooks (store, rings, caches) and immediate retirement of oversized parser/buffer objects above threshold. | Guarded: `internal/treecheck/boundedcache_budget_test.go`. Gap: verify every new cache registers both its budget and an idle-trim hook. |
| **Repeated serialization and I/O under locks** (re-marshaling the same payload per subscriber or holding `sync.Mutex` across disk/network/process calls). | Allocates garbage on hot fan-out paths and causes head-of-line stalls across unrelated threads. | Marshal once and share immutable bytes (`emitWithReplay`), snapshot under lock and perform I/O outside locks. | Guarded: code review and `-race` tests. Gap: benchmark regression checks on event fan-out and replay paths. |

### C. Frontend state, lifetimes, Svelte 5 and test isolation

| Pattern and structural signature | Failure mechanism | Canonical primitive / fix | Current guard and open gap |
|---|---|---|---|
| **Module-level mutable singletons** (`let x = ...`, module `Map`/`Set`, ad-hoc `reset*ForTest` exports) and cross-`it()` order-dependent tests. | State leaks across Vitest files under shared workers (`isolate: false`), breaks single-test reruns, and causes subtle reset bugs (such as resetting monotonic sequence tokens back to 0 so stale in-flight replies collide with new requests). | Own state in `createStore()` (`frontend/src/lib/utils/store.svelte.ts`) with `resetRegistry.reset()`, keep monotonic counters outside stores (`frontend/src/lib/utils/sequence.ts`), and write self-contained reset tests. | Guarded: `frontend/src/lib/moduleStateRatchet.test.ts` (41 load-time registries remain from 667), `testResetsPlugin.test.ts`. Gap: keep module-level singletons at zero for new stores and audit any new `onReset` hook for unresolved promises and sequence reuse. |
| **Unowned timers, event listeners, `ResizeObserver` / `MutationObserver` and `requestAnimationFrame` handles.** | Leaks closures, DOM trees and background ticks after component unmount, store reset or test end; Node tests hang on un-`unref()`'d watchdog timers. | Attach every resource to `createLifetime()` (`frontend/src/lib/utils/lifetime.ts`), use `nowMs()` for timestamps, and pass `{ unref: true }` for Node-safe watchdog timers. | Guarded: `frontend/src/lib/lifetimeRatchet.test.ts` (7 explicit entries remain from 466). Gap: keep at zero for new code. |
| **Swallowed promise rejections (`.catch(() => {})`) and floating async calls.** | Silently drops user-facing errors and leaves UI state wedged with no signal. | Propagate errors to owning state or use an explicit, named failure-reporting policy. | Guarded: `frontend/src/lib/swallowedFailures.static.test.ts` (drained 77 to 0; strictly enforced). |
| **Svelte 5 reactivity hazards:** `tick()` inside `$effect`, deep `$state` proxies over large payloads, `$effect` synchronizing derived state, `bind:this` + `$effect` instead of `{@attach}`, coarse `version++` invalidators and inline template object/closure allocations. | Triggers cascading invalidations, proxies thousands of timeline items, causes render-loop jitter and bloats signal graphs. | Use `$state.raw` for payloads (`createStore.state` rejects `Map`/`Set` at the type level), `$derived` / `$derived.by` for computed values, `{@attach}` for DOM lifecycles, and narrow reactive dependencies. | Guarded: `frontend/src/lib/svelte5Fundamentals.static.test.ts` (5 of 6 rules at 0; `coarseReactivity` drained from 162 to 98 with scope-aware binding analysis). Gap: drain remaining `coarseReactivity` entries where feasible. |
| **Layer inversions, cross-store import-time bridges and untyped `window.dispatchEvent(new CustomEvent(...))` buses.** | Creates circular module graphs, pulls lazy subsystems into the eager startup bundle and hides data flow from TypeScript. | Keep layer direction inward (`utils` -> pure, no `utils->stores`/`components`, no `transport->stores`, no `stores->components`); wire cross-store subscriptions explicitly at startup and use typed callback channels. | Guarded: `frontend/src/lib/architecture.test.ts` (layer boundaries at 0; `lib/stores` cycles ratcheted). Gap: complete `wireAppStores()` consolidation to remove remaining implicit store-to-store wiring and dead RPC/event contract drift. |
| **Mid-rAF DOM sampling and wall-clock sleeps in Vitest/Playwright.** | Reading layout inside an rAF microtask races `ResizeObserver` delivery and paint, causing intermittent geometry-jump flakes; fixed sleeps slow suites and flake under load. | Sample after paint via a `MessageChannel` task scheduled from rAF, use fake timers only outside Testing Library `waitFor`, and wait on real state predicates. | Guarded: `frontend/src/test/wallClockSleepRatchet.test.ts` (including imported sleep helpers; fake-clock advances excluded). Gap: drain remaining 119 baseline sleeps and continue E2E flake sweeps. |

### D. Frontend rendering, compositor, GPU and heap (WKWebView and Blink)

Empirical dissection on native macOS `WKWebView` (`vmmap`/`footprint`/`heap`)
and Chromium CDP (V8 heap snapshots, `LayerTree`, streaming frame traces)
showed that **compositor backing stores, per-frame streaming work and DOM/code
footprint dominate real RAM and CPU**, often dwarfing JavaScript data caches.

| Pattern and structural signature | Failure mechanism | Canonical primitive / fix | Current guard and open gap |
|---|---|---|---|
| **Growing composited scroller below WebKit's ~2048 px tiling threshold.** | Below ~2048 CSS px (`GraphicsLayerCA::requiresTiledLayer`), WebKit allocates one untiled triple-buffered `IOSurface` for the full `scrollHeight`. Every 1 to 2 line streaming append allocates a brand-new size (`7` to `18 MiB`) that `IOSurfacePool` cannot reuse, holding 14 to 16 historical sizes at once (`467.7 MiB` measured peak). | Ensure the scrolling layer crosses the tiling threshold without changing scroll geometry (for example, spiking a `>2048 px` tiled box behind `overflow: clip` + `100cqw` with width observers on the inner container) and confirm with real WKWebView `vmmap` before shipping. | Guarded: none yet (Wave 4A spike). Gap: WKWebView streaming-peak check in `ao-darwin-harness` soak verification. |
| **`Overlap` compositing cascade** from invisible `opacity: 0` overlays (`OverlayScrollbar`), unconditional `overflow-x: auto` containers (`PaneHost`), unconditional `overscroll-behavior-x` + mask headers (`PaneTitleHandle`), and `steps()` CSS animations. | Forces overlapping siblings onto separate composited layers (`22` to `35` layers instead of `~5` to `8`). In Chromium streaming traces, `Layerize` became the `#1` main-thread cost (`79.9 ms`, above `Layout` and `Paint`); in WebKit, `WebKit.GPU` `IOAccelerator` Metal pools grow proportionally (`17` to `43.3 MiB`) and `steps()` animations tick on the main thread. | Unmount or set `visibility: hidden` on idle overlays instead of `opacity: 0`, gate `overflow-x: auto` / `overscroll-behavior-x` / `mask-image` behind measured overflow attributes (`[data-pan-x-fade]`), and avoid `steps()` composited dot animations. | Guarded: `frontend/src/test/compositorSourceScan.test.ts`, `popoverSurfaceSourceScan.test.ts`, `styleInvalidation.test.ts`, `docs/architecture/frontend-scroll.md`. Gap: extend `compositorSourceScan.ts` to cover overflow scrollers, `opacity: 0` overlay layers, `:has()` anchors on dense list rows and `steps()` animations. |
| **`mask-image` on wide scrollable blocks** (overflowing Markdown tables, unwrapped code blocks, diffs). | Combines a wide composited scroll surface with a mask layer: one `3280x438` overflowing table allocated `19.9 MiB` (`3 x 6.6 MiB` triple-buffered `IOSurface`) in WKWebView (`41.89 MiB @2x` in Chromium), doubling a pane's graphics layers. | Gate `mask-image` and `overscroll-behavior-x` behind active overflow state (shipped); where backgrounds are flat, replace full-surface `mask-image` with lightweight edge overlay strips. | Guarded: `compositorSourceScan.test.ts` + `[data-pan-x-fade]` gate. Gap: automated wide-table graphics budget check. |
| **Warm-pooled GPU/WebGL2 contexts and detached `<canvas>` retainers** (`terminalWarmPool` keeping `WebglAddon` alive into idle, leaked `MediaQueryList` listener holding `CharAtlas._tmpCanvas`). | Opening Terminal once permanently added `+10` to `+12 MiB` `WebContent` and `+15` to `+32 MiB` `WebKit.GPU` (`+53` Metal regions) that did not release on collapse or shell exit. | Dispose `WebglAddon` and call `WEBGL_lose_context` immediately on collapse or page hide; audit third-party addons for `MediaQueryList`/global listener retention and clear auxiliary caches (such as Mermaid SVGs and closed `LazyOverlay` DOM) when hidden. | Guarded: none yet (Wave 4B). Gap: CDP/WKWebView open-then-close retention check for heavy surfaces (Terminal, Review/Diff, Mermaid). |
| **Non-ASCII characters or UTF-8 BOMs inside emitted JS bundles.** | Even a single non-ASCII punctuation glyph or `U+FEFF` BOM forces both V8 and JSC to store the entire multi-MB script source as 2-byte UTF-16 (`ExternalStringData` 2.00x disk size), wasting `+3.65 MiB` permanent dirty RAM at boot. | Configure the bundler to emit ASCII-only escaped JS (`\uXXXX`) and strip BOMs. | Guarded: none yet (Wave 4C). Gap: build-output assertion checking that emitted JS chunks are pure 7-bit ASCII. |
| **Eager startup bundle creep and compiled-code bloat** (static imports of lazy features like `reviewPane.svelte.ts` or monolithic generated `models.ts` pulled into the boot graph). | V8/JSC compiled code, bytecode and shapes scale at roughly `3.5` to `4.5 MiB` RAM per `1 MB` of eager JS (`14.55 MiB`, or `60.9%` of V8 heap, at boot). | Lazy-import heavy feature stores behind interaction boundaries, split generated model definitions, and keep eager assets inside a tight byte ceiling. | Guarded: `frontend/src/test/eagerBudget.test.ts` (`frontend/scripts/eagerBudget.json`). Gap: lower the budget band as eager imports are split out, and check static imports from startup stores to lazy subsystems. |
| **Unbounded or overly large hidden DOM caches and dense unvirtualized lists** (`htmlFragmentCache` retaining 14,082 detached DOM nodes / `72%` of Blink DOM with `28 KB` string keys; 3-component icon wrappers; 30-row unvirtualized `ActivityRun` clips; desktop-hidden mobile sidebar controls). | Inflates DOM node count, Svelte signal count (`~9,000` signals) and mount latency on thread switch. | Key fragment caches by compact hashes with strict node/byte caps, collapse wrapper chains to 1 component, omit controls hidden on the active platform, and window expanded activity runs to the visible clip. | Guarded: `ChatMarkdown.domBudget.test.ts` (partial). Gap: global DOM-node and detached-fragment budget assertions in browser soak checks (Wave 4D). |
| **Idle-trim starvation and per-frame streaming allocations** (idle timer reset by `pointermove` and active streams; full-window string copies per reveal frame in `liveText.ts` and `payloadExpansion.svelte.ts`; `document.body` `MutationObserver` waking on every streaming tick). | Caches stay pinned at worst-case active caps (`~170 MiB` combined) during busy sessions; thinking streams allocate `1` to `3 MB/s` of short-lived strings and wake ambient observers every frame. | Add a max-wait periodic cache trim that runs even under sustained streaming, replace full-string copies with chunked appends, and scope `MutationObserver` to the specific container that needs it. | Guarded: `frontend/src/lib/utils/weightedLruCache.test.ts`, `timelineMemoryDiagnostics.test.ts`. Gap: per-frame allocation and sustained-streaming trim regression tests (Waves 4B and 4D). |

## Campaign state snapshot

Snapshot as of `main` commit `d2539e241`.

### Completed and locked on `main`

- **Structural refactor and anti-entropy (74 consecutive green PRs):**
  - Go primitives and boundaries: `internal/workgroup`, `internal/testutil/waitfor`, `internal/stringsx`, `internal/appdirs` (`EnsurePrivateDir`, `ChmodSensitiveFile`), `internal/workspacepath`, `store.ErrNotFound` + `DatabaseSQLBoundary`, `triage.NewRouter(RouterConfig)`, `a.emitKeyed`, and the former `codexghost` package folded into `internal/provider/codex`.
  - Go drains: `context.Background` `529 -> 101` (-81%, prod roots 0); raw `go func` `334 -> 54` (-84%, prod roots 0); test `time.Sleep` `935 -> ~337` (`app_[a-q]` `147 -> 16`); `golangci-lint` drained to 0 in `cmd/**` and `internal/[a-l]`.
  - Frontend drains: `swallowedFailures` `77 -> 0` (strict); `svelte5Fundamentals` `553 -> 99` (5 of 6 rules at 0); `lifetimeRatchet` `466 -> 7` (-98.5%); `moduleStateRatchet` `667 -> 42` (-93.7%, load-time registries only); layer boundaries `utils->{stores,components}`, `transport->stores`, `stores->components` locked at 0; 4 duplicate helper families locked in `sharedHelpers.static.test.ts`; 25 cross-`it` reset test pairs made self-contained; `wallClockSleepRatchet` installed (73 sleeps drained).
  - Build, test and CI speedups: `noremote` trimmed `89 -> 36` packages; in-memory git repo templates; scratch test DB pools; generated `schema_head.sql` (32x faster fresh DB open, 7x faster harness boot); Vitest shared worker (`isolate: false` + module cache); per-language PR CodeQL scoping + 10-shard LPT Playwright rebalance.
  - Workflow and MCP ergonomics: stable MCP server hashes, same-phase `human:` self-loops, `ActivityRail` live workflow visibility, MCP computer/project slug resolution with side-by-side errors, and `run_steer` V1 for live mid-turn steering (Codex and Agy).
- **Performance and memory tracks shipped on `main`:**
  - `M0`: macOS `phys_footprint` and backend memory gauges in harness (`internal/procrss`).
  - `M1b`: single prepared statement per list length and in-place SQLite store idle trim (`#559`).
  - `M2`: backend idle memory release (`internal/memtrim`) and C-heap release across parse paths (`#557`); Darwin `MADV_FREE_REUSABLE`/`MADV_FREE_REUSE` in `modernc.org/memory` (`#544`); Darwin `NSUndoManager` 200-group cap (`#550`).
  - `M3b` + `#581`: free WebKit leaked `pan-x` blocks, drop row-plane backing, install `compositorSourceScan`, and gate `pan-x` `mask-image` + `overscroll-behavior-x` behind `[data-pan-x-fade]` overflow state (`#565`, `#581`).
  - `M5a` + `M7b`: settle streaming reveals while hidden, passive idle cache trim on every platform, trim modes, unattended idle trim, honest cache weights, and heavy-pool bounds (`#547`, `#554`, `#569`).
  - `M6a` + `M6b` + `#583`: idle trims for store/rings/caches, retire oversized tree-sitter objects, bound `modernc-memory` global hot budget, idle allocator trim, two-phase global search, and fix idle memory release firing + single-pass store trim (`#573`, `#576`, `#583`).
  - `C.4b`: v184 redundant SQLite index cleanup, `schema_index_guard_test.go`, narrow rollback query, and `emitWithReplay` JSON reuse (`#535`).

### In flight and remaining queue

- **Refactor queue:**
  - Finish `golangci-lint` backlog (`internal/[m-z]`, root `package main`, `internal/app`) and promote `.golangci.yml` from `--new-from-rev` to whole-tree enforcement.
  - `wireAppStores()` startup wiring consolidation and dead Go-to-frontend RPC/EventBus contract ratchet (`C.4c`).
  - Finish `internal/app/app_[r-z]*_test.go` sleep drain (`D.1k-B`), E2E shared `pairedHarnessWorker` speedup, and remaining flaky-test sweeps.
  - Cross-language generated constants/events (`B.3`), provider capability cleanup, giant `Deps`/hook `var`/`os.Getenv` cleanup (`B.4b-2`), `internal/app` leaf service decomposition (`3.1`), root `main_*.go` declutter, and a recurring `anti-entropy-gc` workflow (Phase 4).
- **Performance and memory Tier 1 queue (zero UX regression):**
  - **Wave 4A (Compositor and graphics floor):** spike and fix the `467.7 MiB` short-thread untiled `IOSurface` peak on real WKWebView; break the `Overlap` cascade (`OverlayScrollbar`, `PaneHost`, `PaneTitleHandle`, status dots) to cut `Layerize` CPU and layer count; spike edge-overlay strips for flat-background wide tables.
  - **Wave 4B (Heavy-surface retention and trim):** dispose Terminal `WebglAddon` + `WEBGL_lose_context` on collapse/hide and fix `CharAtlas` detached `<canvas>`/`MediaQueryList` retention; fix Review/Diff `+14.8 MiB` post-close retention; clear Mermaid SVG cache on hidden and shed closed `LazyOverlay` DOM; add max-wait periodic trim during sustained streaming.
  - **Wave 4C (Bundle and boot floor):** emit ASCII-escaped (`\uXXXX`) JS bundles (`-3.65 MiB` UTF-16 savings); lazy-load `reviewPane.svelte.ts` and split eager `models.ts`.
  - **Wave 4D (DOM density and streaming CPU):** tighten/hash-key `htmlFragmentCache`; eliminate per-frame thinking copies (`liveText.ts`, `payloadExpansion.svelte.ts`) and narrow `ambientTicker`'s `MutationObserver`; collapse icon wrapper chains (`3 -> 1`), flatten `ThreadRow.svelte`, and window expanded `ActivityRun` clips.
- **Explicitly rejected (do not re-propose without new product direction):**
  - **Dormant off-screen panes** on the horizontal pane strip (rejected to keep horizontal scrolling instant with zero blank frame).
  - **Dynamic `overflow-y: hidden -> auto` de-promotion** of settled nested scrollers on pointer/focus (rejected due to trackpad first-wheel leak risk).

## Ongoing maintenance process

Keeping entropy, CPU and RAM low after a campaign finishes requires lightweight
habits wired into every change:

1. **Escaped-bug to ratchet loop.** Whenever a bug, flake or memory regression
   reaches review, CI or dogfooding, classify whether it belongs to a reusable
   structural class. If yes, add or tighten a static scan, ratchet or budget
   test in `internal/treecheck/` or `frontend/src/test/` alongside the fix so
   the whole class is permanently blocked.
2. **Mutation-prove every new guard and test.** Before pushing a new static
   scanner, budget check or regression test, temporarily revert the production
   fix (or inject a violating fixture), confirm the new check fails for the
   expected reason, and restore. For static AST scanners, explicitly test
   shadowed bindings, cross-file helper calls and fake-vs-real clock paths.
3. **Run an independent adversarial review pass before merge.** Review each
   non-trivial change from a separate context with two explicit lenses:
   - *Correctness and edge cases:* cancellation, partial failure, reset/retry
     collisions, platform differences (macOS, Linux, Windows/WSL, WKWebView vs
     Chromium).
   - *Proportionality:* reject speculative state machines or guards whose
     risk does not justify their code and test surface; fix every real defect
     at its owning layer.
4. **Profile real runtimes before and after perf/memory work.** Never infer
   GPU, compositor or allocator behavior from unit tests or Happy DOM alone:
   - **macOS `WKWebView`:** run `bin/ao-darwin-harness` (non-activating
     background mode) with `vmmap -summary`, `vmmap -w`, `footprint -p`, and
     `heap -s` on `WebContent` and `WebKit.GPU` (and `notifyutil -p
     org.WebKit.lowMemory` only as an isolated floor probe, never shipped).
   - **Chromium / V8 / Blink:** capture CDP heap snapshots, `LayerTree` dumps
     and streaming performance traces (`Layerize`, `Layout`, `Paint`) and
     reconcile against in-app `__aoMemoryReport` gauges.
   - **Go backend:** profile with `go tool pprof` and soak runs (`make
     soak-check`, `docs/architecture/soak-rig.md`), verifying both Go heap and
     native/`modernc.org/memory` RSS return toward baseline after idle.
5. **Protect test and CI speed as a first-class invariant.** Fast feedback is
   what makes small, well-tested PRs practical. Keep tests deterministic (no
   wall-clock sleeps, no cross-test shared mutable state), keep CI path-scoped
   (`scripts/ci-suites.mjs`) and shard-balanced, and fix flaky tests by
   reproducing them under constrained scheduling (`taskset -c 0`,
   `GOMAXPROCS=1`, `-race`, `-shuffle=on`, gates/fake clocks) rather than
   retrying blindly.
6. **Schedule continuous garbage collection.** Run a periodic audit (or
   workflow) to check remaining ratchet baselines, eager bundle budgets,
   `golangci-lint` debt, skipped/flaky tests and soak footprints so gradual
   drift is paid down in small slices instead of accumulating into another
   multi-week campaign.
