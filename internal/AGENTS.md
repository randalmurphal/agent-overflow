# Go packages

All non-main Go packages live under `internal/`. The root package holds only
what must be `package main`: the embedded assets, the `-ldflags -X main.*`
values and the `main.App` Wails wrapper (`service*.go`). `boot/` owns
executable dispatch, the boot modes and platform bootstrap; treecheck treats
it as a process root.

## Find the owner

| Change | Start here |
|---|---|
| Executable dispatch and boot modes: desktop, `serve`, `--harness`, `--soak`, in-app update | `boot/` (package comment) |
| Wails methods, dependency wiring, application lifecycle | [app/](app/AGENTS.md) |
| Provider processes and wire parsing | [provider/](provider/AGENTS.md) |
| Live session admission and retention | [sessionruntime/](sessionruntime/AGENTS.md) |
| Provider history import | [sessionimport/](sessionimport/AGENTS.md) |
| Event routing and timeline item lifecycle | [triage/](triage/AGENTS.md) |
| SQLite queries, migrations, restore and pruning | [store/](store/AGENTS.md) |
| HTTP/WebSocket calls, events and connection policy | [transport/](transport/AGENTS.md) |
| Sign-in, pairing and session permissions | [identity/](identity/AGENTS.md) |
| Connected computers and profiles | [deviceclient/](deviceclient/AGENTS.md), [computerroute/](computerroute/AGENTS.md), `attachedbackends/` (a computer's pairing state and its one transaction: `computer_state.go`; enrollments: `enrollment.go`), `authlimit/` (the auth rate limit's 429 and its wait, as every pairing client returns it) |
| Conversation move/copy | [threadtransfer/](threadtransfer/AGENTS.md) |
| Workflow definitions and execution | [workflow/def/](workflow/def/AGENTS.md), [workflow/engine/](workflow/engine/AGENTS.md) |
| Application services and their boundaries | [Application composition](../docs/architecture/root-decomposition.md) |
| Repository/worktree lookup and operations | [gitroot/](gitroot/AGENTS.md), [git/](git/AGENTS.md), [gitapp/](gitapp/AGENTS.md), `worktreewatch/` (registry watch for removals made outside the app), `gitenv/` (the no-credential-prompt environment every git child gets) |
| Forge HTTP transport: tokens, rate gates, ETags, isolation | `forgeapi/`; contract in [forge-transport.md](../docs/architecture/forge-transport.md) |
| Debounced filesystem watch loop: debounce, emit, close | `fswatch/` (package comment); its users are `assetwatch/` and `workflowdefs/` |
| Polling pump core: handles, pause while hidden, request hand-off, retry schedule | `pump/` (package comment) |
| Forge pumps: PR updates, pipelines, the PR list and its stored copy, CI actions and followed logs | `forgeapp/` (package comment); contract in [forge-transport.md](../docs/architecture/forge-transport.md) |
| Review diffs clients hold: handles, pinned files records, worktree snapshots and the review image store | `reviewdiffapp/` (package comment); contract in [review-diff-streaming.md](../docs/architecture/review-diff-streaming.md) |
| Issue tracker clients: Jira, Tempo, Linear, their HTTP transport and the ADF converter | `tracker/` (package comments); contract in [tracker-clients.md](../docs/architecture/tracker-clients.md); what is built on them in [tracker-backend.md](../docs/architecture/tracker-backend.md) |
| Tracker connections, their key files, clients and providers | `trackerapp/` (package comment), `app/app_tracker*.go`; design in [tracker-backend.md](../docs/architecture/tracker-backend.md) |
| A board's dashboards: metrics, their sandboxed evaluation, ranges and drills | `trackerdash/` (package comment); contract in [tracker-backend.md](../docs/architecture/tracker-backend.md#dashboards) |
| CI job logs on disk: download, line index, sections, reads | `cilog/` (package comment); the review pane's use in [review-pane-design.md](../docs/architecture/review-pane-design.md) |
| Browser engines and thread browser tools | [browser/](browser/AGENTS.md) |
| Agent thread tools and `/side-chat` | [threadtools/](threadtools/AGENTS.md), `app/app_thread_tools*.go`; contract in [agent-thread-tools.md](../docs/specs/agent-thread-tools.md) |
| Agent workflow tools (`ao-workflow-tools`) | `workflowtools/` (package comment), `app/app_workflow_tools_mcp.go`; contract in [agent-workflow-tools.md](../docs/specs/agent-workflow-tools.md) |
| Read-only search and git tools for read-only Antigravity sessions (`ao-readonly-tools`) | `readonlytools/` (package comment), `app/app_readonly_tools_mcp.go` |
| Agent tracker tools (`ao-tracker-tools`) | `trackertools/` (package comment), `app/app_tracker_tools_mcp.go`; contract in [tracker-backend.md](../docs/architecture/tracker-backend.md#agent-tools) |
| A standing agent's session block, role line and `home_files` | `agenthome/` (package comment); contract in [standing-agents.md](../docs/specs/standing-agents.md#agent-home-contents) |
| The post tags in an assistant's text: grammar and streaming scanner | `posttags/` (package comment), `triage/posts_stream.go`; contract in [standing-agents.md](../docs/specs/standing-agents.md#posts) |
| A posts session's turn-end check: the hook process and its grant files | `postshook/` (package comment), `app/app_posts_hooks.go` |
| Memory scopes, fact files, the delivery and its hooks | `memory/` (package comment), `app/app_memory*.go`; contract in [memory.md](../docs/specs/memory.md) |
| Loopback MCP transport for built-in tool servers | [threadmcp/](threadmcp/AGENTS.md), `mcpargs/` |
| Settings ownership and persistence | [settings/](settings/AGENTS.md) |
| Provider CLI update checks, release notes and update runs | `providerupdate/` (package comment); app wiring in `app/app_provider_update.go` |
| Account auto-switch and continue after a usage limit | `accountswitch/` (package comment); contract in [account-auto-switch.md](../docs/specs/account-auto-switch.md) |
| Test fixtures and provider isolation | [kerneltest/](kerneltest/AGENTS.md), [testutil/](testutil/AGENTS.md) |
| Tests that check the whole checkout: Go source conventions, reference hygiene | `treecheck/` (package comment) |
| Tests of shell scripts, packaging and release configuration | `repotest/` (package comment) |
| Backend harness and scenarios | [harness/](harness/AGENTS.md) |

For smaller packages, read the package comment and exported API contracts.
Use `rg --files internal/<area>` to find implementations and tests. This map
routes responsibilities; it is not a duplicate package or symbol catalog.

## Package boundaries

- Keep packages cohesive and dependencies explicit. Compose capabilities in
  the owning application service instead of reaching into another service's
  state. Pass filesystem roots, process runners and event callbacks where
  ownership belongs to the caller.
- `app` owns bound methods and frontend event projection. Root owns the
  named Wails compatibility registration. Frontend DTOs can live in the
  package that owns their meaning; do not mirror them into `main`.
- Provider parsing must not acquire a dependency on store or triage.
  Provider-neutral import events belong in `importir`; persistence belongs
  in `sessionimport`.
- Take a context from the caller or from the owner's lifetime.
  `context.Background()` belongs to process roots; treecheck's
  `ContextBackgroundDoesNotGrow` budgets the remaining sites per file and
  forbids `context.TODO()`.
- Resolve provider homes through the supplied account/session owner. Do not
  infer a default home in a helper or introduce a global mutable owner.
- Extend an existing owner before creating a package. Add a package comment
  when its purpose or boundary needs explanation. Add an area guide only
  for instructions or navigation that the parent and code do not supply.

## Tests and references

Put unit and protocol integration tests beside their owner. Tests of app
composition belong in `app`; executable bootstrap tests belong in `boot`. Root
tests cover the embed and the `main.App` wrapper. Tests of the repository's
shell scripts, packaging and release configuration belong in `repotest`.
Store-backed fixtures can use `store/storetest` to clone a migrated fixture. Read [conventions](../docs/architecture/conventions.md#tests) when
adding asynchronous tests or shared fixtures.

For changes spanning providers, triage, persistence and rendering, follow
[Data flow](../docs/architecture/data-flow.md) and the relevant entries in
[Invariants](../docs/architecture/invariants.md). For common extensions,
use the task-specific recipe in [How-to](../docs/architecture/how-to.md).
