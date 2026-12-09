# Routes to a connected computer

Implementation contract for route selection in
[connected-computers.md](../specs/connected-computers.md). Go carriers and native
Android share this policy; older hosts and APKs keep their original endpoint.
The offline computer controls also support verified address repair.

A computer's backend ID names its projects, threads, settings and device session.
An endpoint is only a way to reach that computer. Selecting a different endpoint
must never create another sidebar computer, pair another device, clear a replica,
change a thread's owner, or mint a different request ID.

## Trust and discovery

A reachable, trusted backend advertises its available endpoints in its bootstrap
manifest and every authenticated WebSocket hello. Advertisements contain normalized HTTPS origins and, for its private
listener, the self-signed certificate fingerprint. They contain no page ticket,
credential, refresh secret, or device proof. LAN addresses are advertised only
when the main listener accepts LAN connections; tailnet HTTPS is advertised only
when that listener is available. Never publish the backend's loopback address as
a route for other computers.

The client keeps a bounded set per computer. The original paired endpoint is a
route too. New addresses learned through a trusted connection remain candidates
until a credential-free health request verifies BOTH their TLS trust and backend
ID. An address alone, including a familiar private IP, never buys a credential.
Health requests reject redirects and are bounded in time and response size.

A host without route advertisements keeps working through its paired endpoint.
Missing advertisements from an older build must not erase already trusted
addresses. A changed certificate is not accepted through the failed route; it
requires another trusted route or explicit renewed trust from the owner.

A manual address repair uses the same verification before persisting or dialing
with credentials. It must preserve the existing pairing. Address changes cannot
be discovered from a completely unreachable host without a discovery mechanism
or another working route; never disguise that case as a revoked device.

`RepairCandidates` and its TS counterpart reuse a saved private certificate pin
at a newly entered address, or WebPKI for the same saved hostname at a different
port. They do not trust a new public domain solely because its health response
claims a known backend ID. A replacement pin advertised for the original origin
supersedes its old pin during repair too. Recheck current trust and the pairing
after verification, then persist before reporting success. No health request
presents a credential, and no repair changes the original pairing endpoint.

## Learning changes while connected

`computer-routes.v1` adds an empty `computer-routes:changed` invalidation at
the session floor. After listener rebinding, tailnet status/listener changes,
domain certificate publication or Windows relay changes, the app compares its
current usable routes with its last publication and emits only when they differ.
It releases network-state locks before publishing. Existing lifecycle backstops
can also observe LAN address changes; no new polling loop is added.

Connected clients coalesce invalidations and replay recovery into an authenticated
bootstrap refresh without reconnecting a healthy socket. Empty events cannot
replay obsolete addresses or certificate pins over newer trust. Bootstrap is
already the shared learning boundary: native clients persist their route metadata,
and desktop/`--connect` proxies call the Go credential owner's bootstrap observer.
Go computer RPC clients also observe the verified hello snapshot on each new
connection, including ordinary pairings without personal-group membership.

If a listener move has already retired the old HTTP address, the surviving
socket can answer `GetComputerRoutes`. Native clients learn that snapshot through
their existing session-bound observer. Desktop clients verify its candidate
endpoints using the existing address-repair rule and then refetch bootstrap.
That fallback does not authorize a new certificate or public hostname outside
saved trust; a completely unreachable host or simultaneous untrusted replacement
still needs another working trusted route or a fresh pairing.
The Windows relay closes forwarded streams when its actual target/port changes;
that case has no surviving socket. Without another remembered route, use verified
address repair. Enabling Tailscale alone does not change its target and must keep
the existing Windows LAN relay intact.

## Selection and failure

Keep the last working route while it works. Do not poll healthy computers or
switch a live socket just because another route becomes available. After a
connection failure, coalesce the computer's next selection attempt. Candidate
health checks may race with bounded concurrency and an overall deadline; cancel
losers and keep only the successful route. This work is independent per computer.

Each computer retains at most four advertised alternatives plus its original
pairing address. A selection has a 20-second deadline and a short retry floor;
health bodies are capped at 64 KiB. Native checks also share eight bridge slots
and a queue capped at 32, so simultaneous reconnects leave room for app traffic.
The deadline allows DNS and a cold VPN path to establish; the first verified
alternative still wins immediately. The just-failed route, verified, is the
fallback, answered once the other candidates settle or a one-second grace
passes — dead candidates hanging toward the deadline never hold back the one
verified route that works. A shorter health deadline than ordinary
connection establishment can reject a reachable route on every retry.
The last-working address is a hint that must be verified again after reopening.

Selection is separate from the request. A request that might have crossed the
wire is never automatically replayed on another route. A failed request reports
its outcome through the existing transport; the next connection selects a route
and presents fresh proofs/tickets. Recoverable renewal retries the SAME saved
operation on the newly verified route. Command execution, message sending and
transfer acceptance retain their existing durable request identities and outcome
recovery contracts. Route changes do not authorize retrying an arbitrary RPC.

When replacing an origin in a WHATWG URL, assign its port explicitly as well
as its host. Assigning `host` alone retains the previous explicit port when the
new origin uses the default; LAN-to-tailnet would probe 443 but dial the LAN port.
The production bootstrap/authentication/socket composition test covers both
legacy HOME and per-computer pairings with distinct ports.

Every HTTP operation and socket upgrade takes one route snapshot. Its URL and
TLS verifier come from that same snapshot. Concurrent switching cannot combine
one address with another address's pin, or send a credential to the computer
previously assigned a reused LAN address. Route-selection health checks never
call credential renewal or acquire a profile transaction around network work.

## Frontend and platform boundaries

Native Android has a stable app origin and its own verified HTTP/socket bridge;
its per-computer credential, endpoints and certificate trust remain together.
Its route metadata is stored separately from credential renewal records, bound
to the pairing generation; writing an address can never overwrite a pending
refresh. Feature detection asks the APK's Network capability rather than guessing
from a bundle version. TLS work stays native; connection policy stays in TS.
Desktop and `--connect` carriers present a stable frontend origin and select the
remote route behind their existing HTTP/WebSocket transport boundary. Keep
route selection out of components and provider code.

An ordinary browser page is scoped to its serving origin by storage and browser
security policy. It cannot silently carry its origin-bound credentials to a new
origin. Do not weaken CSP, put credentials in navigation URLs, or confuse a page
navigation with native/desktop route selection. Browser access keeps its existing
same-origin behavior; the installed clients provide independent route selection.

Each row in Settings → Devices → Computers represents one computer
(`ComputerRow.svelte`). Collapsed, it shows the computer's status and version,
and offers Check now only while the computer is offline. Expanded, its connection
details (`ComputerConnection.svelte`) list every known route with its kind
(tailnet, LAN or other address), the route in use and the last check of each,
and the row allows a verified address repair. An offline computer's status
strip, the sidebar's computer filter and the composer's computer picker open
the row expanded.
Choosing a conversation or execution host remains separate from choosing a
network route.

The last check of each route is kept in memory by the client that selects:
`deviceclient` for desktop and `--connect` carriers (listed by `ListBackends`),
`transport/computerRoutes.ts` for native Android. Both name the same outcomes:
`ok`, `timeout`, `pin-mismatch`, `different-computer`, `http-status`,
`starting` and `unreachable`; a check its own race cancelled records nothing.
Outcomes are never persisted and are pruned with the route set. Reading
them holds no selection state: a computer reached without route selection (an
older APK, a plain-HTTP pairing) keeps its ordinary socket path, and Check now
refuses one. A certificate refusal is `pin-mismatch` only on a pinned route. Check now
(`CheckBackendRoutes`, `checkComputerRoutes`) verifies every known route at
once under the selection deadline without a credential. It records outcomes
only: it never changes the pairing, its credential, the saved routes, the route
in use or thread ownership. When a route answers for an offline computer, the
next connection attempt runs at once and selects as usual.

## Validation

Cover LAN-only and tailnet-only reachability, blocked routes, address reuse by a
different backend, wrong certificates, redirects, concurrent selection, and a
network change during renewal/command acceptance. Check bounded selection and
cancellation with a healthy route beside a stalled one. Prove unrelated hosts,
frontend preferences, drafts, pairing state and request IDs survive route changes.
Run actual two-listener flows through the desktop carrier and Android bridge;
a successful health mock alone does not prove either transport switches correctly.
