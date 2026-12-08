import { defineConfig } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import tailwindcss from "@tailwindcss/vite";
import { resolve } from "node:path";
import { PAGE_VERSION_GLOBAL, buildReleaseVersion, bundleIdPlugin } from "./scripts/bundleId.ts";

// Phase B aliases @wailsio/runtime to the local transport shim. The shim
// exposes the same surface the generated bindings depend on (Call.ByID,
// CancellablePromise, Create.* factories, Events.On) but routes
// every call through the WebSocket transport in /internal/transport.
// Generated bindings remain byte-identical — this alias is the only
// change at the build layer required to swap Wails native IPC for the
// localhost WS server.
const transportShim = resolve(import.meta.dirname, "src/lib/transport/runtime.ts");

// This build's release, computed once: the page reads it as its own version
// (src/lib/pageVersion.ts) and `bundleIdPlugin` stamps the same value into
// `bundle-release.json`, which is what a computer's hello reports.
const pageVersion = buildReleaseVersion(resolve(import.meta.dirname, "package.json"));

export default defineConfig({
  resolve: {
    alias: {
      "@wailsio/runtime": transportShim,
    },
  },

  define: {
    [PAGE_VERSION_GLOBAL]: JSON.stringify(pageVersion),
  },

  // `configFile: false`: there is no `svelte.config.js`. The only one this
  // project ever had suppressed compiler warnings from `vendor/`, and that
  // tree is first-party `src/` code now — every warning in it is ours to
  // fix. Stating the absence keeps the plugin from logging a "no Svelte
  // config found" line on every build, test and dev start.
  // `bundleIdPlugin` is build-only and stamps `dist/bundle-id.txt` with
  // the same content id `internal/bundle` computes over the same tree.
  // It is what lets a phone running the bundle its APK shipped with
  // recognise that id in a hello and decline to download itself
  // (`scripts/bundleId.ts` argues both halves).
  plugins: [tailwindcss(), svelte({ configFile: false }), bundleIdPlugin(pageVersion)],
  server: {
    watch: {
      // The dev server only runs for a harness serving working-tree
      // assets (`ao-harness up --dev-assets`); the app itself embeds a
      // built bundle. `.claude/worktrees/agent-*/` and `.playwright-mcp/`
      // live above this config's project root (frontend/), so the
      // chokidar watcher should not see them anyway. The ignore is
      // pinned so a future root or fs.allow change cannot pull thousands
      // of worktree files into the watcher and crash the server.
      ignored: ['**/.claude/**', '**/.playwright-mcp/**'],
    },
  },
  build: {
    // Production builds ship without sourcemaps. Vite 8 already defaults
    // to false; pinned explicitly so a future default flip can't leak the
    // source map into a shipped binary.
    //
    // AO_SOURCEMAP=1 is the perf-investigation escape hatch: 'hidden'
    // emits `assets/*.js.map` beside the bundles with NO sourceMappingURL
    // comment, so the served JS is byte-identical and DevTools stays
    // unaware — only the perfprobe scripts fetch the maps to resolve
    // profile frames to real file:line (`scripts/perfprobe/lib/
    // sourcemap.mjs`). Never set it for a release build: the maps get
    // embedded into the binary's assets like any other dist file.
    sourcemap: process.env.AO_SOURCEMAP === '1' ? 'hidden' : false,
    // Font files stay separate assets. Inlined into the stylesheet they
    // become render-blocking base64, and every face is paid for even though
    // a browser fetches a `unicode-range` subset only when the page draws
    // one of its characters.
    assetsInlineLimit: (file) => (/\.woff2?$/.test(file) ? false : undefined),
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            {
              name: "svelte-vendor",
              test: /node_modules\/(svelte|esm-env)\//,
            },
            {
              name: "terminal-vendor",
              test: /node_modules\/(@xterm)\//,
            },
            {
              name: "ui-vendor",
              test: /node_modules\/@lucide\/svelte\//,
            },
            // Transport shim is small but every chat surface imports
            // through it (the @wailsio/runtime alias). Keep it in its
            // own chunk so a future change to the transport doesn't
            // bust the ui-vendor cache for unrelated upgrades.
            {
              name: "transport-vendor",
              test: /src\/lib\/transport\//,
            },
            // The markdown renderer is a sizeable amount of code
            // (Streamdown core + the absorbed marked lexer + element
            // renderers + token utilities) and only the chat surface
            // uses it. Splitting it off keeps the main `index.js`
            // bundle from ballooning on initial load and means upgrades
            // don't bust unrelated chunks.
            //
            // `src/lib/markdown/` is first-party source (the tree used
            // to be a vendored package plus the `marked` dependency; see
            // its LICENSE), so the alternation matches the in-repo path
            // and the one node_modules half it still pulls in. The
            // `src/` alternative deliberately requires the trailing
            // slash so `markdown/` matches the directory, never a
            // sibling file. Verify against `dist/assets` after any
            // edit here: a regex that matches nothing fails silently by
            // folding ~153KB into the entry chunk.
            {
              name: "markdown-vendor",
              test: /(?:node_modules\/idiomorph|src\/lib\/markdown)\//,
            },
          ],
        },
      },
    },
  },
});
