# internal/externalurl

Opens user-visible links in the host operating system's registered handler:
the browser for `http(s)`, the mail client for `mailto:`, an editor for
`vscode://`, and so on.

## Contract

- Validate URLs here before the backend opens them. Frontend checks are UX
  only and must not be treated as authorization.
- `Validate` accepts `http(s)` with a host and any other scheme
  `SchemeOpenable` admits: everything except the deny-list in `schemes.go`,
  `file:`, and one-letter schemes (Windows drive paths). The deny-list is
  script and document URLs the host browser would evaluate, Windows protocol
  handlers with remote-code-execution history, and the app's own scheme.
  `file:` is refused because the Windows shell opener executes the target;
  files open through `internal/editor.ResolvePath`. The frontend renders
  links from the same list (`markdown/render/elements/urlSchemes.ts`) and
  `TestDeniedSchemesMatchFrontend` fails when the two differ; change both.
  The opener never sees a shell, so a URL cannot become an argument to the
  handler beyond what that handler parses from the URL itself.
- Do not invoke a shell. Build commands as argv slices so URLs cannot become
  shell syntax.
- WSL opens through Windows interop because the visible desktop is Windows.
  Native Linux uses desktop opener commands in fallback order.
- `ErrNoOpener` is the typed answer when no platform opener is installed. It is
  returned when every platform candidate is absent from PATH (or the platform
  names none), and it is `errors.Is`-able because a caller can have somewhere
  else to put the link: the provider login flow degrades a headless host's
  browser method to showing the URL rather than discarding it
  (`internal/provideraccountapp/loginsession.go`). A candidate that WAS on
  PATH and failed to start is not this sentinel: an opener
  exists, so degrading would be wrong.
- The opener inherits our environment minus the AppImage launch artifacts
  (`appimage.ScrubInherited` in `startCommand`; nil on every other launch
  shape, so `exec.Cmd` inherits directly). The browser it hands the URL to
  outlives Agent Overflow, and a mount-local `LD_LIBRARY_PATH` /
  `XDG_DATA_DIRS` points at a squashfs that is gone once we exit.

## Frontend entry points

Every UI path that opens a URL goes through `stores/externalLinks.ts`
(`handleExternalURL`), which picks the `OpenExternalURL` binding or
`window.open` by run mode. There is no second wrapper. Current callers:

- the document-level anchor click delegate (`installExternalLinkDelegate`),
- the terminal's xterm link provider (`WebLinksAddon` is constructed WITH a
  handler in `components/terminal/terminalXterm.ts`; its default handler
  calls `window.open` directly and would bypass the WSL → Windows bridge),
- `components/chat/DevServerChip.svelte`, the "open in browser" chip on a
  command row that announced a loopback dev server.

`loopbackDevServerURL` in the same module narrows a URL to the dev-server
subset (localhost / 127.0.0.0-8 / `[::1]`). Wildcard bind addresses are
rejected there on purpose: triage rewrites `0.0.0.0` and `::` to
`localhost` before the URL ever reaches the UI, because a browser cannot
navigate to the raw form.

## Testing

- Validation changes need rejection tests for malformed, hostless, relative,
  and unsupported-scheme inputs.
- Platform command selection should stay deterministic through injected lookup
  and start functions. Do not let unit tests depend on the developer machine's
  installed browser opener.
