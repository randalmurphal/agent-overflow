# Generated HTML previews

Click an HTML link to view a page served by the computer that owns the
conversation. A full desktop viewing a carried thread opens its own native
pane. A connected browser or phone opens the page on a user gesture. The desktop and compact layouts use the same path-link
parser and click handler. Source files keep their editor behavior on the host;
on a remote frontend, only HTML paths become actionable. A host advertises
`preview.files.v1`; older hosts keep the existing link behavior until updated.

The file is read when requested. Relative scripts, stylesheets and images
resolve under the thread's workspace. When the page names files from the root
(`/assets/app.js`), the root is the folder above it that holds most of them, so a
build opened at `dist/index.html` has `dist`. An explicitly linked file outside
the workspace gets its containing folder as its root. No build or
dev server is needed for a standalone page. A framework app that needs a server
continues using the existing dev-server preview gateway.

For a generated deliverable, write `.evidence/index.html` and its assets in
the workspace and link `[Open preview](.evidence/index.html)`. The preview
root is that workspace's `.evidence` directory. It must be a real directory.
Bundle scripts, styles, fonts and images under that directory. Agent-offered
pages can load same-origin frames and workers. Their network policy blocks
external dependencies. The grant most recently redeemed on a preview origin
sets the policy for subsequent requests to that origin.

## The computer's own browser tabs

A tab in this computer's browser pane loads a workspace's HTML file from its
`file://` address when that shows the page as well. An engine refuses a
`file://` page its module scripts and looks for `/app.js` at the filesystem
root, so a page whose tags name either is served over loopback instead
(`filepreview.OpenTab`, `internal/browser/served_files.go`). Its root is the
folder above, or for a page that names nothing from the root, the nearest one
its relative addresses stay in, or the whole of `.evidence`. A page that only calls `fetch` from an inline
script is not recognized and loads from its file.

The tab shows and saves the file's own address, so it reopens after a restart,
and Show in folder, reopening a closed tab and offers to other devices work on
the file. The browser's file authorization runs first in every case, and a file
outside the workspace always loads from its own address.

A page the person opens may load from the network. A page an agent opens works the
same way but loads only from its own site, as an agent's offer does on another
device, until the person opens it from a link or the address bar. The server
closes with the last tab that holds it. Workspaces can share a cookie jar, so a
page may navigate only to its own workspace's sites.

## Serving and authorization

`MintFilePreviewURL` requires `preview:open`, and the frontend pins the call to
the link's computer before awaiting it. It refuses missing/offline computers and
discards a response if that connection was forgotten and replaced during the
call. Filesystem paths are never used to infer a different owner.

The manager in `internal/filepreview` gives each directory its own transport
preview gateway at a separate port. It shares the existing one-minute single-use
ticket exchange, twelve-hour browser grants, per-request session revocation and
held-connection checks. App credentials never appear in the URL or document.
The page runs outside the app origin and cannot access app localStorage or its
native bridge. HttpOnly app cookies sharing the hostname remain protected by the
app's exact-origin gates; origin isolation alone does not isolate cookies.

On-host callers use a literal `127.0.0.1` HTTP listener and need no networking
setup. Host presence comes from transport's kernel-derived caller proof; it is
not a user-supplied option. Remote callers use the same TLS sources as dev-server
previews, preferring tailnet HTTPS over LAN.

For paired previews the desktop viewer spends the ticket over the
computer's own HTTPS route before opening a tab. AO's embedded tailnet
can resolve MagicDNS names even when the system browser cannot. DNS routes
use ordinary certificate verification and LAN IP routes require the paired
certificate. The transport accepts only the selected preview port.
The native tab receives a separate single-use
ticket for a loopback gateway. It displays the loopback address. The gateway
keeps the remote grant and server cookies in memory, forwards WebSocket
upgrades and preserves the owner's content security policy. Server cookies
travel with requests. Scripts cannot read or change them through `document.cookie`.
Apps that read a CSRF token from a cookie need another way to pass it.
Duplicated tabs share the gateway until the last tab leaves. Removing the
pairing ends access. No certificate is installed.

An external browser on a phone or another computer still needs browser
trust for the address it opens. Tailnet HTTPS works without installing a
private LAN certificate.

The filesystem handler uses `os.Root` for race-resistant containment, refuses
hidden paths, links that lead to one or out of the served folder, and
non-regular files, never lists directories, and serves only GET/HEAD.
`Cross-Origin-Resource-Policy` and `frame-ancestors` keep pages of another
origin from embedding the files. Responses stream through `http.ServeContent` with range support,
`no-store`, `nosniff`, and no referrer. Generated code may execute at this preview
origin, but service-worker script requests are refused so workers cannot persist
across directory/port reuse. This is a page preview, not a persistent PWA host.

## Lifetime

At most sixteen directory gateways remain open per backend; opening another
retires the least recently opened. Reopen an old link to create a fresh preview.
Each new gateway has a fresh grant book, so a cookie for a retired directory
cannot authorize a new one even when the same port is allocated again.

Disconnecting the app does not close browser previews. Revoking the device ends
its access; changing LAN/tailnet sharing closes network previews; local pages
remain usable. Restarting the backend closes all previews, and opening the link
again creates a new one. The manager owns no transcripts or provider state.

## Validation

`internal/filepreview` covers containment, hidden files, non-regular files,
streaming ranges, URL escaping, unauthenticated requests, remote cleartext
refusal, shutdown and directory bounds. App tests exercise authenticated locality
and sharing-policy retirement. The desktop/compact file-preview browser flow
opens generated HTML through real pairing, executes scripts and CSS, verifies
reload and service-worker refusal, changes sharing and revokes the device.
