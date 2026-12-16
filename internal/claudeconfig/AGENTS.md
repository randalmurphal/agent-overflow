# Claude configuration

This package reads and writes the Claude configuration a session would load
from disk. It never starts the CLI. Callers inject the Claude home and workspace.

Preserve unknown top-level keys and key order in `~/.claude.json`. Resolve
project state with `ProjectKey` so worktrees share the CLI's project entry.
Only MCP server names may leave configuration rows; commands, arguments, and
environment values can contain credentials. The one other outlet is
`Mirror.MCPServers`: its raw configs go only into a dedicated session's 0600
`--mcp-config` file, never into logs, rows, events, or errors.

`MirrorInto` makes a dedicated home mirror the main home at each session
start. settings.json (without login keys, plugin enablement and withheld `env`
names) and CLAUDE.md are regular copies; the content directories are links to
the main home's; `.claude.json` is seeded once and is the CLI's after that. A
file the CLI rewrites is never linked.

AO may clear `oauthAccount` during account switching but never writes a
replacement identity, and never reads one: the record can describe another
login than the installed credential (see `internal/provideraccounts`).

`ListSkills` merges user, project, and enabled-plugin roots. Project skills
win name collisions; plugin skills remain namespaced. Missing roots are empty,
malformed skill frontmatter skips that skill, and other errors are returned.
