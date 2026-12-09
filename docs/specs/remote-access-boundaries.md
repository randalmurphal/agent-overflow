# Remote Access: Boundaries and Guarantees

Companion to [remote-access.md](./remote-access.md). Produced by a
robustness review of that spec, 2026-08-04.

This doc states what the access model guarantees, what it deliberately
does not, and the specific cases the design has to handle. It is the
reference for reviewing changes that touch listeners, routes, event
channels, or credentials.

## Confirmed defects (2026-08-04; fixed)

The audit found three desktop-webview paths: raw model-authored links could
navigate the app window, and the former same-origin design-file route exposed
unauthenticated HTML and symlink-following file reads. The shared markdown root
cause was fixed on 2026-08-18: links and images now render only after
`transformUrl` approval, while path-shaped links use the nonce-protected
`agent-overflow:open` editor flow. The remaining file-route exposure was removed
with the retired design subsystem on 2026-08-30; the route no longer exists.

The click-time file gate remains `editor.ResolvePath`: existing regular files
open from anywhere, folder opens are refused (`.vscode/` tasks execute on folder
open), and UNC paths plus out-of-workspace scaffolding remain refused.

**Re-verified 2026-08-30** against the first-party markdown renderer
(svelte-streamdown was adopted into `src/` since the original audit).
Both render paths — the component path and the compact fixed-tag HTML
path, a pair `markdown/AGENTS.md` flags as a silent-fork hazard —
share one classifier (`classifyLinkHref` in `render/elements/url.ts`),
and the gate fails closed structurally: `parseUrl` is `new URL()` with
the upstream base parameter deleted, so `/x` and `*` throw rather than
resolve. `//host/x` is the one relative form that resolves, against a
fixed `https:` and never the page origin.

**URL scheme policy (2026-09-18).** A link renders as a live anchor for
any scheme except a deny-list (`render/elements/urlSchemes.ts`:
`javascript`, `vbscript`, `data`, `blob`, `about`, `jar`, the Windows
handlers `ms-msdt`, `search-ms`, `ms-officecmd`, `ms-cxh`,
`ms-cxh-full`, and the app's own `agent-overflow` outside its nonce
prefix). Denied schemes render as a tagged blocked span; schemeless
paths, Windows drive paths and unclaimed `file:` URLs render as an
untagged reference. A click on any anchor goes through the click
delegate (`stores/externalLinks.ts`, `openableExternalURL`) to the
backend opener, which re-validates against the same list
(`internal/externalurl`, `TestDeniedSchemesMatchFrontend` keeps the
copies identical) and refuses `file:` separately because the Windows
shell opener executes a file URL's target. The webview itself never
navigates: the delegate calls `preventDefault` on every openable anchor.
Images accept `http(s)` off the app's own origin (an authored image
never makes the app request itself), `data:image/`, the nonce-prefixed
local image scheme, and the nonce-prefixed forge-attachment scheme, in
Markdown and in embedded HTML alike; a path-shaped
src on a surface with a workspace is rewritten to the local image scheme
during parsing and the bytes come from the thread's machine over the
transport (`GetLocalImage`, route `selected`, `files:read`, then the
ticketed `GET /attachments/image/{contentID}`), so a paired browser sees
them too. A local image has the image menu with Copy Path and Copy
Markdown, which copy the reference as the agent wrote it; Copy Image and
a browser download read the original (`maxWidth` 0), and Save elsewhere
is `SaveLocalImage` on the thread's computer (`attachments:write`). A forge
attachment referenced by PR/MR
content (a GitLab `/uploads/<hex>/` path, a GitHub user-attachment URL,
an `<img>` or `<video>` src, including one inside an HTML wrapper the
sanitizer handles, where the element is emitted without its `src` and
the app hydrates the marker) is fetched by the backend with the user's
`gh`/`glab` login on the computer that owns the pull request and served
once through a single-use ticket, so the page never presents a forge
credential and a private asset renders on a paired browser and the
phone shell. The frontend renders by the kind the backend sniffed from
the bytes, not by what the reference claimed: `file` kinds are never
rendered, only saved to the owning computer, downloaded by the browser
or opened on the forge, and `image/svg+xml` uses a `data:` URL rather
than a blob URL so a navigated-to SVG cannot run script on the app
origin. A forge `image` has the image menu (`stores/imageMenuActions.ts`):
Copy Image rasterises the original to PNG (the bytes the page holds, or
a fetch of the original when it painted a display-size derivative), and the
save row runs the same activation as a file chip, labelled "Open on
GitHub" or "Open on GitLab" where that activation opens the forge page
instead of saving. The element is found by the nonce-gated href it
carries, so forge-written HTML cannot name one.

The same-origin bootstrap credential is closed: as of 2026-08-31
(24486360) it is no longer readable by script.
`sessionStorage['ao:bootstrap-token']` and `window.__AO_BOOTSTRAP__` are
gone with every reader of either; the page holds an HttpOnly cookie its
one-time `?t=` ticket bought at the first `/bootstrap.json`, and the WS
upgrade authenticates via that cookie behind an Origin check that runs
first and is load-bearing on loopback too.
The Android shell's cross-origin paired session is separate: its web
code holds that credential and the device key signs each presentation.

The rest of the render pipeline audited clean and should not be
re-litigated: raw HTML disabled (`renderHtml={false}`), URL schemes
gated by the deny-list above for links and images, path-link prefix carries a
128-bit per-page-load nonce so it cannot be forged from model text,
KaTeX runs with `trust: false`, mermaid runs `securityLevel: 'strict'`
and sanitizes labels with the DOMPurify copy it bundles (we no longer
depend on DOMPurify directly), terminal rendering uses the real xterm parser,
the non-xterm ANSI renderer escapes all five characters and builds class
names from parsed integers, highlight spans are metadata rendered
through the template, no `eval`/`new Function` anywhere, and no
credential in localStorage.

## Also confirmed (2026-08-30)

Found by a follow-up audit of the in-app browser, the `--connect`
stub, and the full listener set, then re-checked on 2026-08-30 against
the tree with design mode removed. Verified in code, reachable today.

**D. The `--connect` client stub serves the upstream credential.**
*Status 2026-08-31: landed (24486360), in the same change that moved
the boot credential out of script reach.* The stub now serves the SPA
shell verbatim — nothing is injected — and keeps the upstream token in
Go, attached as a bearer header where it carries the page's `/ws` to
the upstream through a reverse proxy. The page authenticates to the
stub with the stub's own page cookie, bought with a one-time ticket
like any other boot. The body is kept in its original present tense as
the record: its loopback listener returned the injected
`__AO_BOOTSTRAP__` — token included — on `GET /`, behind a Host guard
and nothing else, so any loopback peer on the machine running
`--connect` could read a working credential for the remote backend.

**E. The browser MCP endpoint authenticates on the path alone.**
*Status 2026-08-30: landed (476f428f). All three checks below are in
place — loopback peer off `r.RemoteAddr`, any `Origin` refused,
`application/json` required — and case 18's row describes shipped
behavior. The body is kept in its original present tense as the record
of what was reachable.*

`MCPServer.handle` checks the HTTP method and an unguessable
per-thread UUID in the path, then decodes the body regardless of
`Content-Type`: no `Origin` or `Sec-Fetch-Site` rejection and no
loopback-peer assertion. The claudetui gateway next door already does
the peer check off `r.RemoteAddr` (`gateway.go:151`), so the pattern
exists in-tree. Two consequences worth stating precisely:

- A `tools/call` POST from a web page is a CORS *simple request* when
  it declares `text/plain`, so no preflight fires. The page cannot
  read the response, but the tool still runs — page evaluation and
  workspace file reads execute on a request the browser never asked
  permission for. Requiring `application/json` alone forces a
  preflight; the `Origin` and peer checks then answer it.
- The path rides the provider CLI's argv, readable from
  `/proc/<pid>/cmdline` by any process of the same user. Same-user is
  already the trust boundary, so this is not a new grant, but it does
  mean the credential is not secret from local software the way an
  in-memory token is.

The grant behind that path is larger than "an auxiliary listener with
no session credential" implies, which is why spec §13's rule is worded
as "declare what capability you carry and how you authenticate".

**Closed by the design-mode removal (2026-08-30).** Three items from
this section no longer have a subject. The same-origin `/design/`
route is gone, so its unauthenticated read, its symlink following and
its directory listings go with it. The design MCP listener is gone,
halving the endpoint-authentication item above. And the two Chrome
launchers can no longer disagree on sandbox posture, because
`internal/screenshot` is gone and `internal/browser` — the strict one,
which refuses `--no-sandbox` and comments that failing to launch is
the better outcome — is the only launcher left.

**Not a defect, checked and cleared.** The in-app browser reaching
loopback URLs is correct: that is what it exists for, and it is a
browser. It cannot obtain a session credential by doing so —
`/bootstrap.json` answers only a request carrying the page cookie or a
one-time ticket it was never handed, and the managed Chrome runs an
ephemeral profile with no access to the webview's cookie jar. The
companion pane is pixels only (screencast JPEGs
into an `<img>`, no DOM crossing). The one thing it *could* reach was
`/design/`, and that route is gone. Likewise the browser MCP listener
cannot start lazily: its URL rides provider argv at spawn, so it must
exist before the first tool call.

## What a session credential represents

A session carrying execute-tier scopes can start provider processes, run
PTYs, and execute git on the owner's machine, and a thread in
`full-access` mode runs tool calls without prompting. So an
execute-tier credential is equivalent to a shell on that machine. Every
decision in the spec follows from treating it that way.

## What the model guarantees

- Reaching the RPC surface requires a credential the owner issued.
- A credential that leaks does not become permanent access: refresh
  rotates, reuse is detected, and revocation reaches live connections.
- A credential cannot be presented more weakly than it was issued.
  Binding travels with the credential, not the socket, so a softer
  listener cannot be used to downgrade it.
- A single leaked artifact is never sufficient on its own: pairing links
  need the device key, tickets are single-use and key-bound, and the
  step-up set needs a fresh proof.
- Every privileged action is attributable to a device.

## What the model does not guarantee

The session rows and the signing key live on the same machine, under the
same user, as the processes a session can start. Once something reaches
execute-tier capability locally, it can mint its own credentials and
rewrite any on-machine record. **The access model's value is entirely in
gating what happens before that point, plus off-machine
accountability.**

Two consequences: do not spend design effort on controls that an
execute-tier holder can simply bypass, and treat the audit record as
useful mainly (a) off the machine and (b) as tamper-evident rather than
tamper-proof.

## Cases the design must handle

| # | Case | How the design handles it |
|---|---|---|
| 1 | A pairing link is seen by someone else: pasted into a chat, photographed, or read by a page that renders the fragment | The redeeming device's key thumbprint is part of the exchange, plus an owner-confirmed verification number. The link alone does nothing. |
| 2 | Someone else redeems the link first | The verification number must match the device the owner is looking at, so a silent redemption fails confirmation. |
| 3 | A token is copied out of a browser or a phone's storage | Execute tier requires `binding ≥ device-bound`; refresh is key-bound and rotating, so the copy either cannot renew or trips reuse detection and revokes the family. |
| 4 | A key-bound token is presented as a plain bearer on a softer listener | Binding is a session attribute enforced on every listener, including loopback. |
| 5 | A ticket leaks from a URL via proxy logs, an intermediary, or browser internals | Tickets are single-use, consumed at upgrade, and redemption requires a key proof; connections re-validate liveness and cap their lifetime. |
| 6 | The owner revokes a device that currently holds a live WebSocket | Revocation force-closes matching connections and invalidates the in-memory session synchronously; no RPC authorizes from state cached at upgrade. |
| 7 | A session is used to re-point provider traffic (`ANTHROPIC_BASE_URL`) or to register a stdio MCP server that runs a chosen binary | Both are in the step-up set: fresh proof per call, never an ambient scope. |
| 8 | A session is used to install a replacement binary via self-update | Download/apply are `scope: host`; remote trigger needs step-up plus artifact signature verification, behind a rollback watchdog. |
| 9 | Repeated guessing against `/auth/token` or the ticket endpoint | Secrets are 256 random bits, so no achievable rate makes guessing plausible; what is bounded is WORK, by a per-peer token bucket on the auth family (`internal/transport/ratelimit.go`), shared across listeners. There is no token- or account-keyed counter. |
| 10 | A web page uses DNS rebinding to address the loopback listener | Strict Host allow-list and Origin checks on `/ws` and the auth endpoints, rebound Hosts rejected. `Sec-Fetch-Site` is not consulted: the Host guard is the mechanism, and `Sec-Fetch-Site` would be a hint from the same untrusted agent. |
| 11 | Something on the Windows side reaches the WSL launcher relay port and inherits webview trust | The relay forwards the webview's actual `loopback-only` credential; apparent loopback origin stops being a trust basis. Relay listener binds `127.0.0.1`. |
| 12 | A peer backend performs bulk retrieval across every enrolled thread | Sensitive content classes withheld or redacted by default with explicit opt-in; peer reads rate-limited and audited per peer; enrollment documented as one-way disclosure. |
| 13 | A client claims scopes it was not granted | The client capability object is UI-only; the server re-checks every RPC against the authenticated session. |
| 14 | On-machine records are altered to hide activity | Audit is an `O_APPEND` hash-chained file with no wire mutation path, mirrored off-machine. Evident, not prevented. See the section above. |
| 15 | A revoked or lost device still holds its synced replica | Revocation cuts access, not past disclosure. The current shell's biometric gate protects opening the UI; native key storage and app-level replica encryption remain deferred. Assume synced content is readable to whoever controls the device. See [mobile/AGENTS.md § Deferred](../../mobile/AGENTS.md#deferred). |
| 16 | A paired backend serves a modified phone bundle | The backend is trusted to supply executable web code. HTTPS and per-file hashes protect transport and integrity; there is no independent web-bundle release signature. APK signing protects native installation/update continuity, not these web updates. Pair only backends trusted with the shell's other credentials too. See `remote-access.md` §9, Bundle sync. |
| 17 | A page loaded in the in-app browser addresses the app's own loopback ports | Reaching a port is not reaching content: `/bootstrap.json` needs the server token, the managed Chrome runs an ephemeral profile that cannot read the webview's storage, and no route serves agent-authored bytes at the SPA origin. Navigation itself stays unrestricted, because a browser that refuses addresses is not a browser. |
| 18 | A local process or a web page reads or guesses an auxiliary listener's path credential | The listener re-checks that the peer is loopback, requires `application/json` so a cross-origin POST must preflight, and rejects any `Origin`. Holding the URL is not sufficient by itself. Same-user local software remains inside the trust boundary by construction (see the section above). |

## Claims we deliberately do not make

- **Non-extractable WebCrypto keys do not contain script running in the
  page.** In-page script can call the signing API or simply issue RPCs
  on the live session while the tab is open. Non-extractability bounds
  *reuse after the page closes*, nothing more. The real mitigations are
  CSP, not having injectable content, and keeping execute-tier scopes
  off browser sessions where the owner chooses to narrow them.
- **Fragment placement of pairing tokens** prevents logging and Referer
  leakage. It is not what makes pairing safe. The device key is.
- **The 404 / low-fingerprint posture** is cheap defense-in-depth, not a
  control; timing and behavioral characteristics still identify the
  service.
- **Rate limits** bound repeated guessing only. They do nothing about a
  link that was seen by someone else, which is the realistic pairing
  concern.

## Review posture for future changes

- Adding a bound method: the generator forces a scope declaration.
  Choosing an execute-tier scope means accepting that a leaked
  credential of that class can perform the action remotely. Say so in
  the commit message.
- Adding a listener: declare its binding class and what it accepts. A
  listener that accepts weaker presentations than an existing one
  reintroduces the downgrade closed in case 4.
- Adding a route or event channel: declare tier, scope, and content-type
  posture. Unclassified means unbuilt (spec §13).
- Adding a settings key: pick its tier. Host tier reconfigures the
  backend and needs step-up.
- Widening a peer or viewer scope: re-read the disclosure note in spec
  §11 first. Sharing is one-way and cannot be undone.
