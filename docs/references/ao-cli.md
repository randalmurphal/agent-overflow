# agent-overflow CLI reference

Shapes and surface for the CLI half of the app binary (D30). The rules and the
reasons behind them live in
[internal/aocli/AGENTS.md](../../internal/aocli/AGENTS.md). Flags are
authoritative in `internal/aocli/usage.go`, printed by `agent-overflow help` and
`agent-overflow <group> --help`.

## Command tree

```
agent-overflow <command>
  serve [--listen|--data-dir|--reset-transport-port]
                                               NOT an aocli command: a boot mode routed by
                                               main's entry dispatch, listed in the root usage
                                               because it is a verb a person types
                                               (docs/architecture/serve-mode.md)
  supervise [same boot flags as serve]         also NOT an aocli command, and deliberately NOT in
                                               the root usage: a service manager starts it, never
                                               a person. It owns the backend as a child and is
                                               what makes a serve host updatable
                                               (docs/architecture/serve-mode.md § The supervisor)
  service install [--listen <host:port>] [--binary <path>]
  service start
  service stop
  service update [--binary <path> | --latest | --version <tag>]
  service uninstall
  service status [--json]                      host commands: manage the machine's service
                                               manager, talk to no app, hold no credential.
                                               status exits 1 when it is not running. Refused on
                                               Windows, where the launcher already supervises its
                                               WSL backend (docs/architecture/serve-mode.md).
                                               install writes ExecStart=<binary> supervise, not
                                               serve; update stages a binary on disk (or, when
                                               run from the installed unit's executable,
                                               downloads and verifies --latest / --version from
                                               the release feed, atomically replacing the
                                               installed supervisor binary or macOS .app bundle)
                                               and restarts the unit, and is the only way to
                                               replace the supervisor itself. --latest is a
                                               no-op (exit 0) when already current or ahead;
                                               use --version to force reinstall or downgrade.
                                               status --json prints one {manager, installed,
                                               enabled, running} record
  pair [--lan|--network lan|tailnet|--class browser|android|desktop|--json|--wait <dur>]
                                               host command: pairs a device with this computer's
                                               running app or service; the six-digit code is
                                               confirmed on stdin. --json emits the invitation,
                                               verification and paired records for SSH setup.
                                               --lan changes only the LAN toggle; --network names
                                               the network the invitation's address is on
  network status [--json|--wait <dur>]
  network tailnet enable|disable [--json|--wait <dur>]
  network lan enable|disable [--json|--wait <dur>]
                                               host command: reads or changes how other devices
                                               reach the running app, through the local control
                                               file. Changes only the named toggle; tailnet
                                               enable waits up to 20s and prints the sign-in
                                               link. The record carries no launch credential
  thread send <thread-id> <text> [--config-root|--wait <dur>]
                                               messages a thread on this computer from a script
                                               outside the app, through the owner's local control
                                               file rather than a session credential; the message
                                               is badged as sent by a script and quoted as data
                                               (docs/specs/standing-agents.md#wake-supervisor)
```

Workflows, runs, campaign memory and remote commands are not CLI commands.
Agents reach them through the `ao-workflow-tools`
([agent-workflow-tools.md](../specs/agent-workflow-tools.md), D77) and
`ao-remote-tools` ([remote-commands.md](../architecture/remote-commands.md))
MCP servers.
