# internal/sshsetup

Desktop SSH setup/control is a bounded console session, not an agent scheduler.
Use OpenSSH configuration, agent authentication and known-host checks. Never
turn off host-key verification, forward agents, share an SSH control
connection, inject passwords, run sudo, or log pairing records.
Requests name a host/config alias and one executable. Remote commands are a
closed set of one-line `sh -c` scripts whose inputs are positional arguments,
never evaluated; `script_test.go` runs them under every login shell present.
The dialog's alias suggestions (`ConfigHosts`) read only `Host` patterns a
`Request` accepts from the user's own ~/.ssh/config, never another keyword,
a `Match` block or `ssh -F`; tests and harness boots inject the home.

A setup probes before it changes anything, and acts only on what the probe
found and the person agreed to. The probe runs only the executable's `help`
(an older release boots its desktop for an unknown verb) and reports small
typed states; a file that exists but cannot run is never `missing`. Installs stream an artifact the
initiating computer verified (`Release`) and publish it without replacing.

This package owns the pairing ceremony's comparison: it redeems through the
injected `Attacher` and compares the console's number with the redemption's.
It confirms on its own only when the invitation's endpoint is authenticated
(`deviceclient.Link.Authenticated`), decided before redemption; otherwise the
person confirms. Connected means the remote reported the pairing and the
attachment is active. Attach never pairs over a computer already paired
(`ErrAlreadyConnected`). Waiting and abandoning name the attachment's session,
never a later pairing with the computer. A setup that ends before sending the
number stops its console by closing stdin, so the console withdraws its
invitation, and only then abandons, which forgets the pairing only once the
far computer says it is gone. Once the number is sent nothing here abandons
it.

The runner is injected and the OS runner refuses execution inside a test binary,
as does the release feed. At most four setups exist; output lines and retained
errors are bounded, and every retained diagnostic is scrubbed of URLs and
credentials (`secret.ScrubText`). Goroutines are members of the manager's `workgroup`, which `Close`
joins. Closing or timing out a setup closes stdin and its local SSH process
group, while the separately installed remote service keeps running. App methods
are host-scoped and home-routed.
