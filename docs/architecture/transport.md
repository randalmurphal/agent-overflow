# Transport

`internal/transport` provides the HTTP and WebSocket protocol shared by the
embedded webview, `agent-overflow --connect`, remote browsers, and attached
backends. This document describes the protocol mechanisms. Package editing rules
live in [internal/transport/AGENTS.md](../../internal/transport/AGENTS.md).

## Listener lifecycle

### Stable ports

The webview origin includes the port, so changing an ephemeral port discards
origin-scoped browser storage and changes the page-cookie name. Port stability
is persistence, not access control.

`internal/boot/transport_port.go` owns the per-install pin in
`transport-port.json`; transport receives the selected port in `Config.Port`.
Resolution order is:

1. an explicit non-zero `--listen` port;
2. `network.listenPort` from host settings;
3. the saved transport pin;
4. an ephemeral port, which is adopted after a successful bind.

An explicit CLI port does not read or write the pin. A configured settings port
fails loudly if unavailable because published endpoints already name it. The
ordinary saved pin may use `Config.EphemeralPortFallback` for port-specific
bind failures and then adopt the replacement. Other bind errors remain fatal.
The isolated harness opts out of persisted network settings.

`Rebind` keeps the current port for a host-only change and does not move to an
ephemeral port. Closing a listening socket resets the connections queued on it
that the server has not accepted yet, so a move keeps every socket bound to an
address it still needs. The IPv4 wildcard is served by two sockets on one port:
`127.0.0.1`, which keeps receiving loopback connections, and `0.0.0.0` bound
beside it. Turning LAN access on binds only the wildcard; turning it off
retires only the wildcard, so the embedded webview's socket is never closed.
Linux admits the pair only when both sockets set `SO_REUSEPORT`
(`shareport_linux.go`). Once the wildcard has bound, Linux also admits
another same-uid process that sets the option, until the loopback socket
closes on restart or a port change; a wildcard that fails to bind leaves the
loopback socket exclusive. macOS admits the pair through the
`SO_REUSEADDR` Go sets on every listener. Any bind failure leaves the working
listeners intact. Before it
returns, a retired server also stops HTTP keep-alive, so no request reaches the
old address after the move. Upgraded WebSockets continue on their own
connections.

Every package-created listener passes through `bindListener`. Explicit IPv4
addresses use `tcp4`, including `0.0.0.0`, so WSL's Windows relay receives an
IPv4 listener. A literal loopback request that the kernel reports bound to
another address is closed and refused in every build (`ListenTCP`, used by the
server and clientmode), because WSL virtioproxy has been seen to widen a fixed
`127.0.0.1` bind to every interface. The Windows launcher may perform one explicit
`--reset-transport-port` retry when the WSL backend bound successfully but
cannot be reached from Windows.

### TLS on the same address

A configured listener accepts TLS and cleartext HTTP on one address.
`tlssniff.go` classifies the first byte within the HTTP header-read deadline
and hands TLS connections to `tls.Server`. Classification runs outside the
accept loop so an idle peer cannot block other accepts. Temporary accept errors
are passed through to `http.Server` without becoming a permanent listener
failure.

`CertificateSource` selects a certificate for each handshake. The canonical
domain receives the configured domain certificate. Other names, including
address-based and SNI-less clients, receive the self-signed certificate that
paired native clients pin. Both certificate slots may be swapped without a
rebind.

Auxiliary listeners are injected rather than created here. They do not gain the
same-port TLS wrapper and must preserve their explicitly limited route and peer
policy.

## Credentials and request admission

The launch credential identifies one backend process. It has three carriers:

| Carrier | Use |
|---|---|
| `ao_page_<port>` HttpOnly cookie | browser HTTP requests after bootstrap |
| `Authorization: Bearer` | native and same-host process clients |
| `?token=` | browser/Node WebSocket APIs that cannot set handshake headers |

`Credential.Authenticate` applies one constant-time check to all carriers.
Routes either call it directly or use the ticket exchange built on it.

### Page bootstrap

Same-machine browser URLs (such as `--headless`, harness, and launcher URLs)
carry a single-use page ticket, not the launch credential. The SPA presents
`?t=` to `/bootstrap.json`, which consumes the ticket and sets the HttpOnly,
SameSite=Strict page cookie. The SPA then removes the ticket from the visible
URL. Share, tailnet, and pairing URLs carry no page ticket: paired browsers
authenticate `/bootstrap.json` with their durable session credential, and
unpaired off-host browsers land on `pairing-required` and probe `/healthz` for
`passkeysAvailable`.

Native webviews load a bare URL marked `?host=webview`. Their owning process
mints a ticket after `WindowRuntimeReady` and injects it through
`uiwindow.DeliverPageTicket`. A reload receives a new ticket. `/pageurl`
provides fresh URLs or separate URL/ticket values to authenticated native
clients that need another navigation.

A window host mints a window ticket (`MintWindowTicket`: the desktop
window's injection and the `/pageurl?host=webview` answer). Its exchange
also sets the `ao_window_<port>` cookie, and a loopback page or socket
carrying it is the host window (`Bootstrap.HostWindow`,
`ConnState.HostWindow`): the one client that shows the native views the
host owns. A browser tab on the same machine holds the same launch
credential and is not. This is an identity, not an authority. A harness
has no window, so its pages count as the host window.

Page tickets and session-bound WebSocket tickets use the shared single-use
ticket implementation. A page ticket has no subject or deadline. A WebSocket
ticket names a durable session and has a short lifetime.

### Browser origin and peer locality

`OriginAllowed` runs before browser credential admission on the WebSocket,
bootstrap, and page-URL routes. Cookies are host-scoped rather than port-scoped,
so another listener on the same host could otherwise cause a credentialed
WebSocket request. The expected scheme comes from the request's TLS state.
Headerless native requests proceed to their separate credential and peer checks.

The launch credential alone may open a WebSocket only from a kernel-reported
loopback peer. An off-host upgrade must name a live durable session through its
session cookie, header, or single-use ticket. The session's binding class must
admit the actual peer, and key-bound devices must present a request-bound device
proof. A ticket names a session but does not replace the liveness, binding, or
proof checks.

Authentication failures on browser-facing routes use the same non-disclosing
404 shape as an unavailable route. Structured authentication routes return
their documented refusal codes and hints.

### Health and activation

`/healthz` returns version and backend identity without credentials so clients
can distinguish restart from unavailability before they possess a valid
credential. It provides no CORS read permission and still uses the host guard.

During supervised activation trials, `Config.WaitForActivation` gates every
other route, including credential rotation, tickets, transfers, bundles, and
WebSocket upgrades. A disconnected request stops waiting through its context.
Activation failure is HTTP 503, distinct from credential refusal.

### Startup readiness

Every executable boot binds its listener before `App.Start` and calls
`MarkReady` after it (`Config.RequireReadyForBootstrap`). Until then:

- `/bootstrap.json` runs its origin and credential checks, then answers 503
  with `Cache-Control: no-store` and `Retry-After: 1`. Once the boot reports
  progress, the body is
  `{"reason":"starting","phase","detail","step","steps","startedAt","updatedAt","aliveAt","updatingTo"}`
  with Unix-millisecond times; before any report it is a bare text 503.
  `MarkStartupFailed` answers 500. `MarkMigrationsPending`, for a boot
  started with `--refuse-pending-migrations` whose store refused, answers 409
  with `{"reason":"migrations-pending","database","build","pending"}`
  ([no live migration on Windows](../specs/app-update.md#no-live-migration-on-windows)).
- `phase` is the `boot: phase=` log id and `detail` is display text.
  `step` and `steps` count sub-steps such as pending migrations.
  `updatingTo` names the version the boot is finishing an in-app update to.
- `updatedAt` advances only on observed progress: a phase beginning or
  ending, a new detail or step, or work seen by the once-a-second
  heartbeat since the previous one. Work is the database file or its
  `-wal` changing size, the process using at least a twentieth of a CPU
  (user plus system time), or the process moving at least 64 KiB/s to or
  from storage (`/proc/self/io` on Linux, `proc_pid_rusage` disk bytes on
  macOS, `GetProcessIoCounters` on Windows). A Linux kernel without
  `/proc/self/io` has no I/O counter, so only CPU and file sizes count
  there. A sort, a `PRAGMA foreign_key_check`, a cold read and a rebuild
  all count. A table rebuild also reports a step
  before each index build and before its foreign key check, so the detail
  names what is running. `aliveAt` advances on every heartbeat and means
  only that the backend is running. Both stop when no boot phase is open.
  The Windows launcher fails a boot after 30 s without an `updatedAt`
  change, naming the phase, and after 30 s without either changing reports
  that the backend stopped responding.
- Limit: a step blocked without working, such as a statement waiting inside
  SQLite on a lock another process holds, reads as stalled after 30 s. That
  is the intended outcome. `modernc.org/sqlite` offers no progress-handler
  registration on its connections, so the work signals are process-wide
  rather than per statement.
- `/healthz`, `/pageurl` and the SPA assets are served. A loopback `/ws`
  upgrade is admitted; its hello omits routes, the browser capability and
  the backend name, and every RPC outside `Config.StartupMethods` (the
  launcher's `ShutdownBackend`) returns `temporarily_unavailable`. Every other
  route, and an off-host upgrade, closes without a response.
- The attached-backend bootstrap hop and the `--connect` stub pass a far
  backend's starting report on unchanged.
- A phase can fail without stopping the boot, as a sweep of the previous
  instance's residue does (`StartupReporter.BootPhaseFailed`). From then
  on every hello of that process, before and after `MarkReady`, lists it
  in `bootFailures` as `{phase, detail, error}`. The page's connection
  strip names each failed phase with its error. A dismissal holds for
  that launch's failures in that page
  (`frontend/src/lib/stores/bootFailureNotice.svelte.ts`).
- Limit: a paired device on another machine cannot see the starting state
  while the store opens. Its session credential and device proof are
  verified against the identity store, which the boot opens after the
  database and its migrations (`app.init_identity`). Until then its
  `/bootstrap.json` gets the non-disclosing 404 of an unknown credential and
  its session renewal gets no response, which the client treats as
  inconclusive: it stays paired and retries on its ordinary reconnect
  ladder instead of the starting poll. It sees the report for the phases
  after `app.init_identity`.

The body is `internal/startupprogress`, which the Windows launcher shares,
with the work sampler and the stall rule every judge of a start applies.
`StartupReporter` (`startup_progress.go`) turns `App.Start`'s boot phases
into these reports; boot wiring installs it through `app.SetBootProgress`.

The page reads the same report for its own backend and every attached one
(`frontend/src/lib/transport/bootstrap.ts`). A starting report is not a
connection failure: `WSClient` publishes status `starting` with the report,
polls every 500 ms without backoff or dormancy, and connects on the first
served manifest. Calls made meanwhile reject with a non-terminal
`DisconnectedError`, which passive reads treat as offline. A bare or
malformed 503 stays an ordinary transient failure on the reconnect ladder.
The harness can hold a boot before `App.Start` for tests
(`diagenv.HarnessHoldStartup`).

## RPC failures

A failed call answers with `FrameError`: a `code`, a `message`, and, for any
failure the backend logged, `detail` (`ErrorDetail`). `detail.ref` matches the
backend log line `(id: <ref>)` that holds the full error, `detail.method` and
`detail.at` name the call and its time, and `detail.chain` lists the error's
wrap layers outermost first (`errorsx.Chain`). Every caller is an
authenticated session that was allowed to make the call, so the message and
chain are the method's own on every origin (`transport.CallerError`, the
one rule for what a caller is told about an error). A panic's value stays
in the log; its frame carries only the reference, and so does an argument
the dispatcher could not decode. `already_handled` carries no detail.
A `forge_rate_limited` failure also carries `reserve` (the forge's quota was
kept for the user's own actions rather than spent) and `resumeAt` (RFC 3339,
when the forge may be asked again), from `forgeapi.RateLimitedError`, so a
client words the pause without parsing the message.

The dispatcher refuses a call before any method runs in two ways: a call it
does not have answers `method_not_found` (identically for an unregistered
method and one hidden from a non-loopback origin), and a call whose
arguments do not fit the method answers `bad_params`. Either way the call
did not run, and the caller was usually built from a different release.
Only the dispatcher sets the frame's `dispatch` field
(`dispatchrefusal.Refusal`), and every reader takes it as the answer to who
refused. A kind the reader does not know reads as no field. `{"refusal":"unsupported"}` names nothing. An `unreadable`
refusal names the method, the 1-based argument that did not decode, and a
`problem` built only from argument counts or from a JSON type mismatch's
expected Go type and received JSON kind. Any other decoder error, which can
repeat the value refused, stays in the log, and the frame's `detail`
carries only its reference. The message is a sentence a person can act on
(`internal/dispatchrefusal`), so a page or client already shipped shows it
as it is.

A frame without the field comes from a release before it (v0.0.14 to
v0.0.19). One legacy table per side holds the exact texts those
dispatchers sent: `dispatchrefusal`'s `legacy` and
`LEGACY_DISPATCH_REFUSALS` in
`frontend/src/lib/transport/dispatchRefusal.ts`, pinned to each other. A
frame whose whole message matches the table is that dispatcher's refusal.
Any other fieldless frame is a method's own failure, shown as sent, except
that the page adds version advice to a v0.0.15 to v0.0.19 forwarder's
message ending in a refusal from the table.

Every reader words a refusal once, where it becomes an error, and keeps the
code for branching. In Go that is `dispatchrefusal.Message`, used by
`rpcclient.Error`, the Windows launcher's client and the harness client: the
sentence, then what did not fit. In the frontend it is the `TransportError`
constructor. Its message, built when first read, names the computer and
says what the page knows about the two versions (the page's own
`PAGE_VERSION` against the computer's hello `bundleVersion`, captured when
the refusal arrived). It gives the remedy that knowledge supports
(`frontend/src/lib/stores/versionMismatch.ts`). What did not fit, or an
older release's own text, is the error's `cause`. The shared error surfaces
show the refusal, or a forwarded one, whole beside the caller's headline;
its toast stays until dismissed and is not shown twice under one headline. A computer that forwards another computer's dispatcher
refusal answers `remote_unsupported` without the field. Its message names
the destination and keeps the refusal's kind, and its `detail` keeps what
did not fit.

The backend retains its recent log lines in memory (`logging.Output`).
`GetErrorLogLines` (scope `threads:operate`, the grant that already lets a
session run an agent on that machine) returns the lines leading up to a
reference until they age out. The frontend reads them from the backend that
answered the failed call when it captures the error, so an error toast or pane
banner can show the chain and copy a report with the log
(`frontend/src/lib/stores/errorReports.svelte.ts`).

### Connection failures

A call whose computer cannot be reached rejects with `DisconnectedError`
(`frontend/src/lib/transport/wsClient.ts`). Every one `WSClient` raises
carries the computer's registry key (`backend`) and a `reason`, and its
`message` is one sentence that names the computer, such as "Nexus is
offline." (`transport/disconnectWording.ts`). The name is the one the
computer's row shows (`backendDisplayName`, from the namer `src/main.ts`
installs). The computer the host's own window runs on is "This computer",
which is "not responding" rather than offline. The transport's own account
(close code, peer reason, the underlying error) is `diagnostic`, which
error reports list under Details and the frontend error log keeps. A route
check that reaches no verified address names the computer the same way on
both clients (`noVerifiedRouteSentence`; `deviceclient` in Go).

Once a computer has been unreachable for `UNREACHABLE_SETTLE_MS` (the
same measure, restarted by a backend answering that it is starting, after
which the page shows it as unreachable) and its last connection attempt
failed, a call is refused at once with reason `offline` instead of waiting
on another attempt; it still counts as demand on the ladder. Every wake
(Retry, resume, `online`, a sleep gap, including one the call itself is
first to find, the host's `reachable` event, a new pairing) ends that until
an attempt fails again, so the only attempts a call waits on during a
settled outage are ones a wake started. An outage shorter than the settle
time, such as a backend restart, holds calls until the next attempt as
before. A call refused this way never left the page, so a write treats it
as not done rather than unconfirmed (`isUnsentConnectionFailure`).

An error toast already on screen with the same message and reason and no
action is not shown twice (`addErrorToast`), so calls that fail together on
one computer read as one toast while another computer's failure stays
apart. A toast with an action (a copy of typed text, a retry) is always its
own.

## HTTP RPC and additional receivers

`POST /rpc` is the bounded one-shot RPC surface for the `ao` CLI. It accepts a
method name rather than a numeric ID and returns dispatcher outcomes in the
ordinary `ServerFrame` envelope. HTTP status represents transport failures
such as an invalid HTTP verb, unreadable body, or missing authentication.

Each scoped token contains a fixed allow-list and expiry. The dispatcher still
applies the registered method scope, route, and argument-dependent checks. A
token does not widen a method's authority.

Additional receivers use stable package/type labels because those labels feed
method IDs. Receiver registration exposes all generated methods for that
receiver, so production registration is an authorization decision. Local
harness receivers stay local-only.

## Byte route deadlines

The ticketed byte routes under `/attachments/` replace the server's 60 s
read and write timeouts per request. On the backend, an upload's bytes,
and a thread attachment's download, get the transfer window for their
length (`AttachmentTransferWindow`, a 5 minute floor at 35 KiB/s;
`AttachmentTransferWindowFor`). A tracker upload's answer, which comes
after the tracker's answer and the refresh, gets the whole upload's time
(`UploadWindow`: the window, `AnswerAllowance` and a minute to write it).

The tracker's download route is bounded by progress instead (a request
with no body; `DownloadByProgress` refuses one that declares a body): no
read deadline, since a read deadline that passes while the answer is
awaited ends the request through net/http's background read, and a write
deadline moved to 90 s past each write (`TransferStallWindow`), at most
once a second (`ProgressEvery`). Such a download that stops moving ends
89 to 90 s after its last byte, and one that keeps moving has no total.

A relay (`backendproxy.CarryTransfer`) carries every byte route with one
rule, owned by one timer per request (`internal/backendproxy/transfer.go`):
the transfer ends when no byte moves for `TransferStallWindow` in the
direction it waits on (the page's body while it goes up, the upstream's
answer once its headers came), except that the upstream has
`AnswerAllowance` (9 min: the slowest backend answer, a tracker upload's
at 8 min, and a minute to cross the hops) from the request's last byte to
its answer's headers. Nothing is sized from a declared length, and
nothing relies on the backend's timers or on a dialer's keepalive, since
the backend may be another computer on another version.

What the page is told when a carry ends before the upstream's headers is
true of what may have happened, and one function owns it
(`carriedTransfer.failed`), from how the carry ended and two facts: whether
the request is an upload (any method but GET and HEAD, whatever its
length) and whether its body went out whole (an empty one is whole at
once). An upload not sent on whole cannot have been applied and says to
send it again: 408 for a page that stopped sending, 504 for an upstream
that stopped taking the body, 502 for a connection that ended mid-body,
503 when the request's headers never went out ("could not be reached, so
nothing was sent") or this computer stopped. An upload sent on whole says
it may have been received and to check before sending it again, whatever
ended the wait: 504 for an answer that did not begin in time, 502 for a
connection that closed or reset, 503 for this computer stopping. A request
that is not an upload keeps a download's words: 504 "try again" for an
answer that did not begin in time, and 503 "backend unreachable"
otherwise. Each reason is plain text the page quotes. An upstream that
stops after its headers has the page's answer cut. An upstream that
answers before the body's end has its answer carried at once: the relay
ends its read of the page rather than wait for the rest of the body.

The request's context ending (the page leaving, this server shutting
down) ends a blocked read of the page at once, so a shutdown's join does
not wait out the stall window behind a page that stopped sending; the
carry returns only after that callback, and a fire of the timer, have
finished with the page's connection.

## Method metadata and routing

`methodgen` scans bound methods and emits the Go `MethodMeta` table and the
frontend route table. Method IDs are FNV-1a 32-bit hashes of
`<package>.<typeName>.<methodName>`.

Every exported bound method has:

- a `//ao:scope <name>` annotation;
- a route, either inferred from a supported first parameter or declared with
  `//ao:route home|selected|all`; and
- step-up metadata when fresh owner confirmation is required.

Scope determines whether the caller may invoke a method. Route tells a
multi-backend client which connection should carry it. The server receiving the
frame does not forward it to another backend. The client resolves a route
untracked (`Call.ByID` in `frontend/src/lib/transport/runtime.ts`): routing
reads reactive state (the entity index, the focused pane's thread, the
selected computer), and a call issued inside an `$effect` or `$derived` must
not subscribe it to that state.

`thread` and `project` routes are inferred from first parameters named
`threadID` and `projectID`. `workspace` is inferred from a first
`gitapp.WorkspaceRef`. An explicit route overrides inference for methods whose
first ID is not their execution location. Run `make methodgen` after changing
methods, vocabulary, receiver specifications, or generator inputs.

### Method budgets

A bound method's server side may run for `DefaultMethodBudget` (45 s, the
bound of one git, gh or glab command that runs no hook, or one forge
request) unless it declares `//ao:budget <duration>`. A command that runs a
user's hook (commit, push, pull, checkout, branch creation, worktree add,
merge, and the forge CLIs' create, which pushes) gets `gitops.HookTimeout`
(10 minutes) and is stopped with its hooks, so every method that reaches
one declares a budget covering it. `methodgen` writes the budget into
`MethodMeta.Budget` and the frontend's `METHOD_BUDGETS_MS`, and every client
waits the method's budget plus `MethodAnswerMargin` (15 s): `rpcWaitMs` in
`wsClient.ts`, `transport.ClientWait` for Go clients (the `ao` CLI, the
thread tools' peer calls). The server's answer, a timeout of its own
included, therefore arrives before any client gives up, and the method's
own error reaches the user.

A method whose run can pass the default declares a budget that covers it,
and names the bound in `methodServerBounds`
(`internal/app/app_method_budget_test.go`), added up from the constants of
the packages that own each step. A method that repeats a bounded step
(downloads, resumed fetches, chunks) bounds its whole run by its budget
with `withinMethodBudget`. A wait for a lock another run holds is not
covered. `TestEveryMethodReachingALongStepDeclaresItsBudget`
(`internal/app/app_budget_reach_test.go`) finds the methods that need a
budget: it walks the typed call graph from every bound method to the
functions that apply each long step (a hooked command, the bounds
`methodServerBounds` adds up) and fails when the method's budget is
under the longest step it reaches.

A write whose answer can still be lost (the connection drops while it runs)
takes a client-minted attempt id and has an outcome method that waits for
a running attempt: `GitCommit`, `GitPush`, `GitPull` and `GitCreatePR` with
`GetGitActionOutcome`, `SubmitPRReview` with `GetPRReviewSubmitOutcome`.
One record keeps them (`writeAttempts` in
`internal/app/app_write_attempts.go`): a repeated id writes nothing and is
answered from the first arrival, and every outcome method answers a
failure with the code, message and chain its first caller was told
(`transport.CallerError`), so a lost answer still says why a hook or git
refused the write. Attempts live in process memory, so a restarted
backend answers `unknown` for every earlier attempt.

## Event replay and filtering

Each registered channel has one `ChannelPolicy` describing scope, retention,
entity filtering, and background behavior. The event ring is an in-memory,
bounded reconnect buffer. SQLite remains the authoritative history.

The hello frame carries:

- wire `protocolVersion`;
- backend and launch identity;
- deployment capability flags;
- the visible channel heads as `replayBaseline`;
- connection-specific authorization information; and
- the boot phases that failed without stopping the boot, as `bootFailures`
  ([startup readiness](#startup-readiness)).

A new launch invalidates cursors from an earlier sequence space. On reconnect,
the client asks for replay from its saved per-channel cursors. Live and replay
frames may interleave, so clients reconcile by sequence and wait for the replay
completion marker rather than relying on arrival order.

Each ring holds up to `DefaultRingCapacity` frames within `RingByteBudget`
wire bytes and evicts its oldest frames first; the newest frame is always
kept. Together the two bounds are the reconnect budget: a client that
reconnects within 30 s while a thread runs 100 agents replays every channel
without a gap. The harness measures that burst at about 150 frames/s on
`provider:item_event`, the busiest channel
(`e2e/tests/transport-replay-burst.spec.ts`), and
`eventbus_ring_budget_test.go` pins the bounds to the budget. One ring serves
every thread, so threads bursting at once share the window. A channel whose
policy sets `BulkOutput` (raw terminal, background-command and CI log output
whose client recovers a gap from the output's own source; a terminal keeps
only its newest 256 KiB there) keeps `BulkOutputRingBytes` instead. All rings together
retain at most `RingBytesCeiling`; past it, an emit evicts the oldest frames
of the ring retaining the most bytes, never a ring's newest frame. A frame on a
default-retention channel is also released once it is older than
`RingRetainFor`, by the next emit on that channel or by the bus sweep every
`RingSweepEvery`, so a quiet channel does not keep its last burst. The
backend's idle memory release also sweeps at once (`Server.SweepAgedFrames`).
A cursor below a released frame receives `gap:true`.

### Cursors and watermarks

A client's cursor on a channel is the highest `seq` it has accounted for:
the last frame or watermark it received. A frame withheld by the watch set or
the lease still consumes its channel's `seq`, so a client that receives only
part of a channel would otherwise keep a cursor at its own last frame while
other threads stream, and its next reconnect would receive `gap:true` once
the frames above that cursor aged out or were evicted.

A watermark is an event frame with `watermark:true` and no `data`, for
example `{"type":"event","channel":"provider:item_event","seq":42,"watermark":true}`.
It states that every frame up to `seq` on that channel that the connection
may receive has already been sent. The subscriber records, per channel, the
newest frame it withheld through the watch set or the lease. Every
`WatermarkEvery` (30 s) the connection sends those marks behind every frame
already queued for it. A mark is not recorded while the channel has an
unannounced loss, and any frame that reaches the delivery attempt, delivered
or dropped, clears it, so a watermark never moves a cursor past a lost frame.
Channels withheld by origin, grant or channel subscription get no watermark:
the hello baseline and replay omit channels hidden by origin or grant, and a
client that subscribes to named channels keeps cursors for those only.
Replay ends with a watermark for each channel whose newest replayed frame the
watch set withheld. Watermarks are per connection; they are never stored in a
ring or sent to another client.

The client moves its cursor forward to a watermark's `seq`, never back, and
dispatches nothing. During replay it buffers watermarks with other events and
applies them in sequence order. When a connection drops, its cursor therefore
trails the newest withheld frame by at most 30 s, which leaves 4.5 minutes of
`RingRetainFor` for the outage and the reconnect backoff.

### Gap markers

`gap:true` instructs a client to reload authoritative state. It is returned
when a cursor is below retained history, above the current head, or names a
sequence space for a channel with no ring. The marker's `seq` may be lower than
the client's cursor and must be encoded even at zero.

Ephemeral channels do not replay retained frames. Latest-only channels return
the current value rather than reporting an eviction gap. Both still report an
above-head cursor because it belongs to another sequence space.

When a subscriber buffer is full, the server records the affected channel. The
next deliverable event for that channel carries `gap:true`; other affected
channels receive standalone gap markers before later delivery. Latest-only
channels do not need a marker because their next frame supersedes the loss.
The announcement lists the entity keys of the dropped frames in `gapThreads`
when every dropped frame had one and they number at most `MaxWatchThreads`;
the frontend then recovers only those threads. Without the list, as on every
replay marker, recovery covers every thread.
Client-side forward-sequence detection remains a second loss signal within one
connection.

### Watched entities and paused clients

A `watch` frame replaces the connection's complete watched-thread set and its
watched-scope set together. Connections that never send one receive all
events. On reconnect the client re-sends both before asking for replay.
Entity-filtered channels withhold events outside the thread set; other
channels continue to support navigation, notifications, and summary state.
Empty or unrecognized entity attribution fails open to delivery.

`scopes` narrows `provider:item_event` further, to the subagent transcripts
the client is viewing. Each entry is a `{threadId, scopeRootId}` pair, at most
`MaxWatchScopes` of them, each id bounded like a thread id. `scopeThreads`
completes a stated set: it names threads, at most `MaxWatchThreads`, whose
every scope is admitted. A client whose pairs exceed `MaxWatchScopes` names
the threads it views the most scopes of there, so any set it views can be
stated within the bounds at the cost of those threads' other scopes. The emit
funnel attributes every item event with its thread and the row's `parentId`,
which every frame on that channel carries, one row per frame. A frame with an
empty scope is a root row and follows the thread set. A frame with a scope is
delivered only when its pair is named or its thread is in `scopeThreads`,
whether or not its thread is watched. An absent `scopes` field admits every
scope of a watched thread; `[]` admits root rows only. An oversized, empty or
malformed entry refuses the whole frame with `bad_params` and leaves the
previous sets in place. No other channel carries a scope.

Withheld frames are not transport loss and do not produce gap markers; they
produce [watermarks](#cursors-and-watermarks). Scope
filtering runs before drop accounting, in live delivery and in replay alike,
and gap attribution names threads, never scopes. The frontend therefore
disables inferred forward-gap handling only for registered entity-filtered
channels after it has sent a watch set.

The frontend composes the scope set from the surfaces that read child rows:
scoped timelines name their own scope and the scopes their launch, lifecycle
and completion rows live in. A scoped surface registers before its first
history read, and re-reads when resolution adds a scope, so rows written
before the watch applied are recovered from the snapshot. Collapsed subagent
cards read anchor metadata and `provider:subagent_progress`, which are not
scope-filtered. The background tray, open or closed, names no scope: it
reads `ListLiveBackgroundTasks` when its thread opens and after a reconnect
or a lost frame, and otherwise applies the rows of the launches that changed
from `provider:background_tray` deltas, which are filtered by thread. An
open running command row additionally holds one `WatchBackgroundTaskOutput`
watch per connection and applies `provider:background_task_output` frames,
filtered by thread; the watch belongs to the connection that opened it
(only that connection's release lands), is released on collapse and with
the connection, and ends with the task; the app keeps its own record of
each bound watch so the cleanup is unbound by the task's end or the
client's release even after the tailer has let the watch go. A gap on the
channel re-watches every held tail.
`provider:background_tasks_changed` is a payload-free, wildcard refetch nudge
for readers that must hear about threads no pane shows. The tray's loop,
watch and reminder rows read `ListThreadWakes` when the thread opens and
after a reconnect or a lost frame, and otherwise apply
`thread:wakes_changed`, which carries one changed row with its thread and
is not filtered by thread, so a reader without a pane can apply it.
The Agents segment reads `ListThreadAgentRows` the same way. A
`thread:agent_rows_changed` frame names the caller thread whose rows
changed (a nested caller included) and the request, carries no row, and
is not filtered by thread: the segment reads the rows frames named again
(`GetThreadAgentRows`, up to 32 at once) when it lists them, and its list
otherwise.

A `lease` frame reports whether the platform has paused the client. It is not
page visibility, focus, or pane selection. New connections start active.
Background policy may withhold live code spans (`highlight:live`) and merge
provider item deltas. A merge joins only deltas that continue one another in
the row's stream (`offset`); any other delta flushes the pending merges and
goes out on its own.
Returning active flushes pending deltas in channel sequence order before later
pass-through frames.

## Framing, coalescing, and keepalive

All messages are JSON text frames; binary frames are rejected. RPC responses,
single events, event batches, replay completion, gap markers, watch state,
lease state, screen presence, and keepalive have distinct frame shapes.
Unknown additive fields remain compatible.

Every connection coalesces events over a small bounded window to reduce webview
message overhead. A single event keeps its ordinary frame shape; multiple
events use `type:"batch"`. Non-loopback connections may also negotiate
permessage-deflate. Coalescing preserves channel sequence order and respects
the configured event-count bound. An RPC reply goes through the connection's
event pump, which first writes every event already queued for that
connection, so an event a method emitted before returning reaches the client
before its reply; item deltas a background lease is merging stay held. Carried sockets (`/ws/backend/<id>`) and a phone's own
sockets are single ordered streams and keep that order; replay frames carry
older ring events and are reconciled by sequence, not by reply order.

Each connection caps its in-flight RPC handlers. Reaching the cap refuses the
frame immediately with `client_overloaded` instead of parking the read loop:
the reader keeps serving the connection's other frames, and the caller gets a
settled rejection naming a call that never started.

When the read loop exits, for a client close, a network drop or a server-side
teardown, the connection closes its event subscriber and cancels the
connection context at once. It then waits for the handlers that started and
for its pump, keepalive and session watchdog, and only then runs the
connection's cleanups. Only a method marked `//ao:callerbound` sees its
caller's departure as context cancellation; every other method keeps running
until it returns or the server stops, whatever its caller does. The `/rpc`
route applies the same rule to its request. The [application guide](../../internal/app/AGENTS.md)
says which methods may be caller-bound. A reply written after the socket is
gone fails at once and is dropped.

The server sends application-visible ping frames on the heartbeat cadence and
periodically verifies a protocol pong while the reader is parked. Every write
has a deadline. Close logs record peer, duration, and a specific server-side
cause when known. The frontend's stale-socket threshold is defined relative to
the heartbeat period and does not judge browser-hidden intervals where timers
and delivery may be throttled.

`transport.heartbeat.v1` in hello arms that watchdog before the first ping
and permits a client `ping` frame requesting an immediate heartbeat. Resume
uses this probe to verify an open socket; repeated wake signals do not extend
its deadline. Older servers arm the watchdog by sending their first heartbeat
and receive no probes. The connection banner distinguishes resume verification
from replay and snapshot recovery, and reports recovery only for a connection
that replaced an earlier one of the same client.

## Session lifetime and revocation

`SessionConns` maps durable session IDs to current WebSockets. It exists so a
revocation can stop event delivery immediately rather than waiting for the next
RPC. Empty session IDs are never registered.

Admission checks the session before upgrade. After registry attachment, the
server checks it again to close the race with revocation between those steps.
Session-bearing connections then recheck liveness periodically and enforce the
configured maximum connection lifetime. Loopback page connections retain their
documented exemption from the network-session lifetime cap.

Revocation teardown:

1. closes the event subscriber;
2. cancels connection work; and
3. closes the WebSocket to wake the reader.

The steps are idempotent and run without holding the registry lock. The woken
reader then runs the ordinary connection teardown, whose cleanup stack also
removes the connection from the registry. Transport stores no revocation
tombstone; the durable identity rows remain authoritative for later admission.

The per-RPC scope hook also consults current session liveness, so an established
socket cannot continue invoking methods from authorization captured at upgrade
time.

## Client attribution

The upgrade URL carries a durable browser-profile device ID and a per-page-load
connection ID. Bound methods read them with
`transport.ClientFromContext(ctx)`. The generated TypeScript signature omits
the leading Go context parameter.

The device ID supports attribution. The connection ID supports echo
suppression. Tabs in one browser profile share a device ID and must still
receive one another's writes. Both identifiers may be empty for background,
in-process, and test calls.

## Device-facing credential routes

Invitation minting, redemption, confirmation, refresh, ticket minting,
passkeys, recovery, and own-device enrollment use dedicated bounded HTTP
routes. They share transport authentication and refusal encoding while
`internal/identity` owns their durable state and cryptographic decisions.

Per-peer budgets are applied before expensive parsing or cryptography and are
bounded in memory. The accepted socket is the default source of peer identity.
Trusted-proxy handling must be explicit and limited to the configured proxy
boundary.

Recoverable refresh is specified in
[session-renewal.md](session-renewal.md). Remote access roles, session binding,
pairing, and step-up behavior are specified in
[remote-access.md](../specs/remote-access.md).

## Validation map

The highest-value transport tests cover:

- stable-port precedence, fallback, rebind failure and queued connections, and
  IPv4 socket family;
- same-port TLS classification, SNI selection, certificate swaps, and temporary
  accept errors;
- every credential carrier across loopback and off-host peers;
- origin, binding, device-proof, activation, and rate-limit boundaries;
- generated method metadata and frontend registry parity;
- replay ordering, both directions of cursor gaps, subscriber overflow,
  entity filtering, and background coalescing;
- blocked writers, keepalive timeout, session revocation during upgrade, and
  cleanup races;
- the in-flight RPC cap refusal and read-loop liveness while handlers are
  parked; and
- mixed-version hello, refusal, refresh, and additive-field compatibility.


### Paired worker updates

`ThreadOwnerChanges` serves one bounded wait for the authenticated device
on its existing carrier. The connection hello and each wait answer name
the backend launch. A replaced carrier or launch invalidates outstanding
reads. The caller records the reported changes as owed before advancing its
cursor and continues waiting while independent readers apply ordinary and
prompt changes. Closing the listening connection releases its device log.

`ThreadOwnerRecovery` pages by stable keys through held prompts, active
work, uncollected answers and structural revisions. `ThreadToolRequestStatus` carries batched
status and link-state reads, original-source link contact and exact
structural acknowledgments. These operations use `thread-tools.v2`.
