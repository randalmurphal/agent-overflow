# Commands on connected computers

A conversation stays on its current computer while selected commands run in a
registered project on another one. For moving the whole conversation, use
Move or Copy instead; that transfers provider history and optionally the
workspace through the separate conversation-transfer protocol.

## Setup

Connect both computers in Settings → Devices → Computers. Under
**Agent remote access** on that page, pick the originating computer in
**Agents on** (shown when there is more than one) and turn on the
destination's switch. The frontend mints a destination
invitation, enrolls the originating computer, compares both verification
numbers and the destination identity, then confirms and enables commands.
Each computer retains its own device key and rotating credentials. Pairing a
phone to both computers does not silently give either computer the phone's key.

This is an ordinary full device pairing between computers you control. The
agent toggle separately controls whether new peer commands can start. Disabling
it leaves the pairing intact and allows status/cancel for previously accepted
jobs. Revoke the originating device under Devices with access on the destination's
Settings → Devices → Access & network page to end
its device access. Confirmation and enrollment retain the usual step-up checks.

Enabling verifies the destination's connection and command permission first.
An unavailable, unconfirmed, incompatible, or view-only pairing cannot become
enabled. Disable works offline. If a reply was lost during pairing, try Enable;
if it fails and the frontend can reach the destination, Connect again repairs
the pairing. An incomplete saved profile keeps that recovery path after closing
settings. Existing computers appear once; the add selector lists new peers.

## Agent use

Claude, Codex and Antigravity sessions receive the built-in **ao-remote-tools**
MCP server only while at least one paired computer is explicitly enabled and
the conversation may use it (`remoteToolsEligibility`: build, provider,
workflow grant, destination opt-in and the conversation's own toggle). Pairing
alone leaves tools off. Settings keeps the unavailable control visible and
disabled when there are no computers to enable. The composer's MCP menu can
also disable tools for an individual conversation. It uses the same provider
registration and HTTP boundary as **ao-browser-tools**. Tool descriptions carry
usage; no CLI guidance is injected into the system/developer prompt. Claude TUI is not supported.
Workflow phases must declare `remote-commands` in their frozen definition.

| Tool | Use |
|---|---|
| `remote_computers` | Enabled computers, execution OS/architecture, Windows host versus WSL, executable paths, registered projects and worktrees. |
| `remote_run` | Exact `argv`, or exact `script` plus explicit `interpreter`; destination project/workspace, a caller-chosen UUID `request_id`, and an optional short `label`. |
| `remote_jobs` | Recover this conversation's job IDs, receipts and completion-queue state (pending first, latest 256 maximum). |
| `remote_status` / `remote_cancel` | Inspect or cancel the original job without interrupting its source conversation. |
| `remote_read_log` / `remote_search_log` | Bounded byte ranges/tails or literal searches of saved output. |
| `remote_fetch_artifact` | Copy one workspace file to a private local path, with size and SHA-256 verification; no inline file bytes in model context. |

`computer_id` takes a paired computer's id or its name as `remote_computers`
shows it, and `remote_run`'s `project_id` takes a destination project's id or
its name. Both resolve on the originating computer with the rules of
`threadtools.MatchRef` (exact id, exact name, then a name unique under case
folding): a computer against the pairings held here, before anything is
sent, and a project name against the destination's `RemoteCommandProjects`,
so the start carries an id every destination version accepts and an id costs
no extra call. A name two candidates share, a name nothing matches and an id
no pairing or project holds are refused beside the computers or projects there
are, at most 10 of them; a computer refusal lists only the computers whose
agent commands are enabled, the ones `remote_computers` lists. Every paired
computer is a candidate, so one named by name meets the same opt-in checks as
one named by id. Project slugs are not accepted here: `RemoteCommandProjects`
does not advertise them.

A `request_id` names one command on one computer. A start under one that this
conversation may already have started on another computer, any watch but one
refused before acceptance, is refused (`remote_request_conflict`) naming that
computer, so a retry whose computer name now resolves elsewhere never runs the
command twice. The check reads the conversation's 256 most recent watches,
the ones `remote_jobs` lists.

Discovery never changes a checkout or enables a computer. Worktree paths are
revalidated at execution. Executable discovery checks PATH without running
binaries; it does not prove their versions or a working GPU. Agents explicitly
run version/GPU probes when relevant. Older peers may omit environment facts.
WSL commands run in Linux even though the host is Windows.

Agents use ordinary Git commands to push/pull changes and create worktrees.
There is no implicit file synchronization, checkout switching, credential
forwarding, or fallback to another machine/directory. Worktrees are useful for
isolated testing but are optional. Commands have the destination account's normal
authority, just like local execution; this is not a sandbox against destructive
commands. Workspace confinement prevents accidental destination selection,
not deliberate escape by arbitrary commands.

Run long-lived commands in the **foreground on the destination**: do not append
`&`, use `nohup`, or otherwise detach from AO's process group. AO backgrounds
the job and manages cancellation. A process left in the job's process group
after the command exits is stopped when it exits; the receipt keeps the real
exit code and carries a `warning` naming the sweep. Stop is SIGTERM to the
group, then SIGKILL after five seconds.

`remote_run` waits for the result like a normal tool call: five minutes by
default, `wait_seconds` up to fifteen minutes on run/status/cancel. A command
that outlasts the wait returns a `backgrounded` receipt with the output so far;
the job continues on the destination and its completion arrives as a message.
Interrupting the turn ends a parked wait the same way. The providers are
configured to tolerate a call of that length (`CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS`
and the server `timeout` for Claude, `tool_timeout_sec` for Codex), and the
loopback transport streams every call as server-sent events with a keepalive
comment every fifteen seconds, because Claude's HTTP client otherwise abandons
a response that has not started after six minutes whatever those settings say.
AO's wait, not the provider, decides when a remote call returns. The command itself has
no time limit unless `timeout_seconds` sets one, up to seven days. Neither adds
reboot survival or automatic restart.

Use a short job label such as “Windows integration tests” or “Train image model”.
Labels accept at most 120 Unicode characters on one line. They are source-only
presentation metadata: the first label is retained and changing or omitting it
on a retry does not alter command identity. The watch also keeps the command
as display text (quoted argv, or the interpreter plus “script”, bounded without
splitting Unicode characters); the label defaults to it, and the tray and
`remote_jobs` show it beside a custom label.

Choose the request UUID before calling. After a lost reply, inspect the same
ID or retry exactly the same arguments with it. Changing the ID can run twice;
changing arguments under an accepted ID is refused. Scripts accept up to 1 MiB,
are written privately with an interpreter-appropriate extension, and are removed
after execution. AO appends the script path to the explicitly supplied interpreter
argv; it never guesses a shell.

The background tray shows jobs and offers Stop plus an on-demand bounded log
view. A tray row is the `remote_run` call it came from: the projection carries
`meta.mcp` and `meta.input` (computer, command, label) like a transcript row,
so both present through the AO tool table in
`frontend/src/lib/components/chat/aoTools.ts`. Both name the computer after
the command, as `(Macaroni-air)`, and a tray row reads a failed check as a
plain sentence. Stop from the tray delivers the cancel, then holds the row at
“Stopping…” until the receipt leaves running or the destination's TERM grace
has clearly passed.

People read names, the model reads ids. A transcript row shows the ids in a
tool's input as what they name: a computer by the name this client's
attachment or the thread's job listing gives it, a job by its label, a page by
its label or title, with an eight-character id only when nothing here can
name it. `ListThreadRemoteCommands` returns `RemoteJobRecord` rows that carry
`computerName` from the source desktop's profiles, so a phone reading the
transcript learns the name too; `frontend/src/lib/stores/remoteJobs.svelte.ts`
holds one listing per thread while its rows need it and re-reads it on the
thread's `provider:background_tasks_changed` nudge. The `remote_run` row is
projected from that listing after the call returns: a running receipt shows
the backgrounded mark with no timer, and a terminal receipt shows the job's
own state, run time and exit code. Expanding an AO row shows the full text
the header clipped, the inputs it left out, and a remote reply as its outcome
and output rather than the JSON the model read.

A tray row is backgrounded only once no `remote_run`, `remote_status` or
`remote_cancel` call is waiting on the job; while a call waits, the row and
the transcript both show a running call. The tool server emits
`provider:background_tasks_changed` when a wait ends with the job still
running, so both surfaces flip together.
The source backend tracks outstanding jobs across frontend disconnects
and source restarts, resuming from the table at boot. A pass checks up to 32
due jobs, four at a time; a job is due again 5 s after a check, 30 s after a
failed one, and 5 s later while a tool call is parked on it. Between passes
the watcher sleeps until the earliest due watch or owed cancel, on a timer
never set shorter than 2 s, and each write that adds or brings one forward
wakes it at once (`nudgeRemoteWatches`, `app_remote_watch_loop.go`); with no
outstanding job it does no work. Successive checks of one host reuse its
pooled connection (`internal/attachedbackends/peerconns.go`). An unreachable host is not an
exited process. A start whose reply was lost is checked against the destination
once no retry is in flight: a host holding no receipt for it never accepted the
request, and that job is released rather than watched forever.
Successful run/status/cancel replies update the same durable observation immediately,
so the tray and `remote_jobs` do not wait for the next polling tick. Older running
observations cannot replace a terminal receipt. The agent need not poll merely
to discover completion.

A completed job enters the **ordinary message queue**, including normal
interrupt behavior and queued-message presentation. Idle conversations lazily
start a follow-up turn. User drafts remain intact. Source registration precedes
the network mutation; one durable transaction inserts the completion message
and transfers notification responsibility to the queue. Stable send identity
and this handoff prevent repeated observations from injecting duplicates.
`notification: queued` means queue ownership, not proof the agent read it;
the provider's echo of the message records it confirmed.
A tool reply that carried the finished receipt is the delivery: the watcher
leaves a job alone while a call is parked on it, and the watch is dismissed
once that reply is written, so the agent never receives the same result twice.
A reply the provider's request abandoned before it was written keeps the watch,
and the completion still arrives as a message. Notices name the computer and
job, retain the exact routing IDs, and include at most 1 KiB of the output's
start plus 2 KiB of its end, untrusted. Log-tool guidance appears only when
output is omitted; general usage instructions stay in tool descriptions.
After handoff, a completion the queue could not deliver is not the person's to
send and never goes to the composer: one still queued, or handed to the
provider and never confirmed, at a restart, or left queued or unconfirmed by a
session that ended or a Codex resend that failed, goes back to its watch as
`pending`, and the watcher delivers it again. After a session end or a failed
resend it waits on the thread request wake retry's ladder first, and once that
is spent the watch is dismissed with a `wakeIssue` and keeps the result
([standing agents](../specs/standing-agents.md#wake-supervisor)).
Finished workflow phases are not reopened.
The conversation that called `remote_run` owns the job. Deleting or moving it
cancels the commands it still owns and drops their pending notifications; a
watch is deleted with the conversation that receives its completion, and one
with nothing left to deliver is deleted by the request retention sweep 30 days
after it was made.
Archiving cancels only the jobs that have not finished and keeps the result of
every finished one: a finish the cancel's reply reports is recorded on the
watch, and a completion still queued, behind a failed start, goes back to its
watch. The watcher skips an archived conversation's watches, and a completion
it was delivering when the archive came is refused by the queue write before
its watch moves, so a kept result arrives once the conversation is unarchived.
A completion still queued when a Stop or a revert drops the conversation's
queue goes back to its watch too, once the queue is gone, as does one a Stop
or an archive finds handed to the provider and not confirmed, and the watcher
delivers it again, starting the session for it. A copy waits for outstanding
remote work and its notification handoff like the existing
queued/background-work checks; the refusal for an archived conversation that
holds a finished job says to unarchive it to receive the result. A cancel that
cannot reach the destination does not hold the operation: it is owed on the
watch and sent again while the watch stays (below), and a delete, which takes
the watch with it, leaves the command to run there until the owner grace
(`remotejobs.DefaultOwnerGrace`) ends it. An archive or delete from the
sidebar reports it in its cleanup error; a move logs it. Deletion runs it
before provider cleanup and again under the thread
mutation lock, so a concurrent send cannot leave an orphaned command.
Forgetting a computer waits for outstanding jobs, notification handoff and
cancels owed for stopped jobs whose notification was dismissed, which its
refusal counts; reconnect an offline computer and stop its jobs first. Finished jobs held for
archived conversations do not block it: the confirmation states how many
results it discards, and confirming dismisses them. Pairing credentials must
remain available while AO still needs to confirm or cancel its work.

Configuration changes reach live sessions without polling peers or
interrupting a turn (`reconcileRemoteToolsOnWake`). A session that holds the
server refreshes its tool list in place. A Claude session started without it
gains it through `mcp_set_servers`, which names only the servers AO pushed, so
spawn and user servers stay. Turning the conversation's toggle off or losing
its permission removes the pushed server and revokes its URL; losing only the
destination opt-in keeps it, as a spawned server is kept, so running jobs stay
inspectable. A push is made only for the thread's current session, under the
same lock as a session start's registration, so a replaced session never
takes its successor's grant. Codex and Antigravity fix a thread's servers when it starts (a
Codex `config/mcpServer/reload` re-reads the account's `config.toml` and keeps
an unchanged inline server, and ACP has no add), so such a session is
restarted once it is quiet. An agy session that has the server keeps it after
the last opt-in ends, and is restarted without it when the conversation's
toggle is turned off. Losing eligibility empties the tool list at once and
cancels the conversation's parked remote waits; a read-only session's calls
are refused. Claude's background-task threshold variable and the agent guide's
line are spawn-only and follow at the next start. Thread toggles survive
provider-session restarts within the app process; machine opt-ins persist
across app restarts.
Disabling destination agent access blocks new work while preserving owned job
status, cancellation, log reads and artifact retrieval. Revoking the pairing
ends all peer access, and unless a new pairing replaces it the source ends
that computer's jobs
([the end of a pairing](../specs/agent-thread-tools.md#reaching-another-computer));
the destination stops a job left running after the owner grace. A disabled
conversation MCP server blocks its tools.

## Logs and artifacts

Output always goes to disk on the destination. Limits are 4 GiB per job and
20 GiB retained logs, with a 256 MiB free-space floor. The disk log keeps the
newest bytes after reaching its cap. Disk failures/gaps are explicit, and the
process output continues draining so a full disk cannot wedge a training job.
Completed logs expire oldest first when reserving space for new jobs; receipt
identity survives log expiry. Memory remains a bounded 128 KiB inline tail per
active job. SQLite keeps 128 recent inline tails for old-client compatibility.

Command replies include the saved computer name and job label. An `outputHint`
appears only for omitted, discarded or expired output, distinguishing what the
log tools can still recover. Replies default to 8 KiB of output: the newest
bytes in `output` and, when they did not reach the start, up to a quarter of
the budget from the start in `outputHead`. `max_output_bytes: 0` requests
metadata, and the maximum is 128 KiB. `omittedOutputBytes` counts retained
bytes omitted from that reply; `truncated` identifies discarded destination output. New peers
also return `log` metadata with absolute `startOffset`, `totalBytes`, and
`retainedBytes`. Log readers use absolute byte offsets and `nextOffset`;
`offset: -1` reads the tail, including a running job's latest output. Literal
search scans bounded pages and returns bounded match contexts. Follow
`nextOffset` until `done`; it preserves overlap for matches spanning pages.
Expired logs report `expired`, not empty success. `remote_fetch_log` copies a
finished job's whole retained log to a local file through the artifact
transfer below; a running job is refused with `remote_log_running`.

Artifact retrieval accepts one regular file up to 1 GiB relative to the original
job workspace. Internal symlinks work; paths/symlinks escaping that workspace,
FIFOs/devices and directories are refused. Transfers use 256 KiB chunks, reject
changing files, verify a whole-file SHA-256, and remove incomplete local copies.
Completed copies live under the source data directory's `remote-artifacts/`;
the returned path can be inspected with the agent's ordinary local tools.
Copies are retained until explicitly removed. HTML assets are separate files;
use an explicit archive command when a complete directory is needed.

The session-scoped `agent-overflow remote` CLI remains a compatibility entry
point into the same execution/authorization methods. Agents use MCP directly;
they need no repository instructions or knowledge of the CLI.

A phone disconnect does not cancel an accepted job: the source backend, not
the screen driving it, owns the job, and its five-second polls are the lease.
A destination stops a running job that no owner has asked about for an hour,
which covers a source that quit uncleanly or lost its pairing; the receipt
says so. A clean source restart resumes polling within that grace. Status and
cancellation belong to the original source conversation and the paired source
device. A cancel a Stop or an archive sends that the destination does not take
is reported by that Stop or archive and owed on the watch
(`cancel_owed_at`): the source watcher sends it again every 30 seconds, on a
loop apart from its completion checks so an unanswered cancel delays none, until
the destination takes it or holds no such job, and settles it once the job is
owed longer than the hour, by which the destination has stopped it. While a
cancel is owed the watcher neither polls the job nor delivers its completion.
The completion a Stop or an archive dismissed stays dismissed (`stopped_at`):
a status reply already on its way, or a retry of the same request, does not
bring it back, as they do for a start the destination refused and later
proves it accepted. The destination bounds active processes and retained disk output, with
truncation reported explicitly.
After a destination restart, unfinished receipts say interrupted and are never
automatically rerun. A process crash during a log overwrite reports the incomplete log explicitly; the acceptance
receipt survives. Old output can expire while its receipt remains.

## Errors and recovery

Expected refusals carry stable codes and actionable prose across the paired
connection: invalid requests, access/ownership refusals, unavailable projects
or workspaces, missing receipts, occupied command slots, and conflicting IDs.
MCP replies name the operation, the computer and the job, keeping the ids
beside the names so the model can retry with them, as in `Remote status on
Macaroni-air (computer c0ffee11-…) for "Go tests" (request 98312d67-…): …`.
Errors a person reads, on a tray row or from a Stop or log action, carry
only the names: `Could not stop "Go tests" on Macaroni-air: …`. Argument
errors identify the field without echoing its value. Raw internal errors stay
in host logs behind a reference; they are never marked as public failures.

A failed network reply does not establish whether a command ran. Inspect its
original receipt, then retry identical arguments with the same ID if needed.
A call whose request frame was never written (its pairing could not be
loaded, no connection to the destination opened, or the call ended before
its write, `rpcclient.NotSent`) says that nothing was sent, and a start
refused that way releases its fresh watch at once, as a refusal the
destination answers before accepting does. A start retried under an ID
whose watch the same conversation holds, for an attempt the destination did
not refuse, keeps that watch. Any failure of the retry, including a refusal
before it is sent such as agent commands turned off for that computer,
names the request and says the earlier attempt may have run and to check
its status first.
A cancellation reply lost in transit likewise requires status verification.
An older destination may still redact its errors; the source explains that
limitation and preserves the destination's reference instead of guessing why
it refused. Detailed destination errors require updating that destination.

## Maintenance and verification

`internal/remotejobs` owns processes and durable receipts; `attachedbackends`
reuses its existing credential owner and pinned transport. `app_remote_jobs.go`
binds authenticated ownership and workspace resolution. `app_remote_mcp.go`
adapts the same methods to MCP without provider-specific command behavior or
prompt overrides. `threadmcp` owns the shared HTTP guard. `app_remote_watch.go`
coordinates fixed job completion with the existing queue; it owns no provider
state or alternative message placement. `remote_watches` survives history restore
alongside acceptance receipts. The tray projects these records without inventing
provider tool-completion rows in the transcript.

The source-to-destination tests exercise actual pairing, TLS, authorization,
lost-reply retries, opt-out, revocation and discovery with injected job runners.
The browser tests exercise both directions of pairing, identity mismatch and
reloading incomplete pairings. They execute no real provider or GPU workload.
Update admission must count remote jobs, including a completed process whose
result is still awaiting persistence, before treating a destination as idle.

The extended MCP test crosses real HTTP MCP and paired TLS with an injected
runner: scripts, retry identity, full logs, search, artifacts, opt-out and
conversation ownership. The wait tests cover backgrounded replies, single
delivery, interrupts and the log copy; the lifecycle test cancels a real
destination job through delete, archive and move. Watch integration tests use real mocked
Claude/Codex subprocess adapters for queued dispatch, provider echoes and idle
startup. Store tests cover atomic handoff/rollback and history restore. Browser
tests exercise narrow/wide log views; tray lifecycle tests cover lost events,
reconnection, stale replies and listener disposal. These do not prove a particular
GPU driver, real provider account, or physical Windows network is working.
