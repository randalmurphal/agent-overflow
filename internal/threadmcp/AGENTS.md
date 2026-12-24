# internal/threadmcp

Shared loopback HTTP MCP transport for browser and remote-command tools. Owns
capability URLs, request admission, JSON-RPC envelopes, per-thread toggles and
listener lifecycle; callers own tool definitions, arguments and authorization.

Every POST requires a loopback socket peer, no Origin and application/json.
OPTIONS receives no CORS permission. Bound bodies and reject trailing JSON.
A tools/call from a client whose Accept lists text/event-stream (both
provider CLIs) is answered as an event stream: a keepalive comment before
the handler runs and every callKeepaliveInterval while it runs, then the
handler's JSON-RPC body as the final message event. Claude Code drops a call
whose response has not started after six minutes regardless of configured
timeouts, so a handler that parks a call must run under this transport, not
answer with one JSON body. Other clients receive the JSON body unchanged.
The 8 MiB envelope bound includes JSON escaping of a remote tool's 1 MiB
script; decoded tool arguments retain their own smaller limits.
Neither tokens nor endpoint URLs belong in errors or logs.

Work that may only happen once the client holds the answer registers with
AfterResponse. The streamed path keeps the handler's body buffered until the
call finishes, so running such work inline acts before the response exists on
the wire. The hook is told whether the response was delivered; nothing may be
recorded as read, and no thread the call needs may be torn down, when it was
not. Delivery is judged from the request context as the response begins to go
out and from write and flush errors, never from the context after the flush: a
client may hang up as soon as it holds the answer.

Decode tools/call envelopes with DecodeToolCall, which accepts MCP metadata
and protocol extensions. Tool arguments are decoded by `internal/mcpargs`
(`mcpargs.Decode`), whose closed schema must not reject client-added envelope
fields such as `_meta`. Exercise realistic metadata in adapter wire tests, not
just name/arguments envelopes.

MountHooks serves one handler under HooksPath, for provider hook commands
such as the posts turn-end check (`internal/postshook`). Its requests pass
the same admission and a body bound; the handler authenticates them.

`shared.go` is the second way in, for a provider that connects once for all
its sessions (agy): OpenShared gives a process one URL and a bearer for one
fixed tool list, and the caller's CallResolver names the session behind each
call from the params the provider wrote. Discovery there reads no grant; a
call runs on the grant ShareThread moved to that endpoint. A call that
resolves to no such grant, or whose session is no longer the live one, is
refused with `mcp_session_inactive`, never given to another session.

Capability lifetime is documented on RegisterThread, RevokeThread,
UnregisterThread and Retire. Close cannot be followed by another listener
start. Tool handlers run outside the registry mutex; they must independently
recheck live execution authority and resource ownership. A tool-list omission
is not an execution permission check. Empty tool lists serialize as arrays,
never null.

Browser protocol/security tests exercise this transport through its real
adapter. Remote application tests additionally cross it and a real paired TLS
connection, with isolated stores and injected command runners. No real providers.

Argument errors identify the field/type without echoing supplied values.
WriteToolError preserves errorsx.Public code/message and never its private cause.
