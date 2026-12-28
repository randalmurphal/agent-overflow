# Agent Test Harness

The harness boots the **real backend and the real SPA** headless, on an
isolated data directory, with both provider binaries pointed at
`ao-mockprovider` and the forge CLIs (`gh`, `glab`) replaced by
`ao-mockforge`. An agent (or a Playwright script) can therefore
exercise any UI flow, reproduce streaming/rendering bugs
frame-accurately, and capture evidence, without touching real app data
or a real Claude/Codex process.

Everything below is reachable two ways, by design:

- **Checked-in Playwright specs** in `e2e/` (`make e2e`).
- **Interactively**: boot `make harness`, open the printed URL in
  Playwright MCP (or any browser), and drive the backend over the same
  WebSocket RPCs the specs use.

On Windows the harness has its own shell: **`make harness-wsl`** runs
the real launcher and WebView2 window (`--profile harness`) against this
same isolated backend. The backend rides the `--soak` wire flag, the
launcher-owned historical name for "isolated launcher-shell instance".
**`make soak`** is that shell plus the soak preset (`--autopilot`:
seeded threads and a never-ending streaming turn, left running for
hours). **`make perf-wsl`** is a third shell for destructive renderer A/B
runs. It owns `~/.agent-overflow-perf`, its own WebView2 profile, and CDP
9226, so reset/reload/interrupt cannot land on the harness or soak by
profile collision. See [soak-rig.md](soak-rig.md).

Native isolated launches also isolate their executables: the backend,
mock provider and mock forge live at `~/.local/share/agent-overflow/<profile>/bin/`.
They never reuse the normal launcher's cached installation path or replace
`~/.local/bin/agent-overflow`. The staging recipe cleans up only exe names
belonging to the profile being launched.

## Boot

```
make harness                    # build + run at a per-checkout /tmp root (reused)
bin/agent-overflow --harness --data-dir <scratch> [--mock-provider <path>] [--mock-forge <path>] [--scan-scope-pid <pid>] [--listen 127.0.0.1:0]
```

The harness surface exists only on the two isolated boot paths: the
`Harness` RPC receiver is registered on the transport by `--harness`
(`internal/boot/harness.go`) and by `--soak` (`internal/boot/soak.go`), both through
`bootTransportOptions.HarnessReceiver`, so no other mode has these
methods on the wire at all.

Boot performs, in order (`prepareHarness`):

1. **Data-dir isolation.** `--data-dir` is required and refused if it
   resolves to the OS config root or the real app data dir; the root,
   its `agent-overflow` child, and the redirected home are also refused
   if any of them is a symlink (these dirs are seeded and wiped
   wholesale, so a planted link would aim that at whatever it points to).
   On unix the same three are refused if they are not owned by the
   running uid or are group/world-writable, and a root the harness
   CREATES is stamped 0700 past the umask: `make harness` derives a
   predictable /tmp path from the checkout, and a stranger who creates
   it first at 0777 hands the boot a `$HOME` on a tree they still
   control. A writable `$HOME` is a writable `.gitconfig`, which is
   their `core.pager` running as you. The symlink check catches the link
   they might plant; this catches the directory. Windows is a no-op
   (POSIX mode bits do not map onto its ACLs).
   On macOS the root-owned `/var` and `/tmp` aliases normalize to their
   `/private/...` identity before managed-run, capture, comparison, and
   retention paths are frozen. Symlinks below those OS aliases remain visible
   and are still refused.
   The DB, settings, replay logs, and attachments live under
   `<dataRoot>/agent-overflow/`.
2. **HOME redirect.** `$HOME` (and `%USERPROFILE%`) point at
   `<dataRoot>/home`, so `~/.claude` scans, `~/.codex` tails, and git's
   global config are harness-local and seedable. A minimal `.gitconfig`
   is written so fixture commits work. Set `AO_HARNESS_KEEP_HOME=1` to
   opt out, which is **child-process widening only**. What the flag changes is
   what SPAWNED processes see: `$HOME` stays real, so a provider CLI (or
   `ao-mockprovider`, or git) launched by the harness resolves the real
   trees. What it does NOT change is where the BACKEND resolves provider
   state: every `~/.claude` / `~/.codex` path the backend builds goes
   through `App.canonicalHome()`, directly or through a thread's
   `App.threadHome()`, which resolve to `App.credentialHomeOverride`
   (always `<dataRoot>/home`) in both modes. That covers the credential
   surface (account slots, canonical credential, orphan prune), the
   session-import scan, the MCP config
   writers (`~/.claude.json`, `~/.codex/config.toml`), the Claude
   memory-directory mkdir, the authenticated rate-limit probe's
   credential read, and every `sessionfork` locate/fork/relocate, so none
   of these reads, writes, or prunes the developer's real provider state
   in a keep-home run. One backend read still follows the process home
   there: the Codex transfer snapshot asks a Codex child that inherits
   `$HOME`.
   `AppLayerResolvesProviderHomesThroughOneSeam`
   (`internal/treecheck/provider_home_seam_test.go`) is what keeps that
   true for the backend's own resolution: it counts each
   `os.UserHomeDir`, read of a provider home environment variable,
   `App.userHome`, `App.canonicalHome` and provider home constructor
   reference in production code by file, function and kind, and each
   provider directory name (`.claude`, `.claude.json`, `.codex`) a path is
   built from by hand, fails on one its reasoned list does not hold, and
   refuses a production import of `internal/provider/providertest`.
3. **Single-instance lock.** An OS-held advisory lock on
   `<dataDir>/harness.lock` (`flock` on unix, `LockFileEx` on Windows),
   taken before ANY write into the root and held for the process's
   lifetime. Two backends on one data root open the same SQLite file and
   the second's `publishInstance` overwrites the first's registry row, so
   every tool then points at the wrong backend. The refusal names the
   holder's pid and boot mode. It lives in the backend rather than in a
   launcher because every entry point has to be covered: `make harness`
   and the wails3 dev harness path boot directly, and `ao-harness up`'s
   registry pre-check is skippable and TOCTOU. Because the kernel drops
   the lock when the process dies however it dies, a crashed boot leaves
   the next one free with no stale-pid reaping.
4. **Mock provider resolution.** `--mock-provider`, else the
   `ao-mockprovider` binary next to the running executable (where
   `make harness-build` puts it). Validated eagerly. The fake forge CLI
   resolves the same way: `--mock-forge` (must be runnable), else a
   runnable `ao-mockforge` beside the executable. Without one the boot logs
   a line and every `gh`/`glab` call fails; it is never resolved on `PATH`
   (see [The fake forge](#the-fake-forge-cmdao-mockforge)).
5. **Settings seed.** `claudeBinaryPath` and `codexBinaryPath` both
   point at the mock; the NDJSON event log
   (`observabilityEventLogEnabled`) is switched on so every session is
   recordable for wire-level replay. Measurement caveat: that writer is
   OFF by default in production, so every perf/bench number a harness
   produces includes per-event NDJSON serialization a user's run
   doesn't pay. The mock path is additionally
   pinned at spawn-resolution time (`App.providerBinaryOverride`), so
   even an `UpdateSettings` call after boot cannot repoint a spawn at a
   real `claude`/`codex` binary. The data root is also the workspace
   boundary (`IsolationConfig.WorkspaceRoot`): `CreateProject`,
   `InspectProjectFolder` and every session start refuse a path outside
   it, because the mock runs with the thread's workspace as cwd and a
   scenario `writeFile` step edits that directory. Seeded repos
   (`<dataRoot>/workspaces`) and app-made worktrees
   (`<dataDir>/worktrees`) are inside; a real checkout added through the
   UI, a seed by explicit path, or an unrelocated store is not.

Dev-server discovery is pinned the same way (`IsolationConfig.ScanScopePIDs`).
It probes only listeners in the backend's own process tree, which holds its
providers and terminals, and in any tree named by `--scan-scope-pid`
(repeatable or comma-separated). The e2e client passes its worker's pid so a
suite's fake dev server is in scope; `ao-harness up --scan-scope-pid`
forwards one. `make harness`, the windowed harnesses and the Windows launcher
pass none and see only their own tree.

Then the mock-provider control server starts (before `App.Start`, so
every provider spawn inherits its env), the transport comes up, and
stdout carries exactly one parseable line:

```
__AO_HARNESS__: {"url":"http://127.0.0.1:PORT/?t=TICKET&cid=...","port":PORT,"token":"...",
                 "dataRoot":"...","dataDir":"...","homeDir":"...","mockProvider":"...","mockForge":"...",
                 "pid":123,"version":"...","clientId":"...",
                 "startupError":"only on failed boot"}
```

`url` goes straight into a browser / `page.goto()` (it already carries
`&cid=`), and `token` opens the RPC WebSocket. All subsequent logging goes
to stderr.

**`url` opens ONE browser session.** The `?t=` on it is a one-time page
ticket; the load that spends it receives an HttpOnly cookie that carries
every later request from that browser, including the WebSocket upgrade. A
caller that navigates again — a reload, or a second cookie-less browser
context, which is what every Playwright test gets — asks the running
instance for a fresh URL instead of reusing this string:

```
GET http://127.0.0.1:PORT/pageurl      Authorization: Bearer <token>
```

`ao-harness open`/`info`/`attach`/`up` and the e2e rig's
`HarnessApp.open()` already do this; `harnessclient.Bootstrap.PageURL` is
the Go helper. Reusing a spent ticket is not a wedge — the page simply
gets the transport's ordinary refusal — but it is a blank window.

`clientId` is the instance's durable UI-state identity, resolved under its
OWN `--data-dir` and therefore never the developer's. It is reported
separately as well as threaded onto `url` because a caller that builds its
own page URL (the Windows launcher opening a WebView2 window on a `--soak`
backend, a Playwright run pointing at the instance) must attach the SAME
id, or the frontend's per-client `ui_state` bucket changes identity on
every port churn and every persisted UI preference reads back as unset.

The same payload is written to `<dataDir>/harness-instance.json` (0600)
once the backend is ready, plus a token-free discovery row at
`<user cache dir>/agent-overflow/harness-instances/<instance-id>.json`
(`internal/harness/instanceinfo`). That is how a tool attaches to an
instance whose stdout it never had; both files are removed on graceful
shutdown, and a row whose pid is gone is stale. The instance id is the
first 8 hex chars of the SHA-256 of the canonical data root.

### Windowed mode (`--window`)

`--harness --window` / `--soak --window` boot exactly the backend above
and then open the real Wails webview window on it instead of waiting
headless (`make harness-window`, `make soak-window`; GUI builds only,
since the `nogui` WSL payload refuses the flag at boot). Versus the
ordinary desktop boot: no single-instance registration, no updater, a
window titled `Agent Overflow (harness · <instance-id>)`, and, on linux,
`XDG_{DATA,CACHE,CONFIG}_HOME` pointed at `<dataRoot>/home/xdg/*` so the
webview's cookies, localStorage, IndexedDB replica and shader caches
stay inside the data root. Under WSLg the window lands on the Windows
desktop.

On macOS the window opens in the background by default: invisible,
click-through, never focused, no Dock icon, while its page renders at full
rate, so a windowed run never takes the developer's screen or keyboard.
Its page reports `document.hasFocus()` false. Add `--foreground` (`ao-harness
up --window --foreground`, `make harness-window HARNESS_FOREGROUND=1`) to
show an ordinary focused window, for a person to look at or to test focus
behavior. Limits of the background window:

- Display sleep and a locked screen still throttle its page, as they do
  every window.
- Sheets and dialogs the real browser engine (`AO_HARNESS_REAL_BROWSER=1`)
  attaches to the window, such as a JavaScript alert or a file picker, are
  as unreachable as the window; drive those with `--foreground`.
- A covered `--foreground` window is throttled and a background one is not,
  so timings, `ao-harness compare` capsules and bench baselines taken on
  one side of that boundary do not compare with the other.

`make harness-window-smoke` runs a background window end to end. Full
contract: `docs/specs/testing-harness.md` §1-§2.

### The browser engine, and the one opt-in that un-stubs it

An isolated boot pins the browser Manager to the FAKE engine
(`newIsolatedProviderApp` → `IsolationConfig.MockBrowserEngine`, spec
`docs/specs/embedded-browser.md` §10). The companion pane's chrome, tab
strip and host rect all render; nothing is behind them, and every tool
needing real page content refuses by name. A navigation to
`https://download.invalid/<name>?bytes=<n>` is a download, held running
with `&hold` or failed with `&fail` (`internal/browser/fake_downloads.go`),
so the pane's downloads list can be driven. The pin is what keeps
`make go-test`, `make e2e` and every unattended boot display-free.

`AO_HARNESS_REAL_BROWSER=1` lifts it — the manual real-engine gate:

```
AO_HARNESS_REAL_BROWSER=1 make harness-window   # native engine (WebKitGTK / WKWebView)
AO_HARNESS_REAL_BROWSER=1 make harness-wsl      # launcher-hosted WebView2, the Windows leg
```

Nothing else about the boot changes: same isolated data root, same mock
providers, same Harness RPC surface. Site data stays isolated as well
(native engines write under `<dataRoot>/browser-profiles/`; the Windows
launcher's WebView2 user-data folder is already per-mode).

Three properties are load-bearing:

- **Default-off.** Unset, or set to anything `envTruthy` rejects, keeps
  the pin. The only failure mode of getting this wrong is a browser
  launched on a machine nobody is watching, so the safe answer is the
  one you get by not deciding.
- **Never for a soak.** `--autopilot` is what makes an isolated instance
  a soak rather than a harness, and the variable is refused (loudly, in
  the log) whenever it is armed. The axis is the autopilot, not the flag
  spelling: the Windows harness rides the launcher-owned `--soak` wire
  flag WITHOUT it and is as attended as `--harness`.
- **It crosses the WSL boundary.** `make harness-wsl` runs the backend
  inside the distro, two WSLENV hops from the shell you typed in:
  `DEV_WSL_FWD_VARS` (Makefile) is hop 1, `diagenv.Passthrough()` is
  hop 2. Exactly how `AGENT_OVERFLOW_PPROF` travels.

The Windows leg needs no launcher wiring beyond that. The WSL backend
already builds the CDP relay on every boot (`bootBrowserCDPRelay`, gated
on `platform.IsWSL()`, not on boot mode), and the launcher already
handles `browser:host` directives for every profile — it builds the host
lazily on the FIRST directive, so a harness backend that emits one is
served exactly like the dev instance.

### What an isolated boot does NOT stub

The premise is that everything except the provider processes is
production code, so three things that look like they could be stubbed
are not:

- **OS notifications.** `newIsolatedProviderApp` installs the real
  `transportNotificationSender`, the same one `runHeadless` does.
  `HarnessNotify` therefore SUCCEEDS and the send is observable on
  `notification:send`; presentation is the subscriber's job (the Windows
  launcher under `--soak`, nobody under a headless `--harness`, where the
  sender logs one line and returns nil), so the e2e spec covering the
  notification pipe executes the real emission.
  `HarnessNotify` is not the only source: the event mapping taps
  `emit`, so a mock-provider turn coming to rest raises a real
  `notification:send` on an isolated boot too. That is deliberate — the
  mapping and the device-tier preference gate are production code the
  harness should exercise — and it is why the e2e suite filters
  notification traffic by thread id rather than waiting on "the next
  send".

  `HarnessNotify` itself is the ONE exception, and it is explicit:
  it sends through `notifyOSUngated`, the single named bypass of
  `notifyOS`'s two gates. Both of them read something an e2e run cannot
  see or set — a per-kind preference the spec never wrote, and the
  attended-screen rules, which read window focus. A Playwright page HAS
  focus, so the default `notifyQuietWhen` ("focused") would silence every
  harness notification the moment a spec opened the app. The bypass is
  a named function rather than a kind without a toggle, and
  `TestOnlyTheHarnessBypassesTheNotificationGate` keeps its caller list
  at one. The MAPPED sends above still pass both gates in full, which is
  what keeps the gate itself production code under the harness.
- **pprof.** Still opt-in via `AGENT_OVERFLOW_PPROF`, but a BARE enable
  (`1`/`true`) binds an ephemeral loopback port on an isolated boot
  instead of `pprofserve`'s fixed `[::1]:6363`. Isolated boots are
  the one shape deliberately run N-at-a-time (a soak beside your own app,
  a harness per checkout), and the variable is usually INHERITED from a
  debug shell rather than chosen, so a fixed port would make every
  instance after the first fail to bind a port nobody asked it to claim.
  An explicit `host:port` is honoured verbatim.
- **Frontend assets.** `--harness` / `--soak` honour
  `FRONTEND_DEVSERVER_URL` even in a production-stamped binary (an
  isolated boot is already an explicit operator act). A shell that still
  exports that variable makes a harness launched from it silently serve
  an unminified, HMR-instrumented bundle, and every number a perf run or
  a soak then produces describes a build nobody ships. The boot logs a loud `WARNING:` line naming the dev server when
  this is actually happening.

## RPC surface

One WebSocket carries everything. The receiver implementation lives in
`internal/harnessrpc`; isolated boot registers it explicitly as
`main.Harness` with receiver-level `LocalOnly` policy:
`ws://127.0.0.1:<port>/ws?token=<token>`, frames per
`internal/transport/AGENTS.md`. The instance also serves the same mux on
the `::1` address it publishes in `<dataDir>/control.json`;
`harnessclient` dials that address when the file carries the instance's
token, because under WSL virtioproxy in-distro `127.0.0.1` goes through a
Windows relay. Call methods **by name**
(`{type:"rpc", id, method:"HarnessInfo", params:[...]}`); both the
`Harness` receiver and every bound `App` method (`CreateThread`,
`SendMessageWithOptions`, ...) share the wire. The whole Harness receiver is
`LocalOnly`: a LAN-bound harness refuses it for non-loopback peers.

A driver sends through `HarnessSend`, which sends as the page's default
send does: the options `buildSendOptions` builds (a fresh `sendId`,
an empty `consumeDraft`), so a send to a working thread
queues and the user row's id derives from the send id. Those options are
`frontend/src/test/fixtures/pageDefaultSend.json`, which a frontend test holds
to the builder and a Go test holds to the harness's. `HarnessApp.send`
(`e2e/src/harness-app.ts`) and `harnessclient.Client.Send` own that call;
`HarnessApp.startSession`, `stopSession` and `items` own the other driver
calls below.

The table below documents the stable harness methods, not the complete wire
surface. `HarnessListMethods` is generated by the running backend and includes
every App plus Harness method. Use `ao-harness rpc --list` for that full list.

| Method | Purpose |
|---|---|
| `HarnessInfo()` | Identity + evidence paths (DB, event-log dir, UI trace, frontend error log), the instance's `clientId`, `soakAutopilot` (`"off"` / `"arming"` / `"armed"` / `"failed: <reason>"`, where the autopilot arms on a goroutine that starts *after* the instance is published as a soak, so without the latch a soak that never armed looks identical to a working one), and `assetsFreshness`: the boot's embedded-bundle verdict (`match` / `stale` / `unknown` / `dev-server`). The binary embeds `frontend/dist` at BUILD time, so a `vite build` followed by a not-rebuilt harness binary silently serves the previous bundle; boot compares the embed against the adjacent on-disk dist, warns loudly on `stale`, and `ao-harness health` flags it. |
| `HarnessListMethods()` | Every method name reachable on the wire, sorted: the App's bindings and the Harness surface in one array of bare wire names. Lets a caller check an instance has the RPC it is about to call instead of discovering a version mismatch as an opaque `method_not_found`. |
| `HarnessEmit(channel, payload)` | Publish a raw event on the bus: the escape hatch for injecting one-off frames at the frontend. |
| `HarnessBrowserPressKey(threadId, pageId, chord)` | Type one chord (`{key, ctrl, meta, alt, shift}`, `KeyboardEvent.key` spelling) into a browser page's NATIVE view: the page becomes first responder and the key event enters through the window's own dispatch, so the engine's chord gate ([keyboard and focus](keyboard-focus.md#chords-in-the-page)) sees what a real keystroke would. Exists because OS-level input synthesis needs Accessibility trust a driver cannot assume. Real-engine boots only (`AO_HARNESS_REAL_BROWSER=1`); the fake and launcher-hosted engines refuse by name. |
| `HarnessBrowserScroll(threadId, pageId, x, y)` | Scroll a real browser page through the production manager's bounded operation. This is the provider-free native-rendering diagnostic; fake-engine boots refuse it. |
| `HarnessBrowserScreenshot(threadId, pageId)` | Capture a real browser page as viewport JPEG bytes (base64 on the JSON wire), so a scroll/render regression can retain exact before/after artifacts without OS screenshot or accessibility privileges. The call temporarily mounts an otherwise hidden page in a deterministic 900×600 CSS test rect (the native size follows the shell's CSS-to-client scale), then restores its prior active page and companion visibility. Fake-engine boots refuse it. |
| `HarnessWindowState()` | Read the isolated native window's outer DIP bounds, maximize/fullscreen/minimize flags, and its screen's DIP + physical work areas. Windowed boots only; headless instances refuse by name. This is the geometry assertion surface on hosts where OS accessibility automation is unavailable. |
| `HarnessWindowCommand(command)` | Drive one native action (`maximize`, `unmaximize`, `fullscreen`, `unfullscreen`, `minimize`, `unminimize`, `reveal`) or set one outer DIP `bounds` rect. Exactly one is required. `reveal` is the production bring-forward path (`uiwindow.Reveal`, what an OS-notification click and a second launch call), so "a maximized window stays maximized after a reveal" is a scriptable assertion rather than a click on a real notification. Animated transitions return before settling; poll `HarnessWindowState`. Windowed boots only. A background macOS window refuses `reveal`, `minimize`, `fullscreen` and their inverses, which would show it or take focus; `bounds` and `maximize` resize it. A `--foreground` macOS window runs rAF only while it is not covered, so `reveal` it right before any timing-sensitive send: a spring that shows `active` with no writes and a trace ring that stops growing is a covered window, not a frozen glide. |
| `HarnessWindowSnapshot()` | Capture the shell webview as a PNG (`pngBase64`) alongside the shell webview's logical DIP `width`/`height` (not the outer window bounds). Windowed macOS boots only; headless instances and non-macOS builds refuse by name. Calls `-[WKWebView takeSnapshotWithConfiguration:]`, which performs a web-process software snapshot paint (macOS AppKit ignores `afterScreenUpdates`), so it catches render-tree, layout, style and mask paint defects, not GPU compositor-only tile corruption. |
| `HarnessStartSession(threadId)` | Brings a thread's provider session up without a message, through the start the workflow runner uses (`startSessionTakingLock`). No page starts a session this way: a send starts one by itself. |
| `HarnessSend(threadId, text, atRestOnly)` | Sends `text` with the options the page's default send builds, through the composer's send under a fresh send id: `{queued, turnIndex, completionsAfter}`. Without `atRestOnly` a working thread queues the message (`queued`, no turn). With it the send is admitted only at rest: under the thread's action lock, a thread with a turn open, a message waiting for its turn to start, or a queued message not yet written refuses it and nothing is recorded. On a workflow thread, a phase the engine is running (decided by the engine, `TakeOverParked`) or a fan-out unit not already taken over refuses it before anything is taken over; a thread parked for a person is taken over as a composer send takes it. An accepted send names the turn its row was placed in; a turn the provider starts on its own before the message is written (a Claude scheduled wake) can take that index. `completionsAfter`, present only for an at-rest send, is the `provider:turn_completed` sequence read under the action lock once the send is admitted; a wait for the named turn's completion skips everything at or below it. Why an earlier turn's completion stays at or below it is the contract on `harnessHost.Send` (`internal/app/app_harness.go`). |
| `HarnessListItems(threadId, inlinePreviews)` | A thread's items in order, the assertion read and `ao-harness items`: the newest rows that fit the response budget, projected as the paged loads project them, so a long thread answers its tail only. A page reads bounded slices instead. `inlinePreviews` keeps payload previews inline where the projection's bounds allow. |
| `HarnessListThreadRows()` | Every non-archived thread ROW, drafts included. `App.ListThreads` hides a row until it has an item or a content-carrying draft, so this is the only read that can prove a row was *not* created (or read back what a just-materialized one was bound to). |
| `HarnessStoreStatus()` | The database's migration state: `schemaVersion` applied against `buildSchemaVersion`, the deferred watermark against the last deferred version, `deferredPending`, and `deferredFailure` (null when none). The release upgrade check polls it after a migrated boot until the deferred phases finish. |
| `HarnessPrimeTransferTemplate()` | Build the process's migrated database image now. A received conversation transfer clones it while it validates the history, and the first build in a process runs every migration, which on a loaded machine outlasts a transfer wait. `e2e` calls it on the receiving backend (`primeTransferRecipient`) before it starts a transfer. Idempotent; a failed build is returned and the next call retries. |
| `HarnessSeed(spec)` | **Strictly decoded** (unknown fields refused, positions reported, so a mistyped `treads:` fails instead of seeding nothing and returning success). Declarative fixtures: projects (existing path or generated git repo), threads, pre-baked turn/item history, project-scoped workflow definitions/profile/items, and `providerHome` files, which are slash-separated relative paths written under the harness-owned provider home (`<dataRoot>/home`, never the real one, even under `AO_HARNESS_KEEP_HOME`), for `.claude.json` MCP config, skills, settings, or a `.claude/projects/...` transcript paired with a thread's `sessionRef`. Returns created ids and the home paths written. |
| `HarnessReset()` | Blank slate without a reboot: pause the merged-PR worktree cleanup first (its poll and worker joined, their in-memory state dropped, resumed from nothing last, so a pass begun for one spec neither reads the forge into the next spec's invocation log nor acts on rows being deleted), set the global workflow pause and cancel every live run through the production cancel path, stop sessions (and again any session a stop's settled request woke its caller into, until none starts), settle in-flight turns, cancel and settle the commands another computer runs here and forget their receipts and logs (`remotejobs.Manager.Reset`: no project or thread owns them, so the cascade below would keep them), delete the workflow run records (`DeleteProjectWorkflowRecords`: production deletion drops these too under D25, but reset drops them first so the delete has no worktrees left to walk against a spec's fixtures), delete projects through the production cascade, remove workflow config/run dirs and generated seed workspaces, remove the provider trees under the harness-owned home (`.claude`, `.claude.json`, `.codex`: seeded `providerHome` fixtures plus the transcripts mocks wrote, which would otherwise leak into the next test's import scan), drop the cached session-import scan (its dedup is a projection of the rows just deleted, and nothing but a finished import run invalidates it), clear persisted UI view state (`ui_state` rows name entity ids: the workflows navigation stack persists work-item ids, and a surviving row makes the next test's fresh page restore a selection onto deleted rows; the wipe also takes the user and device settings tiers, which live in the same table since `internal/settings/residency.go`, so the reset drops the settings cache with it and both return to their defaults), discard the event bus's retained history (a fresh loopback page replays `notification:activated` from zero, so an activation one spec sent would otherwise open, or toast the absence of, its target on the next spec's page), and drop harness-owned state (scenario rules, active replay, in-flight recording, mock registrations, the fake forge's fixture and invocation log, the fake trackers' tenants, request log and servers, the Claude usage answers, the provider release feed's seed), after removing every tracker connection, which ends its board subscriptions. The pause is then **cleared**, not restored, so a spec that deliberately left the engine paused cannot hold every later spec's runs in the same worker. Recorded bundles survive. Reload the page after. |
| `HarnessSetScenario(spec)` | Install/replace a mock scenario rule (library `name` or inline `scenario` JSON, optional `cwd` and `sessionRef` scopes, described in "Scoping a scenario" below). Validated at set time. |
| `HarnessClearScenarios()` / `HarnessListScenarios()` | Drop rules / list library + active rules. |
| `HarnessListMocks()` | Registered mock processes in spawn order, dead ones pruned by a PID probe (30s grace so a just-exited mock's terminal reports still land). Each row carries `openGate` (the `waitSignal` gate the mock is currently blocked on, empty when none), `startupGate` (the scenario's `startupGate` while the mock holds its first frame behind it, beside any `openGate`) and `pendingAdvances` (advances buffered for gates that have not opened yet), the state a stuck `advance` await is diagnosed from. |
| `HarnessUpdateWorkReason()` | What a service update or restart would wait for now (`updateWork`, the production admission check), or `""` when the host is idle. Read-only: admission stays open and no update starts, so a spec can assert what holds an update on a boot with no updater. |
| `HarnessStallProviderEvents(threadId)` / `HarnessReleaseProviderEvents(threadId)` / `HarnessPendingProviderEvents(threadId)` | Hold the thread's provider event worker the way a handler stuck on a slow write would: every event read from its provider afterwards queues unhandled until the release. The stall returns once the worker holds it, so the pending count read after it is the stall and what queued behind it; when the worker does not reach it within 10 s it fails and holds nothing. A session stop's drain gives up on the held worker at its stall bound (the `drain-stall` timing entry), so a spec can run a replacement start with the stopped session's frames still queued. One stall per thread at a time. The pending count is the events queued and not handled yet, the stall included. |
| `HarnessRequestWaits(tokens)` | Which of the given request tokens a tool call holds right now, read from the thread tools' wait registry: `{token: bool}` naming every token given. True for a spawn, send, ask or new assistant from before its message is dispatched until its response is written; false before and after. It is how a spec orders "the call is waiting" before "the responder may reply". A request's Agents row is no answer to that: an armed wake keeps it listed after the wait ends. An empty list or a blank token is refused. |
| `HarnessThreadsWorking(threadIds)` | Which of the given threads still run or owe a turn, and what, in the order given; a thread at rest is left out: `[{threadId, activeTurn, pendingSends, waitingOn?, compacting}]`. It answers what `threadWaitingOn`, the read the thread tools and Agents rows use, answers, with that read's limits: an open turn, a message queued or written with its turn still to open, a session prompt waiting (`approval` or `question`), and a compaction, read from triage and the queue in two steps outside the dispatch lock. A loop, a watch or an open run is no turn. At rest is what the thread holds now, not a promise that nothing follows: a Claude turn a soft round-close settled reads at rest, and the same turn reopens when the CLI continues it ([turn lifecycle](turn-lifecycle.md)). Store rows and the sidebar's sends-pending publication answer nothing here; a caller that needs the store settled reads it too, as the upgrade corpus's `assertAtRest` does. An empty list or a blank id is refused. |
| `HarnessClearThreadProviderCursor(threadId)` | Fault injection for an idle thread: clear AO's durable provider cursor without touching the mock process or transcript, so recovery must choose a fresh thread. Refuses an active turn or an already-empty cursor. |
| `HarnessMockCommand(mockId, cmd)` | Drive a live mock: `advance` (release a `waitSignal`/`stall` gate), `emit` (inject wire lines, `${VAR}`-substituted), `exit` (code), `login_complete` (settle a Codex device-code sign-in; `error` empty succeeds and writes the credential, set fails with that text). |
| `HarnessSetClaudeUsage(spec)` | Make the isolated Claude usage endpoint answer `limits` (`kind`, `group`, `percent`, optional RFC 3339 `resets_at` and scoped `model` display name, as `/api/oauth/usage` spells them) for the credential whose mock token names `email` (`claudefake`), then read the selected Claude account. It returns once that reading is cached and auto-switch has decided on it (`accountswitch.Coordinator.Settle`), so an assertion right after it sees what the reading changed. A failed read is its error, so the selected account needs an answer first; so is a read or decision not done within 10 s, below the client's RPC wait, naming what it was waiting for: the provider's account lock (to check for an outside login, or to read the usage), the auto-switch pass still deciding, or a continue still running. An outside login's identity probe that already started runs to its end, since the CLI it starts can be rotating the login. Empty `limits` clears the answer. An identity with no answer is refused, as every isolated boot refuses the endpoint by default. |
| `HarnessSetProviderUpdateFeed(spec)` | Make the isolated provider release hosts (`updatefake`) advertise `latest` for both Claude and Codex: one of `99.0.0`, `99.0.1`, `99.1.0`, and make it the version the mock provider's `update` installs. The default, and an empty `latest`, is `99.0.0`, the mock provider's own version, so no boot offers an update unless a spec seeds one, and an update with nothing seeded changes nothing. Release notes exist for `99.0.1` and `99.1.0` up to `latest`, plus a `99.1.0-beta.1` prerelease tag the notes filter drops. It checks nothing; follow it with `CheckProviderUpdates`. Refused under `AO_HARNESS_KEEP_HOME`, since the mock's install state lives in the home. `HarnessReset` restores the default feed and the mock's `99.0.0` install, moving the mock's mtime when an update had run so the app reads its version again, and then checks the providers again so later specs hydrate a state that offers no update. Codex has an updater only when the mock sits under a `packages/standalone/releases/` directory; elsewhere its check reports no updater. |
| `HarnessForgeSeed(fixture)` | **Strictly decoded.** Add repositories, pull or merge requests, comments, review threads, CI and attachments to the fake forge (`forgefake.Fixture`). Reseeding a forge and project replaces it. Returns the fixture with generated ids filled in. |
| `HarnessForgeOrigin(project)` | Create the bare origin repository of a forge project and return `{root, path}`: `root` is a directory the harness process creates under the data root on the first call (`forge-origin-*`, the git proxy serves it), `path` the repository under it, the one a spec pushes a pull's head to (`forgeOrigin`, `publishPullRequest`). A later call answers the same origin. A commit the fake forge makes on a pull (an applied suggestion) is written only to an origin created this way and still plain: no symbolic link or special file anywhere in its path or tree, a bare repository by git's own answers, no alternates (`internal/harnessrpc/forge_origin.go`); any other is refused and the fake keeps a generated sha. |
| `HarnessForgeInvocations(since)` | Every recorded forge call after sequence `since`, a union on `via`: a `gh`/`glab` invocation (`cli`: argv, cwd, stdin, exit status) or a forge API request (`http`: forge, host, method, path, status, detail), each with the route that answered or `unhandled`, and `dropped`: how many calls of that window the log's bound evicted before the read. Each call is also a `harness:forge` event. |
| `HarnessTrackerSeed(fixture)` | **Strictly decoded.** Add Jira sites, Tempo accounts and Linear workspaces to the fake trackers (`trackerfake.Fixture`), replacing any seeded under the same site or workspace key, and return where each is served: `{jira: {site: url}, tempo, linear}`, loopback URLs a spec can call the fake's own REST on. The first seed after the boot or a `HarnessReset` starts the servers and fixes the Jira sites they serve; a later seed naming another site is refused. |
| `HarnessTrackerRequests(since)` | The fake trackers' recorded requests numbered after `since` (`trackerfake.RequestLog`), credentials redacted, and `dropped`: how many the log's bound evicted. |
| `HarnessTrackerFault(fault)` | **Strictly decoded.** Arm a fault control on the fake trackers (`trackerfake.Fault`: `origin`, `route`, `kind`, `times`, and a refusal's or rate limit's answer) after every one armed. A `hold` keeps the requests it matches unanswered, each logged `held` meanwhile, until `HarnessTrackerRelease`. `HarnessReset` disarms every fault and drops what the holds keep. |
| `HarnessTrackerRelease(release)` | **Strictly decoded.** End the holds armed on exactly `origin` and `route`: they stop matching, and the requests they keep are answered as usual, or with `drop` have their connections closed with nothing applied. A release naming no armed hold is refused. |
| `HarnessMergedPRPoll()` | `lastPassStartedAt`: when the merged pull request poll's last pass that ran to its end began, in Unix milliseconds, 0 before one has. A pass that began at or after a repository's read came due has read it, or found nothing of it tracked. |
| `HarnessForgeOffline(offline)` | Make the fake forge unreachable or reachable again. While offline every `gh`/`glab` call exits 1 with the CLI's own connection failure and every forge API request is dropped without a reply (route `offline`); the seeded state waits for the forge to come back. `HarnessReset` brings it back. |
| `HarnessForgeRateLimit(limit)` | Put one quota pool of the fake forge (`forge`, `pool`: GitHub `core` or `graphql`, GitLab `throttle_authenticated_api`) under a rate limit until `reset` (unix seconds). With `remaining` 0 the pool refuses every forge API request as the forge does (route `rate limited`); otherwise it answers and reports the remaining quota of 5000 in its rate-limit headers. The limit lifts at `reset`; `HarnessReset` clears it. |
| `HarnessForgeAdvanceJob(advance)` | Move one current CI job of a seeded repository to a later state, as its runner would (`forgefake.JobAdvance`: `forge`, `project`, the job by `job` name, the newest attempt of it, or by `id`, its new `status`, optionally a new `log` and, on GitLab, an `artifacts` archive). The pipeline's status follows. Returns the job. |
| `HarnessBackgroundFetchPass()` | Run one pass of the unattended fetch cadence over every project, as its timer would, and return when it ends. An isolated boot never starts the cadence. The pass honors the background fetch setting, the per-repository freshness window and the failure backoff; `HarnessReset` forgets the last two. |
| `HarnessRecordStart(name, threadId)` / `HarnessRecordStop()` | Capture a replay bundle: DB snapshot at start + the event-log slice recorded until stop. Start requires the thread to be idle (no turn in flight) so the snapshot/event boundary is exact; a failed stop discards the recording and frees the name. |
| `HarnessReplayBundle(name, opts)` | Restore a bundle's DB snapshot and replay its events with original timing. Refused while another replay is active (checked before the destructive restore). |
| `HarnessListBundles()` | Enumerate saved bundles. |
| `HarnessReplayStart(path, opts)` | Replay a raw event-log NDJSON file (no DB restore). |
| `HarnessReplayPause/Resume/Step/Stop/Status()` | Playback control; `Step` releases exactly one event while paused. |
| `HarnessUIQuery(spec)` | Ask the attached frontend bridge a question and wait up to 10s for the answer, but only ~250ms when NO client is connected to the event bus at all, since there is nothing to wait for and a headless script's twenty probes should not cost four minutes. A connected client with no bridge in its bundle is indistinguishable from a slow one and still waits the full timeout. See "Frontend bridge and perf" below. |
| `HarnessUIQueryReply(id, result)` | The bridge's answer path. Called by the page, not by a test. A reply for an id with no waiter is dropped silently. |
| `HarnessPerfStart(spec)` / `HarnessPerfStop()` / `HarnessPerfStatus()` | Arm, stop and inspect a perf run. Stop returns one report folding the in-page meters and the Go-side samples. |

`ReplayOptions`: `speed` (multiplier), `maxGapMs` (cap long recorded
gaps), `startPaused`, `threadFilter`. Status transitions push on the
`harness:replay` channel, so a test can await
`{state:"done"}` instead of sleeping. Pause takes effect even mid-gap
(no event escapes after Pause returns); a step during a pause releases
the next event immediately, skipping the recorded gap; a second Step
while one is still pending errors instead of silently coalescing.

### Scoping a scenario

A rule may name a `cwd`, a `sessionRef`, both, or neither. Every selector
it declares must match; the narrowest matching rule wins
(`sessionRef` > `cwd` > catch-all, and a rule naming both beats either
alone). Ties keep the earliest rule installed. Setting a rule with the
same three selectors REPLACES it.

`sessionRef` is matched against the mock's registration `ResumeRef`, which
is argv-derived and read once at process start. That bounds it in two ways
a test has to plan around:

- It is **empty on a session's first spawn** (there is nothing to resume
  yet), so a session-scoped rule binds only RESUMED sessions. The sequence
  is: start the turn (which matches the cwd-scoped or catch-all rule), read
  `sessionRef` off the thread row, install the session-scoped rule, then
  `StopSession` + `HarnessStartSession` so the app respawns with `--resume`.
  `e2e/tests/harness.spec.ts` walks exactly that.
- It is **always empty for Codex**, whose app-server resumes a thread
  through the `thread/resume` JSON-RPC method on an already-registered
  process rather than through a launch flag, so `HarnessSetScenario`
  refuses `sessionRef` on a codex scenario at set time. Scope Codex
  mocks by `cwd`.

### Seeding vs. live turns

`HarnessSeed` writes ordinary thread *completed history*, the rows the app
itself would have persisted after the fact. A thread's whole history goes in
as one `Store.InsertThreadHistory` batch, so size is a seed's shape and not
its cost. Two fields describe fixtures too large to spell: a turn's `repeat`
seeds that turn that many times in a row, each at its own turn index and
minute, and a payload's `padBefore` / `padAfter` wrap its `data` in that many
bytes of generated filler lines. An item's `id` is minted unless the spec
sets it, for a row another row's meta must name. A 38k-item thread with a multi-megabyte tool
output in it is a few lines of spec. Workflow items are different: the
seeder writes definitions/profile files to the production project config layout
and calls `WorkflowStartRun`, the one start path every producer uses; the run
executes through the real engine and mock provider. It never inserts work-item,
phase, or unit rows directly.

The project-level workflow seed shape is:

```json
{
  "workflows": {
    "definitions": [{
      "name": "review-flow",
      "yaml": "id: review-flow\n...",
      "prompts": {"review-flow.md": "Review the change..."}
    }],
    "profile": "reliability:\n  watchdog: 100ms\n  backoff: [1ms]\n",
    "items": [{
      "workflow": "review-flow", "goal": "Review this change",
      "seeds": {"goal": "Review this change"},
      "stepMode": false, "count": 2, "target": "done"
    }]
  }
}
```

Definition `name` is a filename stem; YAML retains the authoritative workflow
id. Prompt keys are confined sibling-relative paths. `count` defaults to one,
and `target` defaults to `running`; supported targets are `running`,
`needs-human`, and `done`. A spec expands to at most 100 workflow items.
There is no queue to order against (rev 2): every run starts immediately and is
bounded by provider resource capacity. A `running` target returns as soon as the
run has started; the other two subscribe to `workflow:item-state` **before**
starting, so a run that reaches its target inside the start call cannot be
missed, and fail loudly (30s) rather than hanging if it rests somewhere else. A
fixture that must exist without executing is seeded with the global pause set
(`WorkflowSetGlobalPause`), which holds its first phase without parking it.

Live ordinary-thread behaviour (streaming, approvals, turn lifecycle) remains
the mock provider's job: create a thread, send to it, and let the scenario
stream.

**Gotcha:** `App.ListThreads` hides draft threads (no items yet) from
the sidebar. A seeded thread with no turns (or a live thread before
its first message lands) is invisible in the UI until its first
message exists. Tests that open the UI first must seed at least one
turn, or send the message before navigating.

## The mock provider (`cmd/ao-mockprovider`)

One binary impersonates both providers, sniffing argv: Claude's
`--input-format stream-json` NDJSON session (plus the `--max-turns 0`
probe), and Codex's `app-server` JSON-RPC 2.0 (plus `--version`
satisfying both version gates). Scenarios script what it streams.
Protocol strictness is deliberate on both adapters: Claude
`control_request`s are acked with the real CLI's wire keys per subtype
(pinned against the 2.1.237 binary), and a Codex request the mock does
not implement answers JSON-RPC `-32601` rather than silence, so
`codex.IsMethodUnsupported` fallbacks are reachable under the harness.

**Known limitation: auth is always healthy.** The mock never models
login state: both adapters present a logged-in, non-expired account, and
no scenario step can drive logout, token expiry, or an auth error shape.
Auth/credential UX is testable only against real CLIs
(`make provider-smoke`).

### Scenarios (`internal/harness/scenario`)

A scenario is a JSON document: `onStart` steps, `turns` (each a step
list consumed per user message, with an optional `continuation`: the
steps the model takes after a Stop hook blocks the turn's end, Claude and
Codex only), and `afterTurns` (`repeatLast` | `silent` | `exit`). Steps:

- `emit`: write wire lines (`delayBetweenMs`, or `chunkBytes` +
  `chunkIntervalMs` for partial-line stress, or `coalesce` for the
  opposite: every line in ONE stdout write, the multi-envelope read a
  fast provider produces),
- `fixture`: stream a recorded NDJSON fixture file (`fromLine`/`toLine`),
- `delayMs`, `writeFile` (real workspace mutations so diffs/git are real),
- `approval`: raise a permission request, branch `onAllow`/`onDeny`;
  Claude requests may name `toolUseId` and `agentId` (the subagent's
  task id), the correlation fields that scope a prompt to an agent's
  card (omit them for a main-agent prompt),
- `waitSignal`: block until a named `advance`,
- `stall`: hang until `advance` (or `durationMs`),
- `repeat`: run a nested step list `count` times, or forever when
  `count <= 0`,
- `mcpCall`: call one of the app's own MCP servers for real
  (`server`, `tool`, `args`, optional `toolUseId` / `timeoutMs`),
- `mcpList`: list one of those servers' tools over the same real MCP
  session (`server`, optional `timeoutMs`), writing nothing to the
  provider wire,
- `capture`: bind a `${VAR}` from a regex over text the scenario can
  already spell (`var`, `from`, `pattern`),
- `exit`: die with a code mid-turn.

Lines substitute `${SESSION_ID}`, `${THREAD_ID}`, `${TURN}`,
`${TURN_ID}`, `${REQUEST_ID}`, `${CWD}`, `${USER_INPUT}` (the turn's own
user text, on both providers), inside a `repeat` body
`${ITER}` (1-based iteration), and after an `mcpCall` step
`${MCP_RESULT}` / `${MCP_TOOL_USE_ID}` for the rest of that turn.
`${MCP_RESULT}` is raw text: an author placing it inside a JSON string
must quote it, as with any variable.

A `capture` step binds anything else. The values a thread-tools spec
needs are minted after the scenario is installed: the request token in
the footer of the message a thread is handed, or the id of a thread a
spawn just created. The step reads one out of `${USER_INPUT}` or
`${MCP_RESULT}` with a regular expression (its first capture group, else
the whole match) and binds it for the rest of the PROCESS, which is what
lets the turn a wake starts name the token the previous turn was given.
A pattern matching nothing binds nothing and reports `fixture_error`,
because a literal `${VAR}` reaching a tool argument is a silently wrong
call.

#### `mcpCall`: exercising the built-in MCP servers

`mcpCall` is the one step that makes the mock a real MCP CLIENT.
It resolves `server` in the MCP configuration the app handed this
process at spawn (Claude's `--mcp-config`, Codex's `thread/start`
`config.mcp_servers`), runs a streamable-HTTP session against that
endpoint (`initialize`, `notifications/initialized`, `tools/call`,
reading a JSON body or an SSE stream), and frames the call the way the
CLI would: Claude an `assistant` `tool_use` named
`mcp__<server>__<tool>` followed by the matching `tool_result`; Codex
an `item/started` + `item/completed` pair for an `mcpToolCall` item.
The tool_use goes out BEFORE the call, so the app renders a running
tool row for as long as the tool takes.

`ao-thread-tools`, `ao-browser-tools` and `ao-remote-tools` are reached
the same way: the step names the server, the app's own registration
supplies the endpoint. Endpoint, per-thread token and headers stay
inside the mock process.

Nothing about a failed call fails the scenario. A server the app did
not configure, a transport error, a timeout (`timeoutMs`, default 60s
because the thread tools park a call for up to 20 minutes, so a spec driving
one states its own), a JSON-RPC error and a tool result with
`isError: true` all reach the wire as an error tool result and the
control channel as `mcp_result`, which is how a spec asserts a refusal
(a disabled tool's error text) rather than waiting on a hang. An
interrupt aborts the in-flight HTTP call: the report still lands, the
result frame does not, and the interrupted turn's terminal sequence
settles the row.

`mcpList` is the handshake half: `initialize` plus `tools/list` against
the same endpoint, posted as an `mcp_tools` report carrying the server
`instructions` and the tool names in the server's order. It writes no
wire frame, because a real CLI lists a server's tools off the
transcript. It is the only surface that says which tools a live session
can see, so a spec proves a capability switch there: flipping the
thread-tools switch empties the list in a session nothing restarted,
while a call made anyway is refused by name. `HarnessApp.awaitMcpTools`
in `e2e/src` is the spec-side await.

An `mcpCall` does not pace an unbounded `repeat`: it answers as fast as
the server does.

Scenario-level knobs sit beside the step lists. `startupGate` holds
the first frame that proves the provider is up (Claude's first
`system/init`, Codex's and ACP's `initialize` response) behind a named
gate, once per process, so the app's cold-start window is drivable. It
reports `waiting_signal` with the gate's name and `startup: true`, and the
first advance naming it releases it whenever it arrives, before the hold
opens or while a step gate is open; no step gate takes that name, and a
later advance naming it is discarded. A scenario file loaded without a
control channel cannot set it, and the retired `startupDelayMs` is
refused with a message naming `startupGate`. `exitDelayMs`
holds the process after the app closes its stdin, capped at 2.5s (below
the app's close grace), so the window while a session shuts down is
drivable. `providerVersion`
downgrades the version the mock claims (Codex `initialize` userAgent,
Claude `system/init.claude_code_version`), which is what every
per-method version gate reads; the default is above every gate, so this
is the only way a spec exercises a gate's fails-closed branch. It does
not reach `--version`, the account probe, one-shot text generation, or
the Claude sign-in. Those invocations answer and exit before a scenario
loads. `sessionStartHooksOff` runs none of the SessionStart hooks the
app registers, as a CLI whose user turned hooks off does.

`claude.holdQueuedInput` selects how the Claude mock consumes a user
envelope that arrives while a turn is running. The `command_lifecycle`
`queued` ack is written on arrival either way. Off, the mock picks the
envelope up into its own turn at once. On, it holds the envelope:

- A `drainQueuedInput` step consumes every held envelope into the running
  turn: the `started` ack and the replay echo with no `system/init` and no
  new turn, and a `queued_command` attachment carrying the client uuid as
  `source_uuid` in the transcript. This is the CLI's mid-loop consumption.
  Validation rejects the step in a scenario that holds no input.
- A `cancelQueuedInput` step retires every held envelope unrun: a
  `cancelled` ack with no `started`, no echo and no transcript entry, the
  CLI's answer to a cancel of a queued message. The same validation applies.
- Input the turn never drains is picked up when the turn ends, so the
  replay echo that confirms a queued message lands after every row that
  turn still wrote. This is the CLI's turn-pickup consumption, and the case
  where the backend moves the message's row past output streamed since
  dispatch.

See claude-wire.md §Queued-message consumption.

`codex.keepHistory` records each `turn/start` input in the mock's thread
store as it arrives, before any echo, as Codex writes a user message to
the thread's rollout when it takes it in. A later mock process that
resumes the thread posts one `history_resumed` report per recorded input,
so a spec can show what a resumed agent already holds, including a
message the app never saw confirmed.

A Codex sign-in is the exception among those: its argv is a plain
`app-server`, so it reaches the ordinary adapter and DOES register on
the control channel. That is deliberate — the device-code flow finishes
on a screen this process cannot reach, so `login_complete` is the only
way a test can finish one — and it is why the boot-mode provider
environment reaches sign-in spawns as well as sessions. Account probes
stay out: one invocation, no behaviour to command.

An unbounded `repeat` must contain a pacing step among its direct
children (`delayMs > 0`, `stall`, `waitSignal`, `approval`, or an `emit`
with `delayBetweenMs > 0`). Validation rejects a hot loop. Its body runs
**unreported**, so a forever-loop cannot flood the control channel or the
event bus with per-step reports; an interrupt still aborts it at the next
step boundary.

An inbound provider interrupt aborts the active scenario in the shared engine.
It releases a blocked `waitSignal`/indefinite `stall`, skips all remaining
steps at the next boundary, reports `turn_interrupted`, and then writes the
provider-native terminal sequence: Claude's successful control ack
(`{"still_queued":[]}`) followed by
`result{subtype:error_during_execution, terminal_reason:aborted_streaming}`;
Codex's successful RPC response followed by
`turn/completed{turn.status:interrupted}`. An interrupt received with no active
or dispatching turn is a no-op and cannot poison the next turn.

The Claude mock also kills the background tasks the session announced, the
way the CLI does (claude-wire.md §Background task ownership): before the
ack, every running or parked async agent and the background shells it owns
get their `background_tasks_changed`, `task_updated{killed}` and
`task_notification{stopped}` frames; after it, a foreground command still
running gets `task_notification{stopped}` with `output_file:""`; the main
thread's own background shells survive, and the result carries
`subagent_stats.killed.system`. The mock reads the tasks off the frames it
wrote (`cmd/ao-mockprovider/claude_tasks.go`), scenario emits included, so a
scenario announces a task exactly as the CLI does and never scripts its
kill.

The embedded library (`internal/harness/scenario/library/*.json`)
ships ready-made scripts. `HarnessListScenarios` returns the current
list. With no rules set, every mock gets its provider's default, so a
zero-config harness still streams a sensible reply.

General-purpose scripts: `streaming-text` (Claude default),
`thinking-then-text`, `tool-call`, `tool-approval`, `file-edit`,
`file-edit-diff`, `session-death`, `stall-forever`, `step-gated`,
`soak-background-agents` (three async `local_agent` subagents streaming
forever; see [soak-rig.md](soak-rig.md)), `codex-basic` (Codex
default), `codex-approval`.

The two file-edit scripts are not interchangeable. `file-edit` writes a
file and answers with a plain-string `tool_result`, so triage extracts
no diff and the card renders a disabled header — the shape most tools
actually produce. `file-edit-diff` answers with the real Edit
`tool_use_result` (`filePath` + a two-hunk `structuredPatch`), which is
also used in `bench-mixed-turn`. Both persist an inline diff payload and
exercise diff rows, expand-to-load, and the `collapseDiffPreviews` default.
Their payload claim is pinned by
`internal/triage/scenario_file_edit_diff_test.go`, which drives the
scenario's own lines through the real parser and Router.

Bench scripts (`bench-burst-stream`, `bench-active-stream`, `bench-mixed-turn`, `bench-giant-turn`,
`bench-subagent-fanout`) are the load workloads. Finite scripts end with a
`result` envelope; `bench-active-stream` runs until the benchmark interrupts
it after the requested duration and verifies the reveal drain. This gives
every bench an explicit completion boundary. See the bench section below.

Usage-limit scripts, one per provider: `usage-limit-claude` (a
`rate_limit_event` with `status: "rejected"` plus an `assistant` envelope
carrying the `rate_limit` error enum) and `usage-limit-codex` (an `error`
notification with `codexErrorInfo: "usageLimitExceeded"` and
`willRetry: false`, then `turn/completed` with `status: "failed"`). Both
drive the same downstream decision: `provider.FailureReasonUsageLimit`,
which parks a workflow run as `OutcomeProviderUsageLimited` rather than
failing it. Neither can arm `internal/usagebackoff`'s durable per-account
hold. That ledger is fed exclusively by an HTTP 429 from Anthropic's OAuth
usage endpoint (`claude.ProbeRateLimits`), which is out of band from both
stdio streams, so no scenario can reach it.

Codex wire-shape fixtures, each written against a specific behaviour
the typed stream alone cannot express. Read the scenario's own
`description` before changing one, it names the regression it pins:

| Scenario | What it reproduces |
|---|---|
| `codex-collab-two-deliveries` | One child answers TWICE in a single parent turn, both envelopes stamped with the same passthrough `turn_id`. Keying delivery identity on that turn id collapses them onto one row. |
| `codex-collab-parallel-children` | Two children spawned in one parent turn, both answering into it. Each `FINAL_ANSWER` must land on its own completion row linked to the correct spawn. |
| `codex-collab-progress-message` | A `Message Type: MESSAGE` progress delivery in its ENCRYPTED form (plaintext header block plus an `encrypted_content` tail) followed by the real `FINAL_ANSWER`. A single-text-block parser drops the progress beat entirely. |
| `codex-collab-send-message-queueonly` | `send_message` (QueueOnly): the parent messages a running child, no child turn starts, and the typed wire is indistinguishable from `followup_task`. The raw function-call name is the only verb evidence. |
| `codex-collab-reload-after-unload` | A terminal child re-loaded by `followup_task`, which re-fires the SAME spawn activity. The repeated ownership registration must not mint a second spawn event. |
| `codex-steer-while-running` | A turn that parks mid-stream so sends reach it through `turn/steer`. The mock answers each steer with the `userMessage` echo carrying the `clientUserMessageId` back as `clientId`, the identity every codex pending send is registered by. |
| `codex-revert-paginated` | A thread on a current app-server that takes the paginated history AO asks for at >= 0.148, so edit-and-resend cuts it in place with `thread/revert`. |
| `codex-revert-legacy` | The same thread against an app-server reporting `codex_cli_rs/0.147.0`: legacy history for life, so edit-and-resend must fall back to `thread/fork` and repoint at a new provider thread id. |

### Claude framing contract

The mock's Claude adapter owns two protocol behaviours, exactly like
the real CLI, so scenario authors cannot break the app's turn
lifecycle:

1. **`system/init` is emitted per user turn** (after the user message
   arrives), never by scenarios. The app opens a logical turn only
   when init lands with a pending send registered.
2. **A turn-opening user envelope is recorded, then echoed.** The
   transcript entry goes out as a `transcript_mirror` frame
   (`--session-mirror`), which confirms the pending send, then the
   `isReplay: true` echo (`--replay-user-messages`), which the adapter
   withholds for the text the 2.1.284 replay filter rejects
   (`claudeReplayEchoFiltered`). An envelope drained into a running turn
   is echoed and never mirrored as a user entry, like the CLI.
3. **Each accepted user envelope appends a minimal provider transcript** under
   the harness's redirected `.claude` home. This is durable mock context, not
   app state: restarting the backend against the same data root exercises a
   production cold resume without reading a real provider home.

Scenarios must still frame their own assistant content: a
`stream_event message_start` carrying the assistant message id before
text/thinking blocks (that registration is what dedupes the coalesced
`assistant` envelope, and without it the app renders the text twice), and
`message_stop` after. `library_test.go` enforces both invariants on
every shipped scenario, and `library_parsers_test.go` feeds every line
through the real Claude/Codex parsers.

### Control channel (`internal/harness/control`)

At spawn, the mock reads `AO_HARNESS_CONTROL` /
`AO_HARNESS_CONTROL_TOKEN` from its environment and registers over
loopback HTTP; the harness answers with its scenario (most specific
rule wins: cwd-scoped beats catch-all). Those variables are injected
into provider spawns only (`App.providerExtraEnv`), never exported
process-wide, so terminals, git hooks, and other harness children don't
inherit the control credentials. `AO_HARNESS_WORKSPACE_ROOT` (the data
root) rides along: a mock whose cwd is outside it refuses `writeFile`
steps with a `fixture_error`, the mock's own check behind the app-side
workspace boundary. The mock then long-polls for
commands and posts progress reports (`registered`, `turn_started`,
`user_input`, `step_started`, `step_completed`, `waiting_signal`,
`advance_released`, `advance_buffered`, `approval_pending`,
`approval_decided`, `turn_interrupted`, `history_cut`, `history_resumed`, `mcp_result`,
`mcp_tools`, `fixture_error`, `session_config`, `injected_items`,
`session_start_context`, `scenario_done`, `exiting`),
which the harness re-emits as `harness:mock` events
(`{mockId, protocol, cwd, scenario, report}`). Tests await these
instead of sleeping.

The advance pair makes gate handshakes assertable instead of inferred:
`advance_released` (gate named in `report.gate`) fires when an advance
actually opens a gate, either immediately or later when a buffered
advance is consumed by the gate opening. `advance_buffered` fires when an advance
matched nothing and was parked (`report.openGate` names the gate that
WAS open and didn't match, empty when none); its `detail` is empty for a
real buffering and marks a DISCARD when the per-turn buffer was full.
`mcp_result` carries an `mcpCall` step's outcome: `detail` is
`<server>/<tool>`, `result` the joined text the tool returned (or the
failure text), `isError` whether the call failed. It is the only
surface that says what a built-in tool actually answered, refusals
included; `HarnessApp.awaitMcpResult` in `e2e/src` is the spec-side
await. `mcp_tools` is an `mcpList` step's answer: `detail` is the server,
`result` the `{instructions, tools}` JSON it listed.
`fixture_error` reports a step that could not do its job (unreadable
fixture file, rejected `writeFile`, a `capture` pattern that matched
nothing). Without it such a turn is a silent
provider with evidence only in the mock's stderr. `session_config`
posts once per mock with the permission/sandbox configuration the app
actually launched it with. `injected_items` carries the messages a Codex
mock received through `thread/inject_items` (`report.injectedItems`, each
`{role, text}`), posted before the answer; `HarnessListMocks` latches them
on the mock's row as `injectedItems`. `session_start_context` reports one
run of the SessionStart hooks the session was launched with, where its CLI
runs them (`report.sessionStartRun`, `{source, contexts}`, the contexts of
the hooks that delivered), posted before the frames of the run's outcome;
`HarnessListMocks` latches the first 32 on the mock's row as
`sessionStartRuns`. `stop_hook` reports one run of a Stop hook the
session was launched with, at the end of a turn the model ended
(`detail` `block` or `allow`, and `input` the reason a block gives the
model), posted before the frames of its outcome. `scenario_done` is per TURN: every turn that
runs its step list to completion reports it for its own 1-based turn
number, repeated (`repeatLast`) turns included. Await it with the turn
you drove, not just its first occurrence. `user_input` additionally carries `report.input` and
`report.sessionRef`: the exact text the adapter received and the Claude
session/Codex thread that received it. This is the assertion surface for both
prompt selection and session routing; neither can be recovered reliably from
the stored transcript or a Codex app-server process id. A mock that reported `exiting` refuses further
`HarnessMockCommand`s (nothing would consume them). Without the env
vars (or if the harness dies), the mock falls back to scenario-file /
builtin behaviour and still works standalone.

## The fake forge (`cmd/ao-mockforge`)

An isolated boot never runs the developer's `gh` or `glab`: their login
and the network behind them are outside the harness boundary.
`internal/git` executes every forge CLI through one seam
(`WithIsolatedForgeCLIs`, set by `App.newGitCore` under isolation), which
runs `ao-mockforge` with `AO_FORGE_CLI` naming the CLI it stands in for.
Unconfigured, the call fails with `ForgeCLIUnavailableError` before
anything is executed. Git itself still resolves on `PATH`; terminals the
user opens are ordinary shells under the redirected `$HOME`.

`ao-mockforge` holds no behavior. It forwards argv, cwd and stdin to the
harness over the control channel (`POST /forge`, the same loopback
listener and token as the mock provider, injected through
`App.providerExtraEnv`) and prints the answer. The engine
(`internal/harness/forgefake`) answers from the fixture
`HarnessForgeSeed` installed, records every call, and publishes it as a
loopback-only `harness:forge` event. A call it has no handler for fails
with its full argv, so a spec sees a changed invocation as a failure
rather than an empty PR. The same engine answers the forge API
transport over HTTP on its own loopback listener, started beside the
control server and handed to the boot as its isolated forge base and
fixed token ([forge transport](forge-transport.md#isolation)). Specs use
`e2e/tests/forge-helpers.ts`; the route table, the handled and unhandled
invocations and how to add an endpoint are in
[forgefake/AGENTS.md](../../internal/harness/forgefake/AGENTS.md).

### Fake trackers

A harness boot hands the App one tracker origin (`IsolationConfig.TrackerOrigin`)
before Start: `harnessrpc.TrackerFake.Origin`, which maps a Jira site to its
fake server and Tempo and Linear to theirs, and refuses every tracker until
`HarnessTrackerSeed` starts the servers. `HarnessReset` stops them, so the
next seed starts its own. The engine is
`internal/harness/trackerfake`; the boot closes it after the App shuts down.
A spec writes a connection's token into the key file the connection names,
as a person would. Specs use `e2e/tests/tracker-helpers.ts`; a request the
fake does not answer is added to the fake first:
[trackerfake/AGENTS.md](../../internal/harness/trackerfake/AGENTS.md).

## Record / replay bundles

The flicker-reproduction workflow:

1. `HarnessRecordStart(name, threadId)` waits for the event-log
   drain, snapshots the DB (`VACUUM INTO`), and marks the byte offset
   in `<dataDir>/replay/<threadId>.jsonl`.
2. Drive the bug (live mock turn, UI interaction, ...).
3. `HarnessRecordStop()` drains again and copies the event slice.
   Bundle: `<dataDir>/bundles/<name>/{db.snapshot, events.jsonl, meta.json}`.
4. `HarnessReplayBundle(name, {speed: 1})` stops sessions, restores
   the snapshot, and re-emits the recorded events with original
   timing. Pause/step through the exact frames while watching the real
   UI (attach a trace or query semantic geometry per `HarnessReplayStep`, ...).

The snapshot is taken at record *start*, so replay begins from the
same DB state the events originally streamed over, and lazy payload
loads resolve like the original session.

**Scope: a bundle replays the wire + DB, not the filesystem.**
Workspace files and attachment bytes are not captured; rows in the
snapshot that reference them (project paths, attachment records) point
at whatever is on disk at replay time. Replay in the same harness
session before those files change. Note that `HarnessReset` removes
generated workspaces even though the bundle artifact itself survives.
Heavy timeline payloads (diffs, command output, thinking) live in
SQLite, so the core flicker-repro workflow is unaffected.

## Frontend bridge and perf

Screenshots are a bad instrument for an agent: they cost tokens, they
cannot be diffed, and they answer "what does this look like" when the
question is "what is on screen". The bridge answers the second question
in text.

`/bootstrap.json` carries `harness: true` in `--harness` / `--soak`
boots (`internal/transport/server.go`, set where `internal/boot/boot.go` registers the
`Harness` receiver: one flag, two surfaces, no way to have one without
the other). The SPA reads it in `lib/transport/harnessMode.ts` and
`lib/stores/harnessBridge.ts` arms on it, LAZILY and in two steps: the flag
arms only the cheap event subscription, the first `harness:ui-query`
triggers the dynamic import, and the document-wide mutation observer is
installed only by a query that reports settledness (`viewport`). It is
then DISARMED again as soon as nothing needs it: a few seconds' linger
past the last such query so a settle poll keeps one continuous history,
and immediately at BOTH ends of a perf run (`HarnessPerfStart` clears
whatever the bench's own thread-open polling left armed;
`HarnessPerfStop` does not wait out the linger); the next `viewport`
re-arms it transparently, mid-run included. A soak that is never queried therefore streams for hours
with no observer allocating a MutationRecord per delta, and a perf run or
a bench workload measures a renderer carrying no observer either unless
the caller explicitly asked the page whether it had settled. The rig
must not perturb the renderer it exists to watch, least of all while it
is taking the numbers. The consequence is honest, not free: a freshly
armed clock has no history, so that query's `settled` reads false until
the observer has a settle window of it. A page that cannot act on the host never
arms at all (`hasScope('host')`; `harness:ui-query` is loopback-only, so
it could never receive a query). An ordinary boot
reads a boolean and stops; the bridge modules are their own rolldown
chunk that a normal page never fetches (`architecture.test.ts` bans any
static import of `lib/harness/` outside the store's one dynamic door).
That also means a production binary can serve a harness with no frontend
rebuild.

The protocol is request/reply over the same WebSocket:

1. `HarnessUIQuery(spec)` assigns an id, emits `harness:ui-query
   {id, spec}` and parks on a waiter keyed by that id.
2. The page answers with `HarnessUIQueryReply(id, result)`. A `result` of
   `{"error": "..."}` surfaces as the RPC's error, so a refusal reads as
   a failed call rather than a successful empty one.
3. First reply wins. Several attached frontends, a late reply after the
   10s timeout, and a duplicate are all the same case: the id has no
   waiter, and the reply is dropped silently.

`harness:ui-query` is `RetentionEphemeral` on purpose. It is a
DIRECTIVE, not a state frame: replaying a ring's worth of them to a
reconnecting client would re-run queries whose waiters are long gone.
`harness:perf` is the opposite and keeps the full ring, because a sample
is a point in a series and a watcher that reconnects mid-run wants what
it missed.

Query kinds, versioned `v: 1`:

| kind | Answers |
|---|---|
| `viewport` | The semantic snapshot: per pane, the mounted timeline rows with `{itemId, kind, role, status, streaming, badge, rect, textHead}`, scroll position, open overlays by accessible name, the active thread id, `settled` (no DOM mutation for 300ms), and `pageVisibility` / `pageFocused` (the document's `visibilityState` and `hasFocus()`; a hidden page gets no animation frames and throttled timers, so timings read from it measure the throttle). |
| `element` | `{count, first:{rect, visible, clipped, text, aria}}` for a CSS selector, plus bounded `matches` when `limit` is supplied (1..64). A malformed selector or out-of-range limit errors; a selector that matches nothing answers `count: 0`. |
| `globals` | Whitelisted read of a diagnostic global. A name outside the whitelist errors; a whitelisted name this build did not install answers `{unavailable: true}`. `__paneGeometry` and `uiTrace.recent` are genuinely absent in a harness build, because `make harness` builds with `UI_TRACE` unset. `__aoMemoryReport` and `__aoRevealDrain` are installed in EVERY build (main.ts) precisely because the things that read them (a memory probe, a measurement window's end) run against a harness binary. |
| `perf` | Meter control. Driven by `HarnessPerf*`, not by a test directly. |
| `open` | Mount a thread in a pane, `newPane` for a new one beside the others. It exists for one door: the plain open already has an out-of-page spelling (`notification:activated`, the channel an OS-notification click rides) and deliberately keeps using it, but `openThreadInNewPane` is reached in-page only (ctrl-click on a sidebar row, the thread context menu, a builtin command), so a shell driver has no other way to reach it. It calls that same function; it does not mint a pane of its own. Answers `{opened, threadId, paneId, newPane}`, or an error naming THIS PAGE's thread registry when the id is not in it (a thread the backend has but the page has not listed is a real state and reads very differently from a typo). |
| `reload` | Navigate the page. `HarnessReset`'s contract ends with "reload the page after" (the SPA is holding rows that no longer exist), and nothing outside a browser could do that. The answer is sent BEFORE the reload (a short deferred timeout, capped at 5s), because the socket the reply rides is about to drop; a caller treats a failed reload query as inconclusive and re-probes the bridge. |
| `review-diff-memory` | What the review diff text budget holds: `{heldBytes, pinnedBytes, evictableChunks}`. `budgetBytes` sets the budget for this page (null restores 48 MiB, or 32 MiB compact) and enforces it at once, so a spec crosses it with a diff of a few megabytes. |
| `scroll` | Steps `scrollTop` by `deltaY` once per animation frame for `frames` (1..120) on the first element matching `selector`. Answers `{scrolled, selector, frames, startTop, endTop, scrollHeight, clientHeight}`. Stalls on a hidden or covered page where `requestAnimationFrame` is paused. |
| `zoom` | Applies the production `fontSize` preference (`stores/settings.svelte` + `stores/zoom.ts`) within `MIN_FONT_SIZE..MAX_FONT_SIZE`. Answers `{fontSize, rootFontSize}`. |

The snapshot reads the DOM through attributes the components declare,
never through class names: `[data-pane-id]`, `[data-ui-surface="chat"]`,
`[data-testid="message-timeline-scroll"]`, `[data-row-index]`,
`[data-item-id|-kind|-role|-status]`, `[data-testid="indicator"]`,
`[role="dialog"]`, `[data-popover]`. Only the three `data-item-*`
attributes were added for it. Extend that list rather than
pattern-matching a class, and put the attribute on the element that owns
the concept.

"Visible rows" means the rows the virtualizer has MOUNTED, each flagged
`inViewport`. For a virtualized list that is the honest reading: the
mounted window is what the DOM contains, the intersecting subset is what
a human sees, and most timeline bugs live in the difference.

**Perf runs are backend-clocked.** `HarnessPerfStart` arms the in-page
meters (`frames`, `busy`, `longtask`, `loaf`, `layout-shift`, `event`,
`memory`, `dom`, and `glide`, which counts scroll spring ticks, missed
frames, late callbacks, uneven pixel writes and step jumps during the run)
through one ui-query, then samples on its own ticker (default
1000ms, floor 250ms): each tick reads Go heap/goroutines through
`runtime/metrics`, reads the backend's own RSS and its owned WebKit helpers
through `internal/procrss` (`/proc` on Linux; process table + responsible
process ownership + libproc on macOS), pulls one frontend sample
with a `perf/collect` query, and emits both halves as one `harness:perf`
frame. Two reasons for one clock rather than a page-side push: a reader
correlating a frame stall against the Go heap gets one timeline instead
of two drifting ones, and a page that cannot answer becomes a labelled
`frontendError` on a frame that still arrives, rather than silence
indistinguishable from a healthy idle run.

The frontend SUMMARY is computed page-side, because percentiles need the
whole distribution: frame times fold into a fixed 1ms-bucket histogram
(constant memory over an hours-long soak) plus the exact max.
`HarnessPerfStop` collects that summary and returns it beside the backend
series as one report.

**The frame gap cannot answer a budget question; busy time can.** Under a
vsync-locked compositor the gap between rAF callbacks has one value (a
3ms tick and a 9ms tick both read ~16.7ms), so a gap histogram can never
say whether the work FITS a 6ms frame budget at 165Hz, and LoAF starts
reporting at 50ms, far too late to see it. The `busy` meter measures the
other quantity, per tick: `performance.now()` at rAF-callback entry, a
task posted through ONE MessageChannel reused for the whole run, and
`performance.now()` again in its handler. What lands in between is that
tick's remaining callbacks plus style, layout and paint: "time until the
main thread could service a cheap task", which is what a budget is
written against. One measurement is in flight at a time: a probe the next
tick overtook is DROPPED and counted (`busy.dropped`), never charged to
whichever tick it lands in. Both meters ride the one rAF loop and either
arms it alone, so `--meter busy` pays for no frame histogram and
`--meter frames` posts no probe.

`busy` reports p50/p95/max/mean over a quarter-millisecond histogram
(finer than the frame one because resolving work below a frame is the
point), plus, per budget in `budgetsMs` (`HarnessPerfSpec.budgetsMs`,
`ao-harness perf start --budgets` / `bench --budgets`, default `6,8,16`),
the share of measured ticks that fit it. Those fit counters are exact,
incremented at record time rather than derived from the buckets, because
they are the figure a `--baseline` gates on. A run that measured no tick
answers `ticks: 0` and 0%, never 100%: "every tick fit" is a claim a
meter that never armed has not earned, and every consumer down the chain
(the bench aggregate, the `perf stop` rendering, the watch columns)
reads `ticks` to tell an unmeasured run from a flawless one.

`busy.worst` is the histogram's complement: the run's eight most expensive
ticks, descending, each with `atMs` (the tick's rAF-callback entry on the
page clock) beside the summary's one `timeOriginMs`, which is what turns
those into wall-clock instants a trace or a log can be opened at. A
percentile says what the distribution was; this says where to look. It is
maintained as a bounded insertion into two preallocated number arrays with
an early exit, because it rides the hot meter and an instrument that
allocates per tick is measuring itself. Like `--trace`'s call-site ranking
it is EVIDENCE and is deliberately absent from the bench aggregate.

**`HarnessReset` stops any active perf run.** It
holds a sampler goroutine AND a set of armed in-page meters, and the
caller reloads the page after a reset, so nothing else would ever disarm
them. That stop query is bounded at 2s rather than the caller-facing 10s:
on the reset path the page is usually already gone, and a bench repeat
would otherwise pay ten seconds per repeat waiting for a reply that is
never coming.

**Every perf spec carries its run id**, `start` included. Two pages can
be attached at once, and a page that never armed THIS run would otherwise
win the first-reply race with an error; stamped with the id, it declines
instead and the armed page answers. A bridge that ignores the field
behaves exactly as it did before.

**A run has a duration ceiling** (`maxDurationMs`, default 30 minutes;
zero means the default, negative means none). Past it the sampler
self-finishes, logs loudly, and PARKS its report: `HarnessPerfStatus`
reports `endedRunId` and the next `HarnessPerfStop` hands the report over
once. An abandoned `perf start` therefore costs a bounded run and a
collectable report rather than a goroutine sampling until the instance
dies. The page carries its own belt to that suspender: meters self-disarm
after five minutes without a collect (the backend collects at least once
a second while a run lives, so a silent backend means the run is gone),
and a late collect/stop answers with a clear self-disarmed error. The
worst frame in a sample (`maxFrameMs`) is per-window (reset at each
collect, as are `maxBusyMs`, `meanBusyMs`, `busyTicks` and
`busyDropped`), while the report's `frames.maxMs` and `busy.*` stay
run-wide; and an
unknown meter name refuses the whole arm, naming the valid set, instead
of silently arming nothing. A bad BUDGET does not refuse, because unlike
a meter name it cannot narrow the run to nothing: the page sorts,
deduplicates and drops non-positive entries, and an empty list falls back
to the default set. (`ao-harness` is stricter at its own edge and refuses
a `--budgets` entry it cannot parse, since a silently shortened budget
list is a gate quietly not being enforced.)

`internal/procrss` matches webview processes by name PREFIX because Linux
truncates `/proc/<pid>/status`'s `Name:` at 15 characters. On macOS it joins
ordinary descendants with their macOS responsible-process sets before reading
libproc RSS and `phys_footprint`; that join is what finds WebKit/Chrome
helpers whose PPID is launchd. `phys_footprint` is what macOS charges the
process: memory marked reusable (`MADV_FREE_REUSABLE`, WebKit purgeable
memory) leaves it at once but stays in RSS until the OS reclaims it, so on
macOS the `footprintBytes` and `webviewFootprintBytes` series, not RSS, show
such a release. Other platforms carry no footprint series. Unsupported
platforms return `ErrUnsupported` and the RSS series is simply absent.

Each sample also carries the Go heap goal, the store's per-pool connection
and statement-cache counts (`Store.PoolStats`) and the highlight cache's
retained bytes. All are reads of counters their owners keep anyway.
SQLite's own `sqlite3_memory_used` is not among them: modernc.org/sqlite is
built with `SQLITE_DEFAULT_MEMSTATUS=0`, so it reads zero.

**The renderer series takes a sample only when a child actually
matched.** `webviewRssBytes.count == 0` means "not measurable from this
process", which is the NORMAL answer on the Windows/WSL topology, where
WebView2 is the launcher's child and never appears in the backend's
subtree, and `HarnessPerfStatus.webviewRssMeasurable` says so directly.
Recording a zero on an unmatched tick would report a renderer that used
no memory, which is a different and false claim. `SampleAll` is the
sibling that takes every owned process whatever it is named, which is what a
whole-tree figure needs: an empty prefix list cannot express that, since
prefix matching skips a process it does not recognise by design.

## Driving an instance from a shell (`bin/ao-harness`)

`cmd/ao-harness` is the same surface for a human or an agent at a
terminal: `up` / `down` / `list` / `info` / `open` / `attach`, `seed`, `reset`,
`rpc <Method> [json]`,
`threads` / `items` / `send`, `scenario`, `mock`, `events tail|await|count`,
`record` / `bundles` / `replay`, `logs`, a read-only `db`, the
bridge-backed `ui` / `perf` / `monitor` / `bench` / `health`, managed `run`,
offline `compare` / `postmortem`, and the two
CDP-backed instruments `profile` and `bench --trace`. `make
harness-build` builds it alongside `bin/agent-overflow`, and it finds the
backend binary as its own sibling, so a fresh checkout needs no
configuration.

It resolves which instance to talk to from the registry above: an
explicit `--instance <id|idPrefix|dataRoot>`, else the single live row, else this
worktree's default data root. Two live instances is an error listing the
candidates rather than a guess.

The generated CLI reference is [docs/references/ao-harness.md](../references/ao-harness.md). It lists the descriptor tree and points to `rpc --list` for the instance-specific method catalog. The reusable half is `internal/harnessclient`: bootstrap discovery
(instance file or a spawned backend's stdout line), the WS client with
the same consume-on-match `WaitForEvent` semantics as
`e2e/src/harness.ts`, detached launch, and file tailing. A Go test that
needs a real instance imports that rather than re-implementing the
frames. Details, the registry prune rule, and the one refusal an operator
may override (`down --force`, for a row whose data root no longer claims
any instance):
[cmd/ao-harness/AGENTS.md](../../cmd/ao-harness/AGENTS.md).

The bridge-backed commands need a page open on the instance, and
`attach` is the unattended way to get one: it hosts the instance URL in a
headless Chromium, waits for that page to register and answer the bridge,
then either holds it open until SIGINT/SIGTERM or, with `--detach`,
prints the pid and returns (stop it by killing that pid). A wait that
runs out of its wall-clock `--timeout` fails and kills the browser group
rather than reporting a page that is not there. The browser is resolved
in two links, and the chosen one is printed: `--browser` or
`$AO_HARNESS_BROWSER`, then a Chromium-family binary on `PATH`. There is
no third link: the built-in browser hosts its own engine and downloads
nothing, so there is no managed Chrome cache to borrow. `--devtools-port`
additionally exposes CDP, which is what `profile` and `bench --trace`
need. A headless-shell page hosts the bridge faithfully but is not the
production rendering engine on any platform, so treat its perf numbers as
comparable to other headless runs, not to a WebView2 or WebKitGTK window.

The monitor CLI is typed at its edge. `monitor start`, `heartbeat`, `overlap`, `status`,
`collect`, `stop`, `cleanup`, and `last` send only the finite monitor query
union. Each operation resolves and verifies one exact attached page through
`HarnessInfo`, refuses ambiguous or late page IDs, and bounds returned JSON by
the same `--full` / `--file` output controls as other frontend queries. `status`
is a live collection that leaves the run active. `cleanup` is an explicit
single-run stop used during teardown; page unload also stops all active runs in
the bridge and retains their results.

Use `run --plan` for a fresh disposable workload. The command requires an
absent or empty root, applies the host memory ceiling, and preserves failed
roots for inspection. In addition to the governor reservation and watchdog,
the shared launcher installs a hard per-run boundary before exec: Linux uses a
private cgroup v2 (`memory.max`, swap disabled, OOM group kill). macOS has no
usable memory rlimit, so its native application-responsibility ceiling and
host-floor watchdog are the enforceable boundary. On Windows,
`ao-harness up --window` and
the WSL launcher put the native launcher/WebView2 tree in a memory-limited
Job Object. The WSL backend gets an inherited `RLIMIT_DATA` and an exact
`/proc` identity watchdog, since a Windows Job cannot cross into the WSL
kernel. A missing Linux delegation falls back to inherited `RLIMIT_DATA` with
a 100ms detached watchdog and visible evidence. The ordinary `bench` command
deliberately operates on a selected borrowed
instance and resets it. `up --soak` starts only the soak backend mode; the
Windows launcher is started by `make soak`.

Windowed make targets do not launch the backend binary directly. They call
`ao-harness up --window` and remain in the foreground until the instance
closes, with a teardown trap for Ctrl-C. The macOS bundle helper creates the
per-run WKWebView bundle, arranges an in-place responsibility-disclaimed exec,
and then delegates to that same supervisor path. On exit it removes the
generated bundle and its exact bundle-id-scoped user-Library WebKit state.
On Windows, the launcher Job Object bounds its WebView2 tree, while the WSL
backend receives an inherited Linux address-space limit and an exact-identity
watchdog. One Job Object cannot account for both Windows and WSL namespaces.
The launcher writes `logs/harness-containment.json` in the WSL data root only
after both boundaries and the watchdog are armed.

### The state-clone repro rig

Every fixture above is synthetic, which is the point and also the
limit. Threads seeded from a spec have the sizes and shapes whoever wrote
the spec imagined, so a stall that only appears at the developer's own
scale, or with the exact item mix one real turn produced, has nowhere to
happen. Two verbs close that gap from opposite ends: `clone` brings the
DATA over, `scenario from-thread` brings one thread's BEHAVIOUR back onto
the mock wire.

`ao-harness clone --from <real dataDir>` builds a harness data root from
a copy of a real app data dir and stops. It prints the `up` line rather
than booting. The source app may be RUNNING, so the database is never
file-copied: the source is opened read-only and snapshotted with
`VACUUM INTO`, which yields one consistent file with the WAL folded in.
Nothing is ever opened writable on the source side. The TARGET copy is
then scrubbed of everything resume- or identity-shaped: each thread's
`session_ref` / `pending_fork_session_ref` / `pending_fork_resume_at`,
`thread_import_state`'s source ids (rows kept, identity emptied),
`store_meta`'s `backend_id` and `replica_generation` (reminted to fresh
UUIDs so a keyless clone never collides with the source computer's
`own_devices` identity), and
`ui_state` wholesale, that last one being the stale client-scoped restore
state `HarnessReset` already had to fix once (and, since the settings
residency split, the copied instance's user and device settings tiers —
which is the right answer for a snapshot handed to another machine). Only `attachments/` comes
across besides the database; settings, provider accounts, replay bundles,
traces, logs and the instance file are all left behind. The target must
pass `up`'s own refusals plus three more: no live instance holds it, it
is not the source or a parent of it, and an existing database needs
`--force`.

The copy's workspaces are relocated too. Every `projects.path` becomes an
empty fixture repo at `<dataRoot>/workspaces/<slug>`, and every thread
worktree becomes a linked worktree of that repo under
`<dataDir>/worktrees/<slug>/<name>`, the same layout the running app
uses; `threads.workspace_path`, `threads.worktree_path` and the workflow
worktree columns are rewritten to match. A cloned thread therefore never
names a real checkout, which matters because the mock is spawned with the
thread's workspace as its cwd and scenario `writeFile` steps mutate it.

That the result is SAFE to boot is structural rather than a promise from
the scrub: credentials live under the provider home, which an isolated
boot redirects to `<dataRoot>/home`; provider binary paths are
re-pointed at the mock on every harness boot regardless of what any
settings file says; and the isolated app refuses any project path or
session working directory outside its data root
(`IsolationConfig.WorkspaceRoot`), so a store that still named a real
repository could not spawn there. What the clone DOES carry, verbatim, is
real conversation content.

**The privacy rule, then, is one sentence: a clone lives in its target
root and is never committed anywhere.** Not to this repo, not to a
gist, not into a bug report. The verb prints that line itself every
time it runs.

`ao-harness scenario from-thread --thread <sel> [--turns N]` is the other
half. It reads the booted instance's own store read-only and rebuilds the
thread's last N turns as a mock scenario document: streamed text and
thinking cut into deltas at the recorded `payload_chunks` boundaries (so
the replay has the original stream's shape, not a re-chunking of the
final text), tool calls and completions in recorded order with their
pairing intact, app-internal kinds skipped and counted. It replays
ASSISTANT work only (a real `send` is what opens each Turn), so it
finishes by printing the drive recipe. The Codex leg covers what the
scenario library demonstrates (agent-message streaming and the turn
envelope) and REFUSES reasoning and tool items, naming the wire facts the
store does not record; a guessed dialect would be worse than a refusal.

End to end:

```
ao-harness clone --from ~/.config/agent-overflow
ao-harness up --data-dir <root the clone printed> --window
ao-harness scenario from-thread --thread last --turns 3 --set
ao-harness send --thread <id> --wait '<the recorded prompt>'
```

Now the perf verbs above (`perf`, `bench --trace`, `profile`) run
against the real thread list, the real thread sizes, and a turn that
actually happened.

### Bench workloads

`ao-harness bench <workload>` is a soak that ENDS: it seeds its own
fixture, arms the perf meters, drives a scripted load, and writes
`<dataDir>/bench/<workload>-<timestamp>.json`. Seven workloads:
`burst-stream` (chunked text-delta flood), `mixed-turn` (thinking, Read/Bash
output, an actual inline diff and rich text at varied cadences, with natural
completion), `giant-turn` (225 items in one
turn), `subagent-fanout` (three bounded async subagents),
`multi-pane-stream` (three panes each flooding at once),
`active-multi-pane` (six panes mounted, four streaming paced rich Markdown),
and `many-threads` (30 seeded threads, then a switch storm). The finite
provider workloads wait on `provider:turn_completed` for their thread. The
active workload instead runs until its requested duration and then interrupts
its four turns cleanly. The mock's own
`scenario_done` fires when the mock stopped WRITING, upstream of parse,
triage, persist and render, so it would time a shorter pipeline than the
one under test.

#### Choosing a performance measurement

Use `mixed-turn` for thinking/tool/diff/text transitions and pauses,
`giant-turn` for item churn, `subagent-fanout` for nested cards, and
`active-multi-pane` for sustained concurrent rendering. A Markdown-only
workload does not establish the other surfaces' performance. Confirm visible
progress and successful reveal drain before interpreting timing.

Keep clean frame, clean memory, trace, and allocation captures separate.
`--leg clean-memory` disables frontend meters; pair it with the native process
sampler described in [perfprobe](../../scripts/perfprobe/README.md). Report
process private bytes separately from JS heap and allocation throughput.
Exclude incomplete process censuses. A trace hitting the safety ceiling is
an invalid clean-memory measurement, not evidence that normal streaming uses
that much memory; shorten the capture or reduce instrumentation.

For sustained workloads, distinguish the source-active interval from final
interrupt/drain work. Preserve the full completion check while reporting which
interval contains the expensive frames. Frame budgets are 33.33/16.67 ms at
30/60 Hz and 6.06/4.55/4.17 ms at 165/220/240 Hz. Main-thread work fitting a
budget does not prove on-time presentation: inspect actual frame intervals,
native scheduling and rendering too. Simulated refresh clocks establish
controller behavior, not physical display performance.

#### The window ends at drain-empty, not at turn completion

Turn completion is where the WIRE stops. What a reader watches is the
reveal queue handing the text over afterwards, and under the mock
providers that outlives the turn by an order of magnitude: a burst-stream
turn closes in about a second and keeps revealing for ten or more. Every
measurement window here (every bench workload and `profile`) therefore
continues past `provider:turn_completed` until the reveal queue is empty,
then takes its settle beat, then stops the meters.

**Baselines from a build whose window ended at turn completion read
shorter.** `duration.ms` in particular covers the drain, so such a report
compared against a current one shows a large "regression" on that metric
that is purely the window moving. Re-take the baseline; do not tune to it.

The drain signal is deliberately NOT the bridge's settledness machinery.
`perf start` / `perf stop` force-disarm the document-wide MutationObserver
precisely so a run measures a renderer with no observer on it, and
re-arming one to detect quiet would perturb the experiment it is timing.
It is cheap store state instead: `window.__aoRevealDrain()`
(`frontend/src/lib/stores/revealDrainProbe.ts`, whitelisted in the bridge's
globals table) folds the pane registry into `{panes, draining, smoothers,
boundaries}`: one SvelteMap size and one nullable field per pane, no DOM
walk. The CLI polls it at 250ms and needs two consecutive empty readings,
because a drain empties BETWEEN rows and a single reading taken in that
gap would close the window mid-stream.

It is a READ, and that is a rule rather than an implementation detail: the
reveal queue's behaviour is unchanged by the presence of a reader.
Nothing in the measurement path may skip, rush or pop the drain.

Three degradations, none of which fails a run: a page that does not
install the probe (an older build) answers `unavailable`, a bridge whose
whitelist has never heard of it answers with a query error, and a drain
still going after 60s ends the window anyway. All three print one operator
note and the window ends at turn completion instead.

#### multi-pane-stream

Three seeded threads, one pane each, all three streaming the burst-stream
flood at once. A single streaming pane is not the shape a heavy session
takes: three panes revealing simultaneously share one main thread, one
style and layout pass and one frame budget, and the per-pane work that
looks free in isolation is what saturates a tick here.

The first pane opens the way every other workload's does. The other two go
through the bridge's `open` query kind with `newPane`, which calls the
app's own `openThreadInNewPane`, the function a ctrl-click on a sidebar
row reaches. That door has no event channel (it is an in-page gesture
only), which is why it is the one page move a bench makes through the
bridge rather than over the wire; minting a pane harness-side would put a
pane nobody ships on the screen. The pane opens happen in the workload's
PREPARE step, before the meters and the trace are armed: mounting three
timelines is setup, not the thing being measured.

#### active-multi-pane

Six panes stay mounted while four seeded threads stream
`bench-active-stream` concurrently. The wire cadence stays near the smoother's
reader-facing reveal rate instead of the 1ms flood cadence. Each turn starts
with ordinary rich Markdown and a tool pair, then repeats headings, emphasis,
inline code, a link, Unicode, a table, a fenced code block, and a quote until
the runner interrupts it. This is the normal six-open/four-active workload.

The default duration is 30 seconds. `--duration` can lengthen it and refuses
values below 30 seconds. The runner samples each active assistant's rendered
text length and timeline scroll height every 30 seconds at most. Every text
sample must grow, and the final timeline must be taller than the first. A
provider timer over a static or glitched DOM therefore fails instead of
passing as a sustained load. The report stores those readings under
`runs[].visibleProgress`.

All four completion waits are parked before the sends. A completion before the
deadline fails the run. At the deadline the runner calls the production
`InterruptTurn` RPC for all four concurrently, waits for all four completion
events, drains the reveal queue, and settles. Every error path also interrupts
every turn whose send was attempted.

It uses the same production pane-open path and the same pre-measurement
mount boundary as `multi-pane-stream`. The separate workload preserves the
old three-pane flood baseline while covering the four-pane target.

`many-threads` has no scenario. It drives each switch by emitting
`notification:activated`, which the SPA routes through
`parseNotificationTarget` and `applyNotificationActivated` into
`openThreadInPane`, the same function a sidebar click reaches. That
keeps the workload honest (30 real timeline unmounts and 30 real
bounded-window loads out of SQLite for one tiny RPC each) while being
explicit about what it does NOT cover: the sidebar row's own hit-testing
and hover.

A report doubles as a baseline. `--baseline` takes either a previous
report (its `aggregate` p50 becomes the reference under a default 25%
budget) or a hand-written `metrics` budget, and drift exits 3. There is
no default baseline, so a bench never becomes a gate by accident.

`bench --trace --cdp <endpoint>` adds a Chromium timeline trace around
each repeat and reports the JS call sites that FORCED layout or style
recalculation: `UpdateLayoutTree` / `Layout` events carrying
`args.beginData.stackTrace`, grouped by their top frame. The stack is the
signal rather than a heuristic over it: the engine's own end-of-frame
pass has no JS stack to carry, so only a script-triggered invalidation
gets one, and stackless events are counted separately as engine-scheduled.
The recording starts after the reload and thread open (so it covers the
workload, not the mount) and ends after the meters stop (so draining the
trace is not itself main-thread work on the page being measured). The
merged top 15 land in the report's `trace`, outside `aggregate`, because
a call-site ranking is evidence, not a metric to gate on. Needs a devtools
endpoint; see the section below.

### CPU profiling one turn

`ao-harness profile --thread <sel> --scenario <name>` records a V8
sampling profile (100µs) of ONE scripted turn and writes
`<dataDir>/profiles/profile-<timestamp>.cpuprofile`. It attaches the
debugger, settles, opens the thread through the same `notification:activated`
path `ui open` uses, settles again, arms the profiler, installs the
scenario, sends, waits for the `provider:turn_completed` of the turn its
message's row was placed in, and stops. It never reloads the page: a reload would
profile the mount instead of the turn. `send --wait` waits the same way,
through `harnessclient.Client.SendAndAwaitTurn`: the send is admitted only
at rest (`HarnessSend` with `atRestOnly`), because a message sent to a
working thread queues behind that work and nothing the backend publishes
names the turn a queued message runs in. A working thread fails the
profile with the scenario installed and the profiler stopped.

The rollup it prints splits sampled time three ways. FLUSH is Svelte
running queued effects (`flush_queued_root_effects`, `flush_queued_effects`,
`process_effects`, `update_effect`, `update_derived`, `execute_derived`,
`update_reaction` anywhere in a sample's ancestry). MARKING is the write
side (`internal_set` / `mark_reactions`), which fires from any state write
INCLUDING from inside an effect, so it is checked first and wins wherever
it appears, because charging a dirty-walk inside a flush to "flush
execution" is the exact misattribution the split exists to prevent.
Everything else is `other`.

### The two CDP verbs need a Chromium page

`profile` and `bench --trace` are the only harness commands that bypass
the frontend bridge, because a CPU profile and a timeline trace are
Chromium instruments no bridge can synthesize. They speak the Chrome
DevTools Protocol through `internal/cdpclient` against an endpoint named
by `--cdp` (port, `host:port`, `http://host:port`, or a `ws://` page url)
or by `$AO_CDP_URL` / `$AO_CDP_PORT`.

**WebKitGTK serves no DevTools protocol.** A Linux `make harness-window`
instance answers every other command in this CLI and can serve neither of
these two; the refusal says so rather than timing out. What DOES serve one:
the Windows WebView2 shells, on the loopback ports `appidentity.DevToolsPort`
assigns per mode (dev 9223, soak 9224, harness 9225, perf 9226), an external Chrome or Edge started with
`--remote-debugging-port`, and a Playwright-driven headless Chromium.
An absent endpoint exits 2; an unreachable one exits 1. Page selection
prefers the target on the instance's own origin, falls back to the only
page, and refuses ambiguity with a candidate list. Profiling whichever
tab a listing happened to put first yields plausible numbers about the
wrong document.

For a launcher-hosted WSL backend, run a Windows build of `ao-harness` and
name the data root through `\\wsl.localhost\\<distro>\\...`; Windows can then
reach both the backend and WebView2 loopback ports. Attach accepts the
authenticated WebSocket even though the Linux PID does not exist in Windows'
process namespace. Destructive lifecycle commands retain PID validation and
must run in the backend's namespace.

The busy meter is gateable the same way, through metric names the
aggregate carries alongside the frame ones: `busy.p50Ms`, `busy.p95Ms`
and `busy.maxMs` (lower is better), plus one `busy.fitPct.<budget>ms` per
budget the run carried: `busy.fitPct.6ms`, `busy.fitPct.8ms`,
`busy.fitPct.16ms` by default, HIGHER is better, so a floor is written
`{"busy.fitPct.6ms": {"min": 90}}`. The fit vocabulary is derived from
the reports rather than fixed here, because `--budgets` is a run-time
flag; repeats that disagree contribute the union, each budget folded over
only the repeats that measured it.

### Health rollup

`ao-harness health` is the generalized `make soak-check`: process
liveness and uptime, new `frontend-errors.jsonl` lines (an uncaught
error is red; an app diagnostic or a ResizeObserver notice is warn),
ui-trace oracle triggers (`timeline.margin.diverge`, `timeline.reasoning.tailJump`, not
the continuous `timeline.row.resize` tracker), new backend stderr, the
process tree's RSS via `procrss.SampleAll`, database size, mock liveness,
replay state, any armed perf run, and embedded-asset freshness (a
`stale` or `dev-server` verdict from `HarnessInfo.assetsFreshness` is
warn: the instance works, but every measurement describes a bundle
nobody ships). One line per concern with an
ok/warn/red marker; red exits 3, warn exits 0.

Every file concern is since-last-check through
`<dataDir>/health-cursor.json`, which stores each file's size beside its
offset so a rotation (uitrace's size cap, `up`'s stderr truncation) is
detected rather than silently skipping or over-reading. `--watch` appends
timestamped lines with no clear-screen, so an hours-long watch is
greppable evidence.

## Recipes

**Review pane against a pull or merge request, zero network.** The PR
scope reads a checkout whose branch has an open PR and fetches the PR
head from `origin`. `publishPullRequest` (`e2e/tests/forge-helpers.ts`)
publishes a seeded workspace's branch as a GitHub PR or GitLab MR: the
origin is `git://github.com/<project>.git` or `git://gitlab.com/...`, so
forge detection sees the forge's own host, and the workspace's
`core.gitProxy` answers every connection from a bare repository under the
harness data root, so git opens no socket. It seeds the fake forge and
writes the `origin/main` and `origin/feature` remote-tracking refs (git
status asks the forge only for a branch origin has) before adding the
origin, because git status caches a branch's PR lookup by workspace path
and branch for 30 seconds; give each case its own project
so it does not read an earlier case's lookup.
`e2e/tests/forge-image-menu.spec.ts` is the worked example. An
`insteadOf` rewrite cannot replace the proxy: `remote get-url` applies
rewrites, so forge detection would see the local path.

## e2e/ (Playwright)

`e2e/src/harness.ts` is the TS client: `launchHarness()` spawns the
binary (`$AO_HARNESS_BIN` or `<repo>/bin/agent-overflow`) on a fresh
temp data dir, parses the bootstrap line, and returns a `HarnessApp`
with `rpc(method, ...params)`, `waitForEvent(channel, predicate?)`
(scans history first, since a fast backend can't win the race, and
consumes its match, so two identical waits observe two distinct
occurrences), `reset()`, and `close()`. `e2e/tests/fixtures.ts` shares one backend per
Playwright worker and resets between tests. Every launch step (data dir,
process identity and proofs, bootstrap line, connect, watchdog) and the cleanup
of a failed launch run under their own bounds (`e2e/src/harness-launch-step.ts`),
so a stall fails as `harness launch: <step> did not finish in <n> s` with the
pid's state and stderr tail; the worker fixture's timeout sits above
`launchBudgetMs()` so that error is the one reported. The returned client also exposes
`stop()` (graceful, preserving the data root), `crash()` (SIGKILL, also
preserving it), and `close()` (stop plus owned-root cleanup, skipped after
`keepDataRoot()`). Cleanup removes the owned root and its `<root>.artifacts`,
where `ao-harness` writes a managed run's outputs. An owned root that is
stopped or crashed but never closed is removed when the process exits. `writeDiagnostics(dir)` copies the
backend's console, launch record and own logs for a failing test
([Running and evidence](../../e2e/AGENTS.md#running-and-evidence)). Restart specs can
therefore launch a second backend over the first one's durable state and prove
cold provider recovery instead of simulating it inside one process.
`e2e/tests/harness.spec.ts`
covers boot, seeded rendering, a full live mock turn, frame-by-frame
`step-gated` advancement, and reset. `e2e/tests/workflows.spec.ts` covers a
two-phase chain, human gate approval, same-session question answering,
watchdog stall, and cancellation; the rest of the workflow surface is split by
concern across `workflows-rerun`, `workflows-tool`, `workflows-access`,
`workflows-fanout`, `workflows-call`, `workflows-wake`, `workflows-agent-tools`, and
`workflows-pane`, and `workflows-resume` (same-context, missing-context, and
cold-backend-restart behavior for both providers; see `e2e/AGENTS.md` for what
each one pins).
`e2e/tests/session-import.spec.ts` drives session import end to end against
hand-written provider homes written into the harness's redirected `HOME`
(`session-import-fixtures.ts`), the seeding pattern for anything that reads
`~/.claude` or `~/.codex`. Read
`harness.spec.ts` and `workflows.spec.ts` as references for new specs.
`e2e/tests/harness-bridge.spec.ts` covers the frontend bridge: the viewport
snapshot's row ids matching what the backend seeded, element and globals
queries, a perf run streaming frames and stopping with a two-sided report,
and reset disarming a run. The no-page timeout and its dropped late reply
are `internal/harnessrpc/ui_test.go`'s.

```
make e2e          # harness-build + playwright test
make harness      # interactive boot (Playwright MCP, manual browsers)
```

For interactive MCP sessions: run `make harness`, `page.goto` the
bootstrap `url`, and issue backend RPCs from any WS client with the
bootstrap `token` (a `node -e` one-liner importing
`e2e/src/harness.ts`'s frame shapes, or a tiny script). Evidence
accumulates under the paths `HarnessInfo` reports.

## Invariants

- Harness RPCs exist on the wire **only** under the isolated boots,
  `--harness` and `--soak`; keep new harness methods on the `Harness`
  receiver (name-prefixed `Harness*`) so they inherit the registration
  gate and `LocalOnly` marking.
- The harness never fabricates app state through side doors: projects and
  threads run through `CreateProject`/`CreateThread`, workflow runs through
  `WorkflowStartRun`, resets through `DeleteProjectWorkflowRecords` plus the
  production delete cascade, and live
  turns through real sessions + triage. Direct store writes are reserved for
  completed ordinary-thread history, the rows production would already have
  persisted after a finished turn. If the harness needs a new capability, it
  wraps the production path.
- Claude scenarios never emit `system/init`; assistant text/thinking
  requires a prior `message_start` with the same id (enforced by
  `internal/harness/scenario/library_test.go`).
- `make e2e` must pass alongside the standard gates when touching the
  harness, the transport, the mock provider, or provider parsing.
