# End-to-end tests

This Playwright suite exercises the real Go backend and compiled SPA with
isolated data roots and mock providers. The harness architecture is documented
in [agent-harness.md](../docs/architecture/agent-harness.md). Each spec's header
states its own coverage; do not maintain a duplicate spec catalog here.

## Shared infrastructure

- `src/harness.ts` owns backend launch and the TypeScript harness wire client.
  A failed test carries each backend's last 200 stderr lines as a
  `backend <pid> stderr` attachment; the trace holds the full text.
  Each backend's dev-server scan is scoped to the launching worker's process
  tree and its own, so a fake dev server must listen in the worker or a
  descendant of it. Every launch passes `HARNESS_TIMING`
  (`diagenv.HarnessTiming`): product intervals no spec is about, shortened.
  Every knob, Go or frontend, is one row of `harnessTimers`
  (`internal/boot/harness.go`), which the parser, the App's isolation and the
  bootstrap manifest all read; a frontend timer reaches the page through
  `harnessInterval` (`frontend/src/lib/transport/harnessMode.ts`). A spec
  that needs another value passes `env: harnessTiming({ name: '500ms' })`,
  which replaces the default of that name; an unknown name fails the launch.
- `src/product-process.ts` starts every product binary (`bin/agent-overflow`
  and the `bin/ao-*` tools): `productBinary`, `spawnProduct`, `execProduct`,
  and `writeProductScript` for a launch a product process makes, such as a
  remote command behind a stand-in ssh client. The process inherits only the
  variables `src/harness-env.ts` allows, never the developer's credentials or
  settings; a caller that needs another variable passes it through `env`.
  `tests/product-launch.spec.ts` fails when another file names a product
  binary and can start a process, or writes a script that names one.
- `src/harness-launch-step.ts` bounds each step of starting a suite-owned
  process. A new launch path runs every step through `launchStep`; a bound
  that grows keeps `launchBudgetMs()` under the worker fixture timeout.
- `tests/base-test.ts` owns the `test` every spec builds on: the gate's
  run-time rules (a page sleep throws; event watches end with their test) and
  the stalled-page capture. A spec that launches its own harnesses imports it.
  `tests/fixtures.ts` extends it with the worker backend, per-test reset, and
  the page error and CSP checks. Before reset, wait until the previous
  context's page registration is gone; a leaked page is a test failure.
  Its `pairedHarness` is two more backends, paired once per worker as
  `pairBuildBox` pairs them and reset before every test. HarnessReset
  keeps pairings and device names, so a test that leaves the pair changed
  fails (`expectBuildBoxPaired`). A test that restarts, stops, unpairs or
  renames either side, or needs launch options, launches its own.
- `frontend-client-helpers.ts` owns production frontend-controller fixtures.
  Execution hosts remain separate harness processes, and cold-start cases reuse
  only the intended disposable device profile.
- Shared provider frames, pairing flows, and result narrowing belong in the
  relevant `*-helpers.ts` or `probe-wire.ts`, not inline copies. A wait for
  paired computers to show each other goes through `connectedAfterConfirm`,
  which attaches both sides' stderr and quotes their slow-step lines
  (`internal/logging/slow_step.go`) when it times out.
- `forge-helpers.ts` seeds the fake `gh`/`glab` and forge API
  (`HarnessForgeSeed`), arms a route's refusal (`HarnessForgeRefuse`,
  optionally held until `HarnessForgeRelease`),
  publishes a seeded workspace's branch as a PR
  through a local origin, moves a CI job on as its runner would
  (`advanceForgeJob`), reads the recorded calls (a union on `via`: `cli`
  or `http`) and opens a PR's review pane and a CI job's log through the UI. A forge call the
  fake does not answer is added to the fake first:
  [forgefake/AGENTS.md](../internal/harness/forgefake/AGENTS.md).
- `rigs/` contains manual performance tools outside release gates. Follow
  [rigs/README.md](rigs/README.md) for their data and scenario rules.
- `update-launcher-helpers.ts` drives a backend as the Windows launcher
  does: the sandbox (a temporary home and fake provider and forge CLIs over
  the launch environment), the update commands and the gated headless boot.
  `update-trial.spec.ts` and the release upgrade check share it; a spec
  about the launcher's side of an update extends it rather than spawning
  the backend itself.
- `upgrade-corpus-*.ts` own the upgrade corpus: the generator, the top-up
  the candidate writes after a migration, the schema coverage gate (run on
  the pull requests `scripts/ci-suites.mjs` selects for it), and the
  release upgrade check
  ([release upgrade check](../docs/architecture/release-upgrade-check.md)).
  A new mock scenario is listed in `upgrade-corpus-config.ts` as a top-up
  turn or excluded with the reason; the coverage spec fails until it is.

A spec sends, starts or stops a session, and reads a thread's items through
`HarnessApp.send`, `startSession`, `stopSession` and `items`
(`src/harness-app.ts`), which own the call each makes; `send` sends as the
page's default send does. Only a call against a saved older release binary
names the release's own method.

Calls such as `harness.rpc('MethodName', ...)` are not linked to Go signatures.
Any bound-method signature change must sweep `e2e/tests` and `cmd/ao-harness`
and run the end-to-end gate.

Notification specs must account for screen presence. An open focused page can
suppress mapped notifications under normal preferences. Keep page-free tests
page-free, or explicitly set `notifyQuietWhen: "never"` on the connection whose
state the sender reads. A remote page presents for itself and gates on its OWN
presence, so a spec about what that page shows sets the preference on that
page's connection, not on the backend screen's.

## Running and evidence

`make e2e` builds the backend, mock provider, mock forge, and fixed-purpose
launcher, typechecks all suite sources, then runs Playwright under the harness
memory boundary. The `desktop` project runs ordinary specs; `compact` runs
`compact-*.spec.ts` with touch and compact viewport settings. Run one file with
`bin/ao-harness-e2e tests/<spec>`; it runs the `bin/agent-overflow` from the last
`make harness-build`, so rebuild after changing Go or frontend code. On Linux
the launcher runs the suite in an isolated namespace with one private LAN
interface, a private temp directory (in RAM when the host has the memory)
that holds the data roots, and the
lowest CPU priority; a spec cannot reach host services or any real network.
Elsewhere, macOS included, instances stay on loopback and specs that need an
off-host peer skip. See
[isolation](../docs/specs/testing-harness.md#isolation-network-temp-directory-and-priority).

A test that fails while holding the worker backend, including in the
per-test reset, gets `backend.log` (the backend's stdout and stderr since
launch), `backend-launch.json` (binary, args, roots, `AO_HARNESS_TIMING` and
the whole environment the backend started with) and `backend-logs/` (the
backend's own log files) beside its trace in `test-results`, and the same
under `paired-home/` and `paired-remote/` for the paired backends. The worker
data root is still deleted at teardown unless `AO_E2E_KEEP_FAILED_ROOT=1`,
which creates worker data roots in the host's temp directory rather than
the namespace's, and leaves a failed test's at the `dataRoot` the launch
record names. A backend a spec
launches itself keeps its console in
`<root>/agent-overflow/logs/harness-console.log` and is not copied.

A run of the `desktop` and `compact` projects takes no evidence
screenshots unless `AO_E2E_SCREENSHOTS=1`; every such capture goes through
`src/screenshot.ts`. The checks a capture helper makes before its shot run
either way; work done only for the picture runs only with screenshots on.
A spec that asserts on a screenshot's pixels calls Playwright's own
`screenshot`. The Android device smokes attach their screens on every run.

A failed test also gets a `stalled page` attachment for each open page that
did not answer a trivial evaluate: its paused JavaScript stack with source,
or why none could be read. What it does not cover is listed in
`src/page-stall.ts`.

`make e2e-mobile-browser` runs browser-lock checks in mobile Chromium and
WebKit without the Android emulator. See
[mobile browser validation](../docs/references/mobile-browser-testing.md) for
coverage boundaries, real visibility events and the real-phone check.

Manual specs (`*.manual.spec.ts`, run with
`bin/ao-harness-e2e --config=playwright.manual.config.ts tests/<spec>`), the
boundary probes among them, are evidence tools, not automatic gates; an
opt-in instrument is a manual spec, not a gate spec that skips. Keep their
opt-in environment checks and report exactly which mode ran. Freeze
reproduction fixtures may contain real conversations: generate them from a
read-only database connection into a gitignored path and never commit them.

The optional saved-release recovery leg uses
`AO_E2E_RECOVERY_BASELINE=/absolute/path`. It proves only the exercised graceful
restart path unless the test explicitly causes abrupt loss. A version label
alone is not release-compatibility evidence.

Real SSH mode requires `AO_E2E_SSH_CONFIG` pointing to an isolated config for an
owned loopback sshd, temporary keys, and a pinned known-hosts file, and
`--host-network` so the suite can reach that sshd on host loopback. Never use
the developer's normal SSH configuration or install a service from a test.

## Android emulator smoke

`make e2e-android` drives the installed shell's own WebView through
Playwright's Android API. It is separate from desktop/compact browser projects.
A zero exit on a host without the SDK, AVD or KVM is a skip and provides no
emulator evidence.

The smoke boots its own emulator through `e2e/scripts/android-emulator.sh`
inside the test network namespace, with the adb server and the suite beside
it, and stops it on exit; never start the emulator bare or on the host
network. Emulator 37.1 leaks gigabytes of host memory from its adb proxy on
every Playwright session and has OOM-killed a whole WSL VM; the script
contains it under a memory cap. The diagnosis, the cap rationale, the
namespace layout and WebView-driving pitfalls are in
[android-emulator.md](../docs/references/android-emulator.md).

The ordinary smoke may run on a real phone only when the operator explicitly
sets both `AO_ANDROID_SERIAL` to that device and `AO_ANDROID_HUMAN_LOCK=1`.
Every case clears Agent Overflow's app data. Human-lock mode must not provision,
change, or guess the phone credential; it waits for the owner to answer system
prompts. Never select a personal phone implicitly. Signed-release lifecycle
cases remain emulator-only because they replace installations and change
network radios.

The runner and spec divide ownership deliberately:

- `scripts/android-smoke.sh` boots and stops the emulator (or checks the named
  phone), installs the APK, configures the temporary device PIN, and clears the
  PIN on every exit path.
- The page fixture clears only the target package, re-grants required test
  permissions, launches its activity, and attaches to that package's WebView.
- Each case owns its harness process, data root, `adb reverse` mapping, pairing,
  app state, and teardown. Never select the first WebView, process, port, or
  device without matching the expected package and run identity.

Ordinary smoke builds and installs the debug APK. Signed-release mode is enabled
only by an explicit absolute `AO_ANDROID_RELEASE_APK`; it requires an emulator
and fails if unavailable. Preserve this distinction in assertions and reports.

Bundle-adoption tests build a second harness with a strictly newer fixture
release and temporarily stamp generated dist metadata inside a `finally`
restore; a signal stops and waits for the compiler before that restore. Do
not run that fixture builder concurrently with another frontend or mobile
build. Compare trimmed bundle IDs.

LAN renewal cases must prove the old route is gone. Stop the app before removing
`adb reverse`, cold-launch it, wait for session renewal rather than cached UI,
and verify the same pairing can resume after the advertised endpoint changes.
The native HTTP bridge bypasses Playwright route interception, so browser mocks
cannot prove this path.

Only explicit manual cases may use external services or real credentials. The
real Firebase delivery case self-skips unless
`AO_ANDROID_PUSH_CREDENTIAL` names an isolated service-account key. Ordinary
tests use mock providers and disposable homes and must not launch real provider
binaries.

## Writing specs

- Assert the user-visible result and the production state or wire boundary that
  caused it.
- Never sleep or wait for a timeout to pass. The launcher's source checks
  (`scripts/check-waits.ts`, rules in `src/wait-scan.ts`) fail the run on
  `waitForTimeout`, a timer-resolved promise, a wait whose timeout is turned
  into a value, or a `test` taken from `@playwright/test` instead of
  `tests/base-test.ts`; a page's `waitForTimeout` also throws at run time. A
  product timer the spec crosses gets a `harnessTimers` knob, or the page
  clock (`page.clock`) when it lives in the page alone; a settle polls its
  condition; an absence ends at a barrier through `HarnessApp.watchEvents`, an
  action ordered after the moment the event would have fired, and the barrier
  is proved by breaking the product so the event fires and watching the spec
  fail. A mock start held for a spec uses the scenario's `startupGate`. A spec
  about a timer's length scales its bounds with the knob it sets. A page
  value a spec moves the clock across or bounds a wait by is imported from
  `frontend/src/lib/pageTiming.ts`, which its owner reads too, never copied.
  A site that must hold for a time is a `WAIT_ALLOWED` entry with its reason.
- Use unique IDs and await specific events so parallel workers cannot satisfy
  each other's assertions.
- Register event waits before triggering operations that may complete inside an
  RPC round trip. A wait the test has not awaited when it ends is cancelled
  there, and fails a test that had no other error.
- Close pages, browser contexts, clients, child processes, forwards, and temp
  roots through fixture-owned teardown, including failure paths.
- A UI geometry or animation claim requires real Chromium or the shell WebView;
  DOM-only tests cannot establish pixel geometry or compositor behavior.
