# frontend/

Svelte 5 with runes, TypeScript, Vite 8, and Tailwind CSS 4. The root
`package.json` forwards frontend commands here.

Use `pnpm run check:file <file.ts> ...` while editing plain TypeScript. It does
not check `.svelte` files or component props. Before completion run
`pnpm run check`, `pnpm run build`, the relevant Vitest project, and the
Playwright specs that cover the changed behavior (root Validation). There is no
repository formatter; preserve the surrounding style.

Run the tests a change can affect with `../bin/ao-netns pnpm run test:affected
<base>` (the unit projects) and `../bin/ao-netns pnpm run test:browser:affected
<base>` (the browser projects), where `<base>` is the branch the change goes
into, such as `origin/main`. They run `vitest --changed <base>`, or the
projects whole when the diff removes a file a test reads
(`scripts/vitest-changed.mjs`).

## Navigation

Area guides own the contracts for
[`stores/`](src/lib/stores/AGENTS.md),
[`transport/`](src/lib/transport/AGENTS.md),
[`markdown/`](src/lib/markdown/AGENTS.md), and the guided component directories
under `src/lib/components/`.

`src/lib/native/` owns native capability implementations and bridges and is
documented by [`mobile/AGENTS.md`](../mobile/AGENTS.md). Components and transport
code may select behavior through those capability seams; keep platform API calls
inside `native/`. Layout is independent of the shell and responds to the viewport
through `stores/layoutMode.svelte.ts`.

## Component and state boundaries

- Imports point down the layers: `components/` → `stores/` → `transport/`.
  `transport/` imports neither `stores/` nor `components/` and has no import
  cycle; `stores/` does not import `components/`. A store that needs DOM work
  takes it as a hook from the component that owns it (`BuiltinCommandHooks`,
  `setWarmTerminalEvictor`). `utils/` imports neither `stores/` nor
  `components/`: a util takes a store's value as an argument or an
  installed reader, and a module that reads or changes store state lives in
  `stores/`. The modules on an import cycle inside `stores/` are frozen and
  only shrink. `src/lib/architecture.test.ts` enforces all of it, type-only
  imports included.
- Reuse the primitives in `components/primitives/` for menus, popovers,
  dropdowns, drawers, and modals. `utils/popoverOwnership.ts` defines shared
  ownership and clipping behavior.
- `components/composer/ComposerInputSurface.svelte` is the shared editing core
  for the main composer and message editing.
- `components/panes/` is the only layer that mounts layout items as panes.
- Put state that outlives a component in the store for the entity it describes.
  Components derive from stores rather than maintaining consumer-keyed copies.
- What a provider can do, and the settings keys and labels that come with
  it, is declared in `providers/catalog.ts`. Code outside `providers/` asks
  the catalog instead of comparing provider ids;
  `src/lib/providers/providerBranches.static.test.ts` freezes the provider
  protocol sites that remain.
- Workspace actions use `pane.workspace` and the constructors in
  `utils/workspaceKey.ts`. Do not construct `WorkspaceRef` values at call sites.
- Keep heavy transcript payloads lazy and bounded to the visible window.
- Call generated bindings through `stores/bindings.ts`. Components do not
  subscribe directly to runtime events.
- A paired computer may run an older release. A call it may lack, or whose
  result it answers as `null`, is decided once in `stores/bindings.ts`
  (`stores/olderComputer.ts`): an action goes through the method that release
  has, a read of a feature it lacks answers empty. A settings key it lacks is
  one its settings answer does not name (`computerHasSetting` in
  `stores/settings.svelte.ts`): nothing writes that key there, and a page for
  it shows `SettingsOlderComputer` instead of its editors. Device-tier
  preference mirroring uses `SyncDeviceSettings`, which skips unknown or
  invalid keys per computer instead of rejecting sibling keys. Tests answer as
  v0.0.19 with `test/helpers/olderComputer.ts`. Any other call it lacks, or
  whose arguments it cannot read, fails with a message that already says
  which computer refused, what the page knows about the two versions, and
  what to do ([RPC failures](../docs/architecture/transport.md#rpc-failures));
  a surface shows that error as it is and never words the code itself. A
  fallback that cannot do the action throws the refusal it was given, with
  `withNote` for what the feature adds.

## Compact layout

Compact mode is selected by viewport and coarse pointer, not by device or run
mode. Every component must work in desktop and compact layouts.

- The sidebar and pane strip remain mounted as two screens. Do not set
  descendants to `visibility: visible`; clear an override so inherited hidden
  state remains effective.
- Compact navigation preserves pane and timeline state. Reveal through the
  layout store instead of remounting surfaces.
- Use the shared long-press context-menu bridge and shared menu primitives. Do
  not add component-specific long-press handlers.
- Popovers and context menus stay anchored under compact: at the trigger, or
  at the pressed point. There is no bottom-sheet mode. A picker opened while
  its trigger is hidden (the toolbar roll-up) is given the visible button as
  its anchor through the picker registry.
- Android Back dismisses surfaces through `native/lifecycle.ts`, which runs
  the ladder in `stores/stepBack.ts`. Only commands marked `dismissesSurface`
  may run from that path.
- Tailwind emits `hover:` and `group-hover:` inside `@media (hover: hover)`,
  so a control revealed only on hover never appears on a touch screen. Any
  hover-revealed action carries `compact:opacity-100` (and
  `compact:pointer-events-auto` when hidden that way) or has a menu row.
- Shared primitives carry the compact hit-target size (`IconButton`, `Button`,
  `chipClasses`, `TranscriptDisclosureHeader`, `headerSegmentClasses`,
  `triggerClasses`, `activityRailClasses`, `settings/styles.ts`). Size a
  control there, not per call site. Text controls take `compact:select-none`
  so a long press opens the menu instead of selecting the label.
- A keyboard command that acts on a pane acts on
  `stores/panes.svelte#paneCommandTarget` and gates on `noPaneTarget`:
  compact keeps focus on a pane the list screen, or another shown pane,
  covers, so focus alone can name a pane the screen hides. A key handler
  on the window acts for a pane only while the person sees it
  (`stores/paneLayout.svelte#isPaneOnScreen`).
- A browser's Back runs the same ladder through the history sentinel in
  `stores/compactHistoryBack.svelte.ts`. "Away from root" is the layout
  store's screen plus the airspace registry; do not add a second surface list.

## Rendering and diagnostics

Raw backend content remains canonical; render Markdown, ANSI, paths, code, and
diagrams as viewport-local projections.

A toast or pane error built from a caught error passes that error
(`addErrorToast`, `setGeneralError(message, err)`, `setPaneError`) so the
surface can show its details and copy a report with the backend log
([RPC failures](../docs/architecture/transport.md#rpc-failures)).

Wrap new top-level regions in `shared/RenderBoundary.svelte`. Report production
errors through `reportFrontendDiagnostic`; console-only errors are invisible in
normal builds. Run a user action whose failure must toast with
`stores/reportedAction.ts#reportedAction`, background work with
`backgroundAction`, and drop an expected failure for a named reason with
`utils/ignoreFailure.ts`; `lib/swallowedFailures.static.test.ts` refuses
new empty catch clauses and do-nothing rejection handlers. Clipboard failures
go through `utils/clipboard.ts#reportCopyFailure`. Diagnostic messages stay stable, and
details must exclude message payloads, copied content, credentials, and RPC
bodies.

Use semantic theme tokens registered in `lib/theme/tokenRegistry.ts`. Do not
introduce raw palette utilities, color literals outside the theme layer, or
per-token root style writes. Theme architecture is documented in
[`theme-system.md`](../docs/architecture/theme-system.md).

## Performance-sensitive rules

- Do not author conditional layer promotion or content transforms to repair
  scrolling. `.pane-scroll-surface` is the sole `will-change: scroll-position`
  exception.
- Standing indicators use `primitives/SteppedSpinner.svelte` or another stepped
  animation. Avoid continuously interpolated ambient motion.
- Use `utils/refreshScheduler.ts` for event-driven refresh so sustained event
  streams cannot defer work forever.
- Listeners, timers and observers belong to a `utils/lifetime.ts#createLifetime`;
  one that lasts the page is created by a function the app calls at startup
  (as in `stores/idleMemoryTrim.ts#startIdleMemoryTrim`), never at module
  load. Elapsed time reads `utils/clock.ts#nowMs`.
  `src/lib/lifetimeRatchet.test.ts` freezes the remaining unowned sites.
- Reactivity tracks what changed: no version counters or bare reads (a
  `void x;` or `x;` statement kept only to subscribe), no local state copied
  in from an effect, no `bind:this` element read in an effect, no allocation
  in markup, and arrays in `$state.raw`. Local state that resets when a key
  changes and takes local edits is a writable derived that names its key:
  `let draft = $derived.by(() => (void key, ''))`. An effect that returns a
  cleanup, starts work or measures the DOM may record that work in local
  state, and an effect may clamp or prune a value from its own value, which a
  derived would restore once its inputs grow back.
  `src/lib/svelte5Fundamentals.static.test.ts` freezes the remaining sites and
  prints the fix for a new one; oxlint bans the Svelte 4 APIs.
- Lazy feature surfaces must keep a stable dynamic-import promise.
  `src/lib/architecture.test.ts` (Rules 4d and 4e) fails an `import()` of a
  module the startup graph already loads and a startup import of a lazy
  package. A production build fails when its startup assets leave the byte
  band in `scripts/eagerBudget.json` (`scripts/eagerBudget.ts`).
- Key global CSS selectors on a class, id, element, or attribute. Avoid
  featureless selector compounds that broaden style invalidation.
- Keep WebKit style and animation caches bounded: start Web Animations via
  `utils/releaseAnimation.ts#animateAndRelease` (never direct `.animate()`,
  `new Animation`, or `new KeyframeEffect`), apply same-document
  `mask-image: url(#...)` via shared stylesheet classes (`utils/maskSprite.ts`
  or the `@lucide/svelte` patch), avoid inline CSS custom properties (`--*`)
  across `frontend/src/` (shrink-only; use static classes or bounded shared
  stylesheets like `utils/composerHeightClass.ts`), and avoid `style:`
  directives on hot pane, timeline, and virtualizer surfaces (use static
  classes or a single `style="..."` attribute). `src/lib/architecture.test.ts`
  enforces all four rules.
- Random identifiers come from `utils/randomId.ts`; plain HTTP remote clients
  cannot rely on `crypto.randomUUID`.
- Build sends with `utils/sendOptions.ts#buildSendOptions` so retries retain one
  idempotency identity.

Scroll and timeline motion are specified in
[`frontend-scroll.md`](../docs/architecture/frontend-scroll.md). Run-map motion
has its separate contract in
[`workflow-run-map.md`](../docs/architecture/workflow-run-map.md).

## Tests and dependencies

Add component tests for rendered behavior and focused unit tests for extracted
logic. Stateful APIs need transition coverage, including repeated attach and
detach. Browser-only geometry, focus, and scroll behavior belongs in the browser
project.

A browser-project run that stops reporting ends with a `stalled-page
watchdog` error naming the silent file, or saying no file was running
(`src/test/stalledPageWatchdog.ts`); `pnpm run check:stall-watchdog` checks
the watchdog against blocked and live pages.

Files in the `unit` Vitest project share a worker process, and files in the
`browser` project share a page; each evaluates an app module once, so
module state outlives a file. Between files the body,
listeners, timers and Vitest's stubs are reset (`src/test/sharedWorker.ts`,
`src/test/browserFiles.ts`; `pnpm run check:browser-files` checks the
page's). A test must restore every global and prototype method it changes;
prefer `vi.stubGlobal`. `src/test/sharedGlobals.ts` fails a file
that leaves one replaced, and `src/test/sharedWorker.ts` fails a unit file
whose dynamic import is still in flight 10 s after its last test or
rejects after it: await what a test starts. A helper module that registers
test hooks exports a function its test files call; the test transform
refuses one that calls a hook at its top level
(`src/test/config/testResetsPlugin.ts`). Files that use
`vi.mock`, `vi.doMock`, `vi.unmock` or `vi.resetModules` run in
`unit-isolated` or `browser-isolated`, a fresh context per file; the list is
frozen (`src/test/config/isolatedFiles.json`), so a new test replaces a
module through a seam it owns. Every test file runs in Svelte's legacy mode,
as the app's bundle does (`src/test/setup.ts`).

Declare module state through `utils/store.svelte.ts#createStore` (cells,
collections, `onReset`, `lifetime`) bound as `const store = createStore()`
at module top level: it resets itself after every test, and the test
transform refuses any other module-load store. A factory taking a store
(`createX(store)`) gives a unit test an isolated instance on
`test/helpers/testStore.ts`. A test that needs a reset mid-test uses that
instance's `store.reset()`; a test that only cleared state between tests
drops the call; product behavior goes through the module's own clear API.
`src/lib/moduleStateRatchet.test.ts` freezes the store modules' remaining
unowned state. A registration one module makes into another (a listener,
observer, source or bridge) is its `wire…` export over `store.wiring`:
`stores/wireAppStores.ts` installs every startup store's at boot, and a
module outside the startup graph (a lazy chunk, or a component module the
stores layer cannot import) installs its own as it loads. A module that
takes registrations holds them in `store.registry` / `store.registryCell`,
each released by its owner. The reset between tests releases the wiring,
clears the registries and installs the wiring again, so a test sees the
app's boot wiring; a mid-test restart of some modules (`store.restart`,
`resetRegistry.resetModules`) keeps both. `src/lib/architecture.test.ts`
checks which modules go where. A legacy export named `reset…ForTest` or `clear…ForTest` that
takes no argument still runs by name; `src/test/config/testResets.ts` owns
the order and the steps that take arguments. Tests read
repository files through imports (`?raw`, JSON, `import.meta.glob`), never
`node:fs`, so `vitest --changed` selects them; oxlint enforces it.

A unit test never waits on the wall clock. Pass a product timer on a fake clock
(fake only the timers the code uses, beside real ones it needs), or wait for the
condition; read the product's constant rather than repeating its value.
`src/test/wallClockSleepRatchet.test.ts` freezes the sleeps that remain.
A child process goes through `runNodeWorkload`. Randomized tests take their
generator, seed count and loop from `src/test/helpers/seededRandom.ts`. A
browser test whose assertion is not per painted frame drives the streaming
reveal with `revealWithoutWaitingForFrames` (`src/test/helpers/browserFrames.ts`).

Preserve unlisted exports when mocking shared modules with `importOriginal`.
Prefer binding mocks over mocking through `.svelte.ts` import boundaries. A
call to a binding with no mock fails the test that made it, even when the code
under test catches the failure. A load that a surface or store starts with no
user action gets a default in `src/test/mocks/bindings-app.ts` that answers as
the Go side does for a backend with nothing recorded. The test answers what its
own action calls. A test that needs a binding absent installs a mock that
rejects with the backend's error.

`dependencies` lists every package the production build loads: what the
bundle imports, Vite, its plugins and the shared tsconfig. `devDependencies`
lists test, lint and type-check tooling only. A release can be built with
only `dependencies` installed (`pnpm install --prod`), so a builder that
mirrors and scans its inputs skips the rest; `make frontend-build-prod-deps`
fails when the build needs a `devDependencies` package to load, or leaves one
of the packages `devDependencies` names installed.

Do not edit `node_modules`. Temporary fixes for active dependencies live in
versioned pnpm patches (documented in [`patches/README.md`](patches/README.md));
adopted dormant code lives under `src/` with its license.
The first-party streaming Markdown pipeline is documented in
[`src/lib/markdown/AGENTS.md`](src/lib/markdown/AGENTS.md).
