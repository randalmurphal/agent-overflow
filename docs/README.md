# Documentation

Use the task index below to find the relevant architecture, specification or
reference. Read the closest area guide for local instructions; follow its links
when the named task applies.

## Start here

- Installation, first conversation, Android and browser access: [README](../README.md).
- Project layout and essential engineering rules: [root guide](../AGENTS.md).
- Setup, builds, bootstrap and packaging: [Development](architecture/development.md).
- Code organization, asynchronous tests or persistence conventions:
  [Engineering conventions](architecture/conventions.md).
- A change spanning several areas: [Invariants](architecture/invariants.md)
  and the relevant recipe in [How-to](architecture/how-to.md).
- Intentional product behavior: the owning spec or [Product decisions](decisions.md).
- Editing guides, docs or comments: [Documentation maintenance](architecture/documentation.md).

## Architecture

How the app works today. Under [`architecture/`](architecture/).

### Core reference

| File | 1-line summary |
|---|---|
| [`conventions.md`](architecture/conventions.md) | Code organization, errors, resource ownership, tests, SQL and performance. |
| [`documentation.md`](architecture/documentation.md) | Placement, usefulness, style and maintenance of guides, docs and code comments. |
| [`development.md`](architecture/development.md) | Setup, generated artifacts, bootstrap, packaging and validation environments. |
| [`invariants.md`](architecture/invariants.md) | Routes cross-area changes to their current contracts. |
| [`how-to.md`](architecture/how-to.md) | Routes common cross-area changes to their implementation guides. |
| [`adrs/`](architecture/adrs/) | Architecture Decision Records. One file per load-bearing choice. |
| [`refactoring-principles.md`](architecture/refactoring-principles.md) | The five rules a behavior-preserving refactor follows. |
| [`codebase-health-playbook.md`](architecture/codebase-health-playbook.md) | Anti-entropy, performance and memory patterns, automated guards, campaign baseline and maintenance process. |
| [`data-flow.md`](architecture/data-flow.md) | How provider output becomes visible state. Pipeline diagram. |
| [`schema.md`](architecture/schema.md) | SQLite table families, constraints and indexes. |
| [`sqlite-store.md`](architecture/sqlite-store.md) | Connections, migrations, snapshot restore, history revisions and query contracts. |
| [`triage-routing.md`](architecture/triage-routing.md) | Routing table: every `EventKind` → handler → destination. |
| [`turn-lifecycle.md`](architecture/turn-lifecycle.md) | The three-lifecycle mental model (tool / task / turn). Read before touching provider, triage, or any turn-state UI. |
| [`user-message-ordering.md`](architecture/user-message-ordering.md) | Send identity, backend admission, frozen confirmation placement, and recovery without moving prompts below their responses. |
| [`root-decomposition.md`](architecture/root-decomposition.md) | Current application composition, ownership and Wails wire compatibility. |
| [`app-agent-coordination.md`](architecture/app-agent-coordination.md) | App-layer agent request settlement, rest assessment, wake give-back, and local/remote worker prompt routing. |
| [`session-runtime-extraction.md`](architecture/session-runtime-extraction.md) | The `sessionruntime.Manager` transaction boundary and the atomic invariants that keep the session registry under one lock. Implemented. |
| [`provider-account-manager-extraction.md`](architecture/provider-account-manager-extraction.md) | The provider-account Manager extraction and the Wails methods it keeps wire-compatible. |
| [`observability.md`](architecture/observability.md) | OpenTelemetry + per-thread NDJSON event log. |
| [`transport.md`](architecture/transport.md) | Wire mechanism deep-dives: port pinning, the gap marker, scoped-token routes, coalescing, keepalive. |
| [`forge-transport.md`](architecture/forge-transport.md) | Direct HTTPS to GitHub and GitLab with the user's `gh`/`glab` token: credential holder, hosts, typed errors, rate-limit gates, ETag and Range, the HTTP fake, the merged-PR worktree cleanup's reads. |
| [`tracker-clients.md`](architecture/tracker-clients.md) | The typed Jira, Tempo and Linear clients under the Issues pane: the HTTP transport's credential, replay, redirect and rate-gate rules, typed errors, the ADF converter, and what each client's calls promise. |
| [`tracker-backend.md`](architecture/tracker-backend.md) | What sits on the tracker clients, built below the app layer: the tracker-neutral model and providers, connections and key files, the mirror tables and their classification, sync, write outcomes, methods and events, and what agent tools need. |
| [`release-candidates.md`](architecture/release-candidates.md) | Build and test an untagged production candidate, then publish its exact saved bytes. |
| [`release-upgrade-check.md`](architecture/release-upgrade-check.md) | The candidate migrates a large previous-release database through the launcher's update path and boots on it. |
| [`remote-access-setup.md`](architecture/remote-access-setup.md) | Mac-to-Android setup: Tailscale, APK installation, pairing, release signing, and troubleshooting. |
| [`remote-commands.md`](architecture/remote-commands.md) | Explicit peer access, durable remote commands, connection recovery, and ownership. |
| [`file-previews.md`](architecture/file-previews.md) | Generated HTML on its owning computer: relative assets, independent origins, authorization, browser trust and lifetime. |
| [`session-renewal.md`](architecture/session-renewal.md) | Recoverable renewal, saved successors, legacy compatibility and lost-response validation. |
| [`computer-pairing.md`](architecture/computer-pairing.md) | Desktop LAN/tailnet discovery, address pairing, comparison trust and Windows forwarding. |
| [`computer-routes.md`](architecture/computer-routes.md) | Contract for verified LAN/tailnet routes, failure recovery and platform boundaries; implementation in progress. |
| [`serve-mode.md`](architecture/serve-mode.md) | Operating `agent-overflow serve`: the windowless boot, first-device enrollment from the console, credential storage, bind and port configuration, and installing it as a service. |
| [`noremote-build.md`](architecture/noremote-build.md) | The `noremote` Windows/WSL build: where remote access is refused, how it is tested and released. |

### Providers and sessions

| File | 1-line summary |
|---|---|
| [`providers.md`](architecture/providers.md) | Provider process model, session identity, approval round-trip. |
| [`process-lifetime.md`](architecture/process-lifetime.md) | What ends each child process when the backend dies: the orphan reaper and every spawner's lifetime. |
| [`claude-tui-provider.md`](architecture/claude-tui-provider.md) | The third provider: the real Claude Code TUI in a PTY, with the event stream reconstructed from outside the process. |
| [`recovery.md`](architecture/recovery.md) | Session recovery on restart, thread switch, disconnect. |
| [`revert-modes.md`](architecture/revert-modes.md) | Message anchors, fork-from-message, and edit-and-resend conversation rollback. |
| [`thread-replica-sync.md`](architecture/thread-replica-sync.md) | The `history_rev`/`history_epoch` stamp pair and the IndexedDB thread-window replica that paints before the sync RPC returns. |
| [`browser-tools.md`](architecture/browser-tools.md) | Built-in browser MCP product contract, lifecycle, authority boundaries, and provider live-apply behavior. |
| [`keyboard-focus.md`](architecture/keyboard-focus.md) | The browser pane's keyboard: AO chords taken back from a native page, focus handoff and focus intents, the page's Escape. |

### Frontend

| File | 1-line summary |
|---|---|
| [`frontend-scroll.md`](architecture/frontend-scroll.md) | The durable scroll contract for chat panes. Read before touching `ThreadPane`, `MessageTimeline`, or the virtualizer. |
| [Viewport plan](architecture/viewport-plan.md) and [investigation](architecture/viewport-investigation.md) | Proposed ownership, migration, cost and proof strategy for changes spanning scrolling, virtualization and row rendering. |
| [`scroll-contracts.md`](architecture/scroll-contracts.md) | C1–C27: the user-observable scroll behaviors, each with regression provenance and the test that pins it. |
| [`activity-runs.md`](architecture/activity-runs.md) | One maximal stretch of activity rows as a single timeline row: the nested scroller, its expansion lease, and collapse. |
| [`timeline-window-pages.md`](architecture/timeline-window-pages.md) | History pages as prose rows plus per-run stubs and the loaded member span; on-demand members, the composable held-window digest, and screen-height fill. |
| [`subagent-scope-windows-plan.md`](architecture/subagent-scope-windows-plan.md) | Subagent pane and tools-only tray windows using the main timeline’s page, run-member and recovery infrastructure. |
| [`theme-system.md`](architecture/theme-system.md) | The token vocabulary, the two independent appearance axes, and the client-side `themes/` directory. |
| [`chat-rewrite.md`](architecture/chat-rewrite.md) | The item-model spec of record: item ID schemas, channels, the background tray. Cited by invariants and the event types. |
| [`settle-flicker-analysis.md`](architecture/settle-flicker-analysis.md) | Root-cause record for the settle-flicker class; the standing-oracle tests cite it. |
| [`scroll-arbitration-plan.md`](architecture/scroll-arbitration-plan.md) | Historical rationale for deferring work during motion. See [frontend scrolling](architecture/frontend-scroll.md) for the current API. |
| [`scroll-rearchitecture-plan.md`](architecture/scroll-rearchitecture-plan.md) | Historical design of the scroll resolver. |
| [`virtualizer-replacement-plan.md`](architecture/virtualizer-replacement-plan.md) | Design behind `utils/virtual/`. |
| [`agent-thread-tools-plan.md`](architecture/agent-thread-tools-plan.md) | Data model, ownership, edge cases and build record for the `ao-thread-tools` spec; amendments it makes to the spec are listed at its top. Implemented 2026-09-19. |
| [`review-pane-design.md`](architecture/review-pane-design.md) | The review-pane surface `internal/gitdiff` feeds. |
| [`review-diff-streaming.md`](architecture/review-diff-streaming.md) | Review diffs of any size: chunked reads over open handles, compact patch storage within a memory budget, and held rows for diffs taller than the browser. |
| [`pane-find.md`](architecture/pane-find.md) | Find in panes: the bar, providers, regions and nested surfaces, and the browser pane's find sessions per engine. |
| [`frontend/patches/README.md`](../frontend/patches/README.md) | Ledger of active frontend pnpm patches (Svelte hunks, Lucide, Tailwind), regression suites, and upgrade drop conditions. |

### Workflows

| File | 1-line summary |
|---|---|
| [`workflow-run-map.md`](architecture/workflow-run-map.md) | The run map: waves, nodes, fans, folding, and the follow/scroll contract. Binding on the run-map renderers. |
| [`workflow-campaigns.md`](architecture/workflow-campaigns.md) | Authoring guide for long multi-wave campaigns: the wave shape, review and verification patterns, steering, operating knobs. |

### Testing and diagnostics

| File | 1-line summary |
|---|---|
| [`agent-harness.md`](architecture/agent-harness.md) | Isolated real-app harness, CLI driver, evidence, and platform shells. |
| [`soak-rig.md`](architecture/soak-rig.md) | The hours-long soak preset beside your own app, and what `make soak-check` reads afterwards. |
| [`functional-flows.md`](architecture/functional-flows.md) | JSON functional-flow format and standalone Playwright runner. |

## Specs

Product requirements and designs live under [`specs/`](specs/). Keep a spec
while it supplies current requirements that code or architecture docs do not.
Move implemented mechanism details to their architecture owner and remove
obsolete planning material. Update incoming links when moving or retiring a doc.

| File | 1-line summary |
|---|---|
| [`workflows-system.md`](specs/workflows-system.md) | The canonical WHAT spec for the workflows system, revision 2. |
| [`workflows-system-decisions.md`](specs/workflows-system-decisions.md) | The binding decisions log companion to that spec, D1 onward. |
| [`agent-visibility.md`](specs/agent-visibility.md) | How subagent work surfaces in the timeline. Partially implemented; unchecked criteria are the open work. |
| [`code-review.md`](specs/code-review.md) | The review workflow design, signed off 2026-08-23. Not implemented yet. |
| [`agent-thread-tools.md`](specs/agent-thread-tools.md) | The `ao-thread-tools` MCP server (thirteen tools: search, show, item, options, spawn, send, ask, reply, status, cancel, update, group, remind) and `/side-chat`, locally and across paired computers. Implemented 2026-09-19; unchecked success criteria name what no test covers. |
| [`agent-workflow-tools.md`](specs/agent-workflow-tools.md) | The `ao-workflow-tools` MCP server: the tool contract agents use to author, run and steer workflows. Implemented 2026-10-13. |
| [`composer-shell-commands.md`](specs/composer-shell-commands.md) | `!command` in the composer and Run on a shell code block: the app runs it, streams it, and sends the output as a user message. Implemented 2026-11-10. |
| [`file-attachments.md`](specs/file-attachments.md) | Any-file composer attachments: copy to the attachments root, path line in the prompt, `--add-dir` for Claude. Signed off 2026-09-02; implementation in progress. |
| [`markdown-first-party.md`](specs/markdown-first-party.md) | Promoting the markdown renderer to first-party code (streamdown plus absorbed marked). Approved 2026-08-29. |
| [`embedded-browser.md`](specs/embedded-browser.md) | The embedded native browser pane: engines per platform, their hosting constraints, and serve mode's headless tools-only engine. Implemented. |
| [`sidebar-thread-groups.md`](specs/sidebar-thread-groups.md) | Named, collapsible groups of threads inside a project's sidebar list, shown above the pin blocks; members pin individually. Signed off and implemented 2026-09-02. |
| [`remote-access.md`](specs/remote-access.md) | Remote transport, pairing, Android, previews, and supervised updates; historical implementation notes and outstanding requirements. |
| [`connected-computers.md`](specs/connected-computers.md) | Approved multi-computer product contract, ownership, portability, and acceptance matrix; implementation in progress. |
| [`conversation-transfer.md`](specs/conversation-transfer.md) | Move/copy ownership protocol, native portability evidence, archive boundaries, and required failure tests; implementation in progress. |
| [`remote-access-boundaries.md`](specs/remote-access-boundaries.md) | The boundaries and guarantees companion to the remote-access spec. |
| [`app-update.md`](specs/app-update.md) | In-app updates on macOS, Linux and Windows: database snapshot, trial boot, commit or rollback, recovery after a crash, and no live migration. Implemented. |
| [`testing-harness.md`](specs/testing-harness.md) | The harness contract and design rationale. `architecture/agent-harness.md` describes the built surface. |
| [`prompt-tool-overrides.md`](specs/prompt-tool-overrides.md) | Settings-level system-prompt overrides, per-provider tool toggles, and the app guide appended to interactive sessions. |
| [`workflows-system-ui/UI-SPEC.md`](specs/workflows-system-ui/UI-SPEC.md) | The binding workflows UI spec (rev 2), now the `workflows` tool pane. Cited as `UI-SPEC §N` across the frontend. |
| [`pull-requests.md`](specs/pull-requests.md) | Merge readiness, approve and merge in the review pane; the Pull requests page with attention states, "Open with agent" and pipelines; tools as pane kinds. Phase 1 in progress since 2026-10-20. |
| [`issues.md`](specs/issues.md) | The Issues tool pane for Jira Cloud and Linear: rulings of 2026-11-15, the facts that bind the design, app constraints, the design of each screen and open questions, with a clickable mockup beside it (`issues-mockup.html`). Not implemented. |
| [`cursor-provider.md`](specs/cursor-provider.md) | Cursor as a third provider over ACP, signed off 2026-08-31. Living gap table + spike backlog; not implemented yet. |
| [`standing-agents.md`](specs/standing-agents.md) | Assistants the user creates: the record, its home and current thread, New Thread, Same Assistant, wake supervisor (remind, loop, watch), agent sidebar row, assistants above projects, discussions removed, workflows to MCP. Signed off 2026-10-10; built in slices. |
| [`memory.md`](specs/memory.md) | What the app delivers to a session as memory: home, project and user scopes, typed facts and the built index, the write rules, maintenance warnings for assistants, and the shared and provider memory settings. Agreed 2026-10-21. |
| [`account-auto-switch.md`](specs/account-auto-switch.md) | Switching a provider's selected account within a per-account pool when usage limits approach or refuse a turn, and continuing threads a usage limit stopped. Implemented 2026-11-13. |
| [`plan-mode.md`](specs/plan-mode.md) | Plan mode as AO's own intent-to-merge-ready protocol: provider plan modes removed, per-thread plan files, the plan pane with anchored comments, project contract and personal settings, `PostCompact` re-injection. Signed off 2026-09-27; not implemented. |
| [`thread-sessions.md`](specs/thread-sessions.md) | Sessions in sequence: a switch ends a thread's live session and starts the next on another provider or model, keeping the thread's queue, wakes and requests; the opening block and its limits. |
| [`codex-app-server-sharing.md`](specs/codex-app-server-sharing.md) | Many Codex threads on one app-server: the provider connection/session split, pool key and drain, End Session, crash, identity, and the resumed-thread developer-instructions fix. Design, not scheduled. |

## References

External repos and tools we track, and how to use them. Under
[`references/`](references/).

| File | 1-line summary |
|---|---|
| [`claude.md`](references/claude.md) | The Claude Code source checkout: what it is good for and how it lags the installed binary. |
| [`claude-wire.md`](references/claude-wire.md) | Canonical Claude Code NDJSON shapes + pinned citations into the Python SDK. Single source of truth for parser work. |
| [`codex.md`](references/codex.md) | Codex source + CodexMonitor: how to use them when touching Codex code. |
| [`codex-wire.md`](references/codex-wire.md) | Canonical Codex JSON-RPC shapes + collab-agent lifecycle. Single source of truth for Codex parser work. |
| [`acp-wire.md`](references/acp-wire.md) | Generic multiplexed ACP v1 JSON-RPC client contract (`internal/provider/acp`). |
| [`agy-wire.md`](references/agy-wire.md) | Antigravity CLI (`agy acp`) wire contract, live config, SQLite error watcher, and fork/revert. |
| [`codex-instructions-tools.md`](references/codex-instructions-tools.md) | Codex's own instruction blocks and tool surface, as an appendix to `codex.md`. |
| [`codex-browser-parity.md`](references/codex-browser-parity.md) | Exact map from the bundled Codex browser skill API to AO's built-in browser MCP tools and validation. |
| [`claude-api-error-upstream-report.md`](references/claude-api-error-upstream-report.md) | Draft upstream bug report for a Claude Code API-error shape, still unfiled. |
| [`spike-policy.md`](references/spike-policy.md) | When to write an isolated spike test outside the project. |
| [`dev-server-proxy.md`](references/dev-server-proxy.md) | What a dev server does with the headers a reverse proxy rewrites, and what the preview gateway must send. Verified against Vite 8.2.2. |
| [`forge-api-measurements.md`](references/forge-api-measurements.md) | Measured GitHub and GitLab API behavior behind the forge transport: process cost, token handoff, rate-limit headers, ETag and Range. |
| [`tracker-api-measurements.md`](references/tracker-api-measurements.md) | Jira Cloud, Linear and Tempo API behavior behind the Issues spec, the planning poker add-on's calls as measured, and the SQLite and CSP facts that shape dashboards. |
| [`voice-dictation.md`](references/voice-dictation.md) | Dictation through ChatGPT's transcribe endpoint, read-aloud in the device's voice or an OpenAI voice, and the other options researched. |
| [`ao-harness.md`](references/ao-harness.md) | Generated command and output reference for the `ao-harness` shell driver. |
| [`ao-cli.md`](references/ao-cli.md) | The `ao` scoped-token CLI: command tree and `--json` result shapes. |
| [`android-emulator.md`](references/android-emulator.md) | Running the Android emulator for the shell smoke under a memory cap, the emulator 37.1 adb-proxy leak behind that rule, and WebView-driving pitfalls. |
| [`mobile-browser-testing.md`](references/mobile-browser-testing.md) | Emulator-free Chromium/WebKit checks, real browser visibility events and the real-phone validation boundary. |
| [`internal/provider/wirecaptures/`](../internal/provider/wirecaptures/) | Recorded provider wire captures backing `claude-wire.md` and the parser replay tests. |

## Glossary

[`GLOSSARY.md`](GLOSSARY.md) holds coined vocabulary and the terms that
mean different things in different subsystems (wave, lane, spine, ghost,
envelope, lease, ...).

## Area Guides

Area guides exist where local instructions or navigation are useful. Retained
guides have a `CLAUDE.md` symlink; small packages may rely on their package
comments and parent guide.

- [`/AGENTS.md`](../AGENTS.md): the root guide (stack, principles, repo map).
- [`/internal/AGENTS.md`](../internal/AGENTS.md): Go package map.
- [`/internal/store/AGENTS.md`](../internal/store/AGENTS.md)
- [`/internal/triage/AGENTS.md`](../internal/triage/AGENTS.md)
- [`/internal/provider/AGENTS.md`](../internal/provider/AGENTS.md)
- [`/internal/provider/claude/AGENTS.md`](../internal/provider/claude/AGENTS.md)
- [`/internal/provider/codex/AGENTS.md`](../internal/provider/codex/AGENTS.md)
- [`/frontend/AGENTS.md`](../frontend/AGENTS.md)

Start at the area closest to what you're touching. It will link
down if more depth is needed.
