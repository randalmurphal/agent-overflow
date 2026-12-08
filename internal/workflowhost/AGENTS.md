# Workflow execution host

This package implements `engine.Runner`: it turns one phase, fan-out unit, or
join into a provider turn or supervised tool command and reports one outcome to
the engine. The engine decides what runs next.

## Boundary

- Reach application capabilities only through the consumer-side interfaces in
  `host.go`. `workflowHostAdapter` in `internal/app` is the sole adapter and
  remains forwarding glue.
- Add a required application operation to the narrow owning interface. Do not
  import or retain `*app.App` here.
- The store is an explicit runner dependency, not a host capability.
- Keep bound methods, scope annotations, routes, DTO conversion, and wire events
  in `internal/app`.

## Attempt lifecycle

- `Runner.Start` installs exactly one tracked attempt and eventually reports
  exactly one terminal or parked outcome. `Stop` and stale callbacks must not
  produce a second outcome.
- Route every provider send through `sendIfActive`; its identity and epoch checks
  are the protection against late sends after stop, restart, or takeover.
- Bound provider start, send shutdown, inactivity, and retry waits. Cancellation
  must reach provider and tool subprocesses and their process groups.
- Treat typed provider usage limits as parks rather than transient retries.
- A continuation may reuse a provider session only after proving the expected
  provider context still exists and belongs to the phase thread. A live or a
  cold session is proven by the provider's own start
  (`SessionHost.EnsureProvenSession`), never by reading its transcript or by
  the session being registered. Only a Claude count of user messages, or the
  CLI's report that it took a prompt written to it, proves the conversation;
  a report that it is gone, empty or of unproven content makes the context
  unavailable.
- Human takeover detaches automation without discarding the reliability
  deadline and restores the correct schema when control returns.

## Workspaces, units, and artifacts

- Provision and adopt worktrees through the shared workspace helpers. Preserve
  branch naming and ownership across item, unit, call, and recovery paths.
- Fan-out units receive isolated sub-worktrees when required. Retire them only
  after their outcome is durable.
- Tool processes use the same supervision and envelope-validation path as other
  workflow tool execution. The process runs through `procutil.StartGroup`;
  the exit status of a process the runner or shutdown stopped is never its
  result, and a process the command leaves running in its group is kept.
  A stop is SIGTERM first, so shutdown calls `Runner.StopTools`, which joins
  every tool reaper before the engine closes.
- Settle an accepted attempt's narrative from the documented ordered sources;
  do not replace missing narrative with envelope text.
- Capture artifacts beneath the run-owned artifact root. Listing and opening
  must reject traversal and paths outside that root.

## Remote placement

- An element whose `RunRequest.Computer` is a paired computer runs there
  (`remote.go`); the wire contract is `remote_wire.go` and carries no run
  request, store row, path or secret. Persist the dispatch before sending it,
  settle a dispatch only through its compare-and-set transitions, and let a
  late or stale reply change nothing. A dispatch that may have reached the
  computer is never abandoned until it answers about it.
- An attempt is bound before its dispatch is sent and stays bound while a
  settlement downloads, so a stop cancels either. Settlement claims it
  (`detachRemote`) only for the local effects and reports the outcome only
  when its compare-and-set, fenced to its attempt and unit try, settles the
  dispatch. A stop owed for a dispatch
  whose call is in flight (`sending`) is sent after the call ends.
- A resume adopts a live dispatch only as a `Recovery` of the same work at
  the same input commit; anything else stops it. Every output commit is
  pinned before the destination retires its checkout; it is adopted only for
  a `done` writing element, by `FastForwardHandoff` on the run branch.
- Stops and collects the computer has not answered stay owed for the
  reconciler; spend is counted once (`usage_recorded`).
- The destination runs an element through `StartHosted` (`hosted.go`): the
  ordinary start path with a pre-cut workspace and the sender's prompt
  context, keyed by `HostedItemID` (calling device and dispatch). Run-side
  effects (feedback acks, campaign memory, artifact capture into a run) stay
  on the sending computer.

## Tests

- Use `fakeHost` capabilities to state only the dependencies a test exercises.
- Keep git behavior real where the contract depends on git answers.
- Preserve the real observer bus default for subscription-lifetime tests.
- Isolate provider homes and process spawning through `kerneltest`; tests must
  never inspect the developer's provider state or launch a real provider.
- App-level bound-method and transport behavior stays in `internal/app` tests.

See `docs/specs/workflows-system.md` and `internal/workflow/engine`.
