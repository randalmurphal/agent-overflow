# components/composer/

`ComposerInputSurface.svelte` is the shared editing core used by the thread
composer and `chat/UserMessageEditor.svelte`. Hosts own send behavior and
surrounding chrome; the shared surface owns text editing, selection, attachments,
mentions, slash commands, and keyboard behavior.

## Shared surface

- Add editing behavior to `ComposerInputSurface`, not separately to its hosts.
- Keep host callbacks explicit. Message editing must not inherit thread-send
  effects such as queueing, model selection, or follow changes.
- Preserve selection and composition behavior across controlled-value updates.
  Test IME and multiline edits when changing input events.
- Mention and slash menus are caret-owned popovers anchored on the input in
  both layouts.

## Attachments and sending

An attachment is either a persisted backend attachment or a pending local
upload. Keep the distinction explicit until upload succeeds. Removing,
retrying, or changing computer must invalidate stale upload completions.

Build every send with `utils/sendOptions.ts#buildSendOptions`. Create the
idempotency identity once and reuse it across uncertain transport outcomes.
Connection loss does not prove rejection, so keep an uncertain send retryable
with the same identity.

All send entry points use the same readiness predicate. Keyboard submit, the
Send button, queued sends, and accessibility actions must agree about empty
content, pending uploads, provider readiness, and active operations. Compact
Return inserts a newline; the Send button submits.

## Shell mode

A draft whose first character is `!`, and that holds no command output, is
a shell command: Send runs it through `stores/shellCommands.svelte.ts`
instead of sending it, and only the text is consumed. The composer decides
the mode and passes `shellPrefix` to the surface, which accents the `!`,
sets the text in monospace and keeps slash and mention completion closed.
Send runs the command that was in the box when it was pressed: capture it
before the send path's first await. A draft that
holds a command's output (a message taken back) is a message again, so it
is resent and never rerun. `ShellRunCard.svelte` shows the running command
above the composer, with a field to answer a prompt the command leaves open
on its terminal. That field's text is often a password: it goes only to
`answerShellCommand`, never to the draft, a store, an error message or a
log, and it is cleared before the call awaits. Keyboard submit and the
button share `deriveComposerSendState`'s `shell` input. The contract is in
[composer shell commands](../../../../../docs/specs/composer-shell-commands.md).

## Toolbar and background work

Composer controls register with the shared picker registry so keyboard commands
(`composer.picker.options`, `composer.picker.model`, `composer.picker.effort`,
`composer.picker.access`, `composer.picker.branch`) and visible triggers invoke
the same handlers. Thread-level options (Mode, Access, MCP, Plan sidebar) live
behind the icon-only `ThreadOptionsMenu` trigger with non-text status icons for
non-default Plan mode or restricted Access; Model, Effort, Fast mode, and
Context window share the combined `ModelProviderMenu` trigger and popover. The
density ladder in `composerToolbarDensity.ts` (`full`, `compact`, `tight`)
keeps the right-clustered options, model/effort, dictation, and Send controls
on one line; only the model label ellipsizes at `tight`.

Remote jobs use the shared background tray and retain their owning computer.
Closing or navigating the composer must not redirect a completion to the newly
focused pane. The thread's loops, watches and reminders are tray rows too
(`activityRailWakes.svelte.ts`, `WakeTrayRow.svelte`), as are the workflow
runs it started bound to itself (`activityRailWorkflows.svelte.ts`,
`WorkflowRunTrayRow.svelte`), all counted in the toggle with the other
background work through the host's single `tray` summary. A run row opens
the Workflows pane beside the thread, outside the sweep.

The threads a thread is waiting on, and the agent messages queued for it,
are the rail's Agents segment (`activityRailAgents.svelte.ts`,
`ActivityRailAgentsBody.svelte`), apart from Background: Background's Stop
All never touches it, and its own Stop cascades through the backend
([Agents segment](../../../../../docs/specs/standing-agents.md#agents-segment)).
Its Past list (`activityRailAgentsPast.svelte.ts`) holds only the count
while collapsed and its pages only while expanded; the agents controller
owns the cues that read it again.

Use the stepped working indicator. Do not add a continuously animated spinner.

The workspace strip resolves from the pane's `WorkspaceRef` and mounts only in
the desktop layout: machine, branch, worktree, and `ComposerTelemetry` (rate
limits, context meter, and `UsageChip`, configured by the device composer meter
settings). The project is the chat header's crumb before the title. Under
compact the chat header's facts line (`chat/ChatHeaderFactsLine.svelte`) mounts
the same pickers trigger-less behind its own segments, and the compact context
ring plus `UsageChip` sit at the right end of the activity rail (with 5h/7d rate
limits inside `UsageChip`'s tap popover so active working/todos/background/agents
segments never crowd). `activityRailHost.svelte.ts` owns the rail's visibility, and
`densityLadder.ts` owns the measured density ladders of the toolbar and the
rail; keep every rung a single line and never clip controls or telemetry.
