# Agent Overflow

Desktop app for Claude Code and Codex, built with Go, Wails, SQLite,
Svelte 5 and TypeScript. Prioritize correctness, responsive rendering,
bounded memory and simple code that is easy to maintain.

## Working rules

- Completed chat history is immutable. A Codex spawn row records the spawn
  event plus the child's identity (nickname, role, effective model, effort)
  when Codex reports it later, and opens the agent pane; never use it as the
  agent's mutable runtime record. Later messages, signals, executions and
  completions get separate events at their own timeline positions. See the
  [agent history contract](docs/specs/agent-visibility.md#immutable-agent-history).
- Fix the cause in the code that owns it. Check sibling paths and callers
  when changing a shared contract. Validate inside the API so correctness
  does not depend on every caller remembering a precondition.
- A bug found on one surface or platform is fixed on every surface and
  platform it applies to in the same change: embedded webview, connected
  browser, native shell, carried backends, macOS, Linux and Windows. Do not
  leave a sibling path with the same defect for later.
- Keep changes cohesive. Improve adjacent code when it makes the solution
  simpler; discuss larger refactors first. Do not add speculative modes,
  compatibility layers or duplicated implementations.
- Keep fixes proportional to the real risk. Weigh likelihood in normal use,
  severity and cost of recovery against the code, bug surface and tests the
  fix adds. Data loss, corruption and security exposure are never negligible.
  For a contrived, unreachable or negligible-impact case, do not add state
  machines, race guards, bounds on small collections or synthetic test
  harnesses; decline it with the tradeoff, including when a reviewer (human
  or AI) flags it. A guard that is not worth its test is not worth adding.
- Preserve visible behavior unless the requested change includes it.
  Ask before accepting a workaround or a product tradeoff the user has not
  approved. A question from the user is not approval to edit.
- Treat rendering work, allocations, I/O and resource lifetimes as design
  constraints. Test repeated calls, cancellation, partial failure and state
  transitions, including whether disabling a feature clears prior state.
- Handle every error explicitly. Return useful errors to the owning caller;
  failures that affect a user operation must reach user-facing state.
  Cleanup failures need an observable outcome. Do not silently discard them.
- Verify claims against current code and tests. Existing patterns and green
  checks are evidence, not proof that a design is correct. Do not bypass a
  failing check or document a defect to avoid fixing it.
- Test the behavior a change could break. Recheck fixes made during review
  with the same care as the original change. Report what was verified and
  any remaining limits.

## Architecture constraints

- The live provider owns turn execution. Provider-native session files own
  recoverable conversation history. Keep provider-specific behavior in its
  provider package; do not force Claude and Codex into one implementation.
- Go connects providers, persistence and clients. Keep workflow sequencing
  in `internal/workflow/` and conversation transfers in
  `internal/threadtransfer/`; do not introduce another orchestration layer
  or a second authoritative model of persisted application state.
- Provider conversation history in SQLite is an item-granular cache;
  streaming content can be persisted before completion. Account records, accepted message queues and coordination records
  have independent durability requirements. Read the store guide before
  changing restore, pruning or migration behavior.
- Load heavy content on demand and bound retained frontend state by the
  active surfaces. Preserve history the user explicitly loaded.
- A project is a repository; a workspace is its root or a linked worktree.
  Keep their identities distinct.
- macOS, Linux, Windows through WSL, embedded webviews and connected browsers
  are supported production paths. Use platform-aware path and process APIs;
  check the applicable platform implementations when changing shared code.
- Calls and events use the shared HTTP/WebSocket transport. Go emits through
  `a.emit`; frontend code uses the typed wrappers in
  `frontend/src/lib/stores/bindings.ts`. Binding generation and RPC metadata
  belong to the app and transport guides.

## Start with the relevant area

| Task | Entry point |
|---|---|
| Go packages and ownership | [internal/AGENTS.md](internal/AGENTS.md) |
| Application methods and lifecycle | [internal/app/AGENTS.md](internal/app/AGENTS.md) |
| UI and client state | [frontend/AGENTS.md](frontend/AGENTS.md) |
| Harness and browser tests | [e2e/AGENTS.md](e2e/AGENTS.md) |
| Android shell | [mobile/AGENTS.md](mobile/AGENTS.md) |
| Windows launcher | [cmd/agent-overflow-windows/AGENTS.md](cmd/agent-overflow-windows/AGENTS.md) |
| Build, bootstrap, packaging or dev watchers | [Development](docs/architecture/development.md) |
| Cross-area design or product constraints | [Documentation index](docs/README.md) |

Read linked material when its stated task applies. Follow child guides for
local constraints; parent instructions remain in effect. Check the relevant
[product decisions](docs/decisions.md) before changing intentional behavior.
For uncertain external-tool behavior, use the provider references and
[isolated spike policy](docs/references/spike-policy.md).

## Validation

Read-only investigations do not require build, type-check or test runs. Run
focused checks only when needed to answer the question or requested by the user.

Choose validation from the change's impact. Run all potentially relevant tests
and applicable build and type checks, including affected callers, shared
contracts, integration paths and platform behavior. Read the affected area
guides for additional requirements. Do not run unrelated suites solely because
code changed; run broader checks when the impact crosses areas or is uncertain.

For Go changes, use the Make targets so platform build settings and
`-trimpath` are applied: `make go-build` and `make go-test`. `-trimpath` lets
worktrees share the build cache; a bare `go build`, `go vet` or `go test`
compiles its own copy of every package. Run `gofmt -w` on every changed Go
file before finishing. For frontend changes, run
`cd frontend && pnpm run check`, `cd frontend && pnpm run build`, and the
relevant Vitest tests.

Run automated tests only inside the isolated network namespace
([network isolation](docs/specs/testing-harness.md#isolation-network-temp-directory-and-priority)); a
bare `go test` or `pnpm test` runs on the host network. Narrow Go runs with
`make go-test GO_TEST_PKGS=./internal/x GO_TEST_FLAGS='-run TestY'`; run
targeted Vitest as `../bin/ao-netns pnpm exec vitest run <file>` from
`frontend/` after `make netns-tool`. Changes to shared bindings, transport or build settings
may require checks on both sides. Documentation-only changes need checks of
the affected claims, links and references, not application builds or tests.

Use the [physical peer check](docs/specs/testing-harness.md#manual-physical-peer-check)
only for an explicit two-computer test on the selected pair. Never add it to
automated runs or use it as a fallback for a skipped or failed test.

Behavior the Playwright suite covers is validated by that suite, not by unit
tests alone: transport reconnect and recovery, timeline scroll and windowing,
compact layout, the harness wire, and any spec whose header names the changed
behavior. Run the affected specs with `bin/ao-harness-e2e tests/<spec>`
before pushing; when the affected set is unclear, run the specs nearest the
change and let CI's run of the whole Playwright suite on the pull request
([Development](docs/architecture/development.md#continuous-integration))
be the full-suite gate before merge. A failing check in a relevant suite belongs to the
change whether the code or the test is wrong: fix it before finishing, never
record it as pre-existing.

After opening a pull request, check it for bot comments (code scanning,
dependency review, review bots) once its checks have run. Fix a finding
that is real and proportional; where it is not, use a better pattern if one
exists, otherwise dismiss it with the reason. Do not merge with one unsettled.

Reproduce a flaky test by constraining the test, never by loading the
machine. The developer is working on this machine while tests run.

- Never start a process whose purpose is to consume CPU, memory, disk or
  I/O: no busy loops, `dd`, `yes`, `stress` or parallel copies of an
  unrelated suite.
- To create scheduling pressure, give the test fewer resources: prefix the
  run with `taskset -c 0`, or use `GOMAXPROCS=1`, `-cpu 1,2`, `-race`,
  `-shuffle=on`, or Playwright's `--repeat-each` and `--workers=1`.
- Raise the rate with a narrowed `-run` and `-count`, at most 4 test
  processes at a time, with the count and timeout stated before the run.
- A test that fails only when starved names a wait it assumes. Read the
  test for that wait and prove the cause with a gate, a fake clock or an
  injected delay at the suspected point, which fails every time. Odds are
  not a reproduction.
- Everything a command starts ends with that command.

`make help` lists supported commands; [Development](docs/architecture/development.md)
routes manual and release checks.

The author of a change is also its reviewer and its tester. Nobody else
runs anything before a change ships, so full confidence is the author's
job: for every behavior the change introduces or touches, find the check
that would fail if it were wrong, and if none exists, write it at the
level that can prove it (unit, real-Chromium browser, Playwright harness
including `--project=mobile-webkit` when WebKit behavior matters, and
`cmd/ao-darwin-harness` / `make harness-window` when native macOS WKWebView
behavior is affected). A claim without a failing-when-wrong check is not
verified. Prove a guard by removing it and watching its test fail when the
test is new. Do not end with a list of uncovered behavior for someone else
to validate or punt agent-reachable checks to manual dogfooding: close each
gap, and only report a gap when the tooling cannot reach it, naming what
would be needed. Report what ran, level by level, and any limit that remains.

Tests use temporary homes and mock providers. They must never invoke a real
provider or touch the developer's provider homes. Session-capable fixtures
use [kerneltest](internal/kerneltest/AGENTS.md). Real paid provider execution
(`make provider-smoke`) is the only check gated on explicit user permission.

## Keep context useful

Guides contain only navigation and essential instructions for good changes
in their scope. Keep each rule in one authoritative place. Update or remove
existing guidance when code changes; a bug fix does not require new prose.
Put mechanism details in focused docs and code-local contracts beside the
code. Delete narration that a reader can infer from the implementation.

Use concise, direct engineering language in guides, docs and comments. No
em dashes, dramatic metaphors, incident stories, work logs or review history.
Preserve exact API names and technical terms. When editing documentation,
follow [Documentation maintenance](docs/architecture/documentation.md).
