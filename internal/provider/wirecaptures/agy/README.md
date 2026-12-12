# agy Wire Fixtures

Checked-in captures backing
[`docs/references/agy-wire.md`](../../../../docs/references/agy-wire.md).

MCP request metadata on agy 1.5.29, one run each:

- `mcp_tool_call_meta_20261211.ndjson`: the `tools/call` requests a
  loopback MCP server received from the main agent and from an
  `invoke_subagent` child. `antigravity.google/conversation_id` is the
  calling conversation, which for the main agent is the ACP session id and
  equals `root_conversation_id`; the child's names its own id, adds
  `parent_conversation_id`, and its `root_conversation_id` is the parent.
  Requests only; `antigravity.google/artifacts_dir` dropped; ids
  synthetic. Backs `internal/provider/agy/mcp_caller.go`.
