package aocli

import (
	"strings"

	"agent-overflow/internal/buildvariant"
)

// Every usage string the binary prints. They live together so the command tree
// is readable in one place, and so adding a subcommand without documenting it is
// an obvious omission rather than a hidden one.

// rootUsage is the root help text. A build without remote access
// (internal/buildvariant) omits the host commands, which it refuses.
var rootUsage = rootUsageFor(buildvariant.RemoteAccess)

func rootUsageFor(remoteAccess bool) string {
	var b strings.Builder
	b.WriteString(rootUsageHead)
	if remoteAccess {
		b.WriteString(rootUsageHostCommands)
	}
	b.WriteString(rootUsageLocalCommands)
	b.WriteString(rootUsageFooter)
	return b.String()
}

const rootUsageHead = `Usage: agent-overflow <command> [options]

`

const rootUsageHostCommands = `Host commands (run on the machine the backend lives on):
  serve              Run the backend with no window, for access from elsewhere
  service install    Run that backend at login, and keep it running
  service start      Start an installed backend without a window
  service stop       Stop it while keeping the service installed
  pair --lan         Connect a device to the running backend
  network status     Report how other devices reach the running backend
  network tailnet enable|disable
                     Join or leave your tailnet without a browser here
  network lan enable|disable
                     Allow or refuse connections from the local network
  service uninstall  Stop it and remove the service
  service status     Report what the service manager says about it

`

const rootUsageLocalCommands = `Local commands (run on the computer the thread is on, beside its running app):
  thread send        Message a thread from a script, as data rather than as you

`

const rootUsageFooter = `Exit codes: 0 success, 1 the asked-about thing said no (a service that is not
running), 2 error.

Put --config-root after the subcommand ("thread send --config-root ..."): the
app binary routes to these commands by their leading verb, so an invocation that
starts with a flag never reaches them.

Workflow runs, definitions, campaign memory and remote commands are not CLI
commands: agent sessions reach them through the ao-workflow-tools and
ao-remote-tools MCP servers.
`

const serviceUsage = `Usage: agent-overflow service <command> [options]

Commands:
  install    Run the backend at login, and keep it running
  start      Start an installed backend without opening a window
  stop       Stop the backend and keep its service installed
  update     Update the installed service from disk or a published release
  uninstall  Stop it and remove the service
  status     Report what the service manager says about it

Manages a per-user background service: a systemd user unit on Linux, a launchd
LaunchAgent on macOS. On Windows the launcher already supervises its own
backend inside WSL; install the service inside the WSL distribution instead.

Pair a device while the service runs with "agent-overflow pair --lan".
No desktop window or service restart is required.
`

const serviceInstallUsage = `Usage: agent-overflow service install [options]

Options:
  --binary <path>       the agent-overflow binary the service starts
                        (defaults to this one)
  --listen <host:port>  bind address to pass to serve

Writes the unit file and tells the service manager to run it from now on.
Running it again replaces what is installed.

--binary defaults to the running binary's own resolved path. Name a path
instead when the file you actually maintain is somewhere else — a symlink you
replace on upgrade, for one, since the default resolves through it and would
pin the service to today's target.

--listen is rarely what you want. It overrides the saved network settings on
every start, so Settings -> Network can no longer move the backend: the setting
changes, the flag wins, and nothing says why. Set the bind toggle and the port
in Settings -> Network instead, and keep this for a host where the address must
be fixed outside the app.
`

const serviceUpdateUsage = `Usage: agent-overflow service update [options]

Options:
  --binary <path>    the binary on disk to install as the new version
                     (defaults to this one when no other mode is set)
  --latest           download and install the newest published release
  --version <tag>    download and install a specific release tag
                     (e.g. v0.1.0 or 0.1.0)

--binary, --latest, and --version are mutually exclusive.

Installs a new backend version into the service, with the service stopped.

This is the local update path, for the operator standing at the machine. With
--latest or --version it confirms the service is installed and starts this
executable, downloads the release artifact matching this build (headless Linux,
desktop Linux, or macOS .app bundle), verifies its SHA-256 against SHASUMS256,
runs preflight on the downloaded binary before stopping the service, atomically
replaces the installed supervisor binary or macOS .app bundle, stages the
version directory, updates service state, and starts the service again.
--latest exits 0 without downloading or restarting when the service is already
on or ahead of the newest published release; use --version <tag> to force a
reinstall, supervisor replacement, or explicit downgrade.

Without --latest or --version it preflights the local binary (or --binary),
stops the service, copies it into its own immutable version directory under the
config root, selects it, and starts the service again. There is no trial and no
automatic rollback, because you are here: those exist for an update triggered
from somewhere you cannot reach the machine from.

It is also how you replace the SUPERVISOR — the stable process the service
manager starts, which is what runs and updates the backend. Replacing the file
on disk and restarting the service does not do that on its own: the supervisor
selects whichever version its durable state names, which is what keeps a
committed update committed across a restart. Run --latest, --version, or
replace the file and run this.
`

const serviceUninstallUsage = `Usage: agent-overflow service uninstall

Stops the service and removes its unit file. Nothing else is touched: the
config root, the history and the paired devices are all still there, and
installing again picks them back up.
`

const serviceStatusUsage = `Usage: agent-overflow service status [--json]

Reports whether the service manager knows about the backend, whether it starts
on its own, and whether it is up. Exits 1 when it is not running, so it reads
in a shell conditional. --json prints one {manager, installed, enabled,
running} record with the same exit codes.
`

const threadUsage = `Usage: agent-overflow thread send [--wait 30s] <thread-id> <text>

Queue a message to a thread on this computer, for a script that is not an
Agent Overflow session. The thread reads it as data, never as you speaking,
badged as an outside send and capped at 64 KiB with the dropped bytes stated;
a thread with no running session starts one. It returns once the message is
queued, and prints its send id; a session that then fails to start says so
in the thread. The app must be running here.
--wait waits for a starting backend (at most 2m).
`

const pairUsage = `Usage: agent-overflow pair [--lan] [--network lan|tailnet] [--class browser|android|desktop] [--json] [--wait 30s]

Pair a device with this computer's running app or background service.
Compare the number on both devices, then enter the six digits here.
--wait waits for a starting backend (at most 2m).
--lan enables access on the local network, as "agent-overflow network lan
enable" does. Other network settings are unchanged.
--network names the network the invitation's address is on, rather than the
one the backend prefers.
--json emits invitation, verification, and paired records for SSH setup;
confirmation is still required on stdin. No launch credential is printed.
`

const networkUsage = `Usage: agent-overflow network status [--json] [--wait 30s]
       agent-overflow network tailnet enable|disable [--json] [--wait 30s]
       agent-overflow network lan enable|disable [--json] [--wait 30s]

Reads or changes how other devices reach this computer's running app or
background service. It changes only the toggle it names; the port, domain and
certificate settings are unchanged. It works from a terminal on this computer,
including over SSH, where Settings -> Network may need a passkey this
connection cannot provide.

tailnet enable waits up to 20s for the node to start and prints the sign-in
link when the tailnet still needs your approval. Open it on any device.
lan enable listens on the local network in cleartext HTTP; prefer the tailnet
on a network you do not trust.
--json prints one status record. No launch credential is printed.
--wait waits for a starting backend (at most 2m).
`
