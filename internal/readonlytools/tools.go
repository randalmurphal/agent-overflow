// Package readonlytools is ao-readonly-tools: content search, file
// discovery and allow-listed git inspection of one session's workspace,
// for Antigravity sessions running read-only, whose shell tool the
// read-only policy refuses. It is stateless: internal/app owns the
// transport (internal/threadmcp), the capability and its authority check.
//
// Containment is typed: a Root is a resolved workspace directory and a
// RelPath is a path its checks proved to lie inside it; every path a tool
// hands to rg, git or a walk is a RelPath. Children run without a shell,
// in the root, under a deadline, with bounded output and the environment
// childEnv builds.
package readonlytools

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/mcpargs"
)

// MCPServerName is the server's name on the wire.
const MCPServerName = "ao-readonly-tools"

// Instructions is the server's initialize instructions.
const Instructions = "Read-only search and git inspection of this session's workspace. Paths are relative to the workspace root; nothing here changes files."

const (
	codeInvalid = "readonly_invalid_request"
	codeFailed  = "readonly_failed"
)

// toolEffect is what a tool changes. The zero value is unclassified and
// RunsReadOnly refuses it, so a new tool without one fails closed.
type toolEffect uint8

const (
	effectUnset toolEffect = iota
	effectRead
)

type toolSpec struct {
	name        string
	effect      toolEffect
	description string
	schema      map[string]any
	run         func(ctx context.Context, env toolEnv, root Root, args json.RawMessage) (string, error)
}

// toolEnv is what a call resolved about the machine: rg's path, "" when
// rg is not installed.
type toolEnv struct{ rg string }

var toolTable = []toolSpec{
	{
		name:        "grep",
		effect:      effectRead,
		description: "Search file contents in the workspace (ripgrep syntax regex). Honors .gitignore. Output: `path:line:text`.",
		schema: object(map[string]any{
			"pattern":       str("Regular expression, or literal text with fixed_strings."),
			"path":          str("File or directory to search. Default: workspace root."),
			"glob":          str("Only files matching this glob, e.g. `*.go` or `*.{ts,svelte}`; prefix `!` to exclude."),
			"ignore_case":   boolean(),
			"fixed_strings": boolean(),
			"context":       integer("Lines of context around each match, 0-5."),
			"files_only":    boolean(),
			"max_results":   integer("Output lines, default 200, max 400."),
		}, "pattern"),
		run: runGrep,
	},
	{
		name:        "find_files",
		effect:      effectRead,
		description: "List workspace files whose path matches a glob. Honors .gitignore. A pattern without `/` matches file names.",
		schema: object(map[string]any{
			"pattern":     str("Glob such as `*_test.go` or `internal/**/*.md`. Default: every file."),
			"path":        str("Directory to search. Default: workspace root."),
			"max_results": integer("Default 200, max 500."),
		}),
		run: runFind,
	},
	{
		name:        "git_read",
		effect:      effectRead,
		description: "Run a read-only git command in the workspace. Each command takes a fixed set of flags; paths go after `--`.",
		schema: object(map[string]any{
			"command": map[string]any{"type": "string", "enum": gitCommandNames()},
			"args":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Flags, revisions, `--` and paths, e.g. [\"--stat\", \"HEAD~3\"]."},
		}, "command"),
		run: runGitRead,
	},
}

func object(props map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func str(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func integer(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

func boolean() map[string]any { return map[string]any{"type": "boolean"} }

// Tools is the tools/list answer.
func Tools() []map[string]any {
	tools := make([]map[string]any, 0, len(toolTable))
	for _, spec := range toolTable {
		tools = append(tools, map[string]any{"name": spec.name, "description": spec.description, "inputSchema": spec.schema})
	}
	return tools
}

// ToolNames is every tool, in table order.
func ToolNames() []string {
	names := make([]string, 0, len(toolTable))
	for _, spec := range toolTable {
		names = append(names, spec.name)
	}
	return names
}

// IsKnownTool reports whether name is one of these tools.
func IsKnownTool(name string) bool {
	_, ok := lookupTool(name)
	return ok
}

// RunsReadOnly reports whether the named tool changes nothing.
func RunsReadOnly(name string) bool {
	spec, ok := lookupTool(name)
	return ok && runsReadOnlySpec(spec)
}

func runsReadOnlySpec(spec toolSpec) bool {
	switch spec.effect {
	case effectRead:
		return true
	case effectUnset:
	}
	return false
}

func lookupTool(name string) (toolSpec, bool) {
	for _, spec := range toolTable {
		if spec.name == name {
			return spec, true
		}
	}
	return toolSpec{}, false
}

// Call runs one tool in root. The reply is plain text: a summary line, then
// the output. Every error is errorsx.Public, written for the model.
func Call(ctx context.Context, root Root, name string, args json.RawMessage) (string, error) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		rg = ""
	}
	return call(ctx, toolEnv{rg: rg}, root, name, args)
}

func call(ctx context.Context, env toolEnv, root Root, name string, args json.RawMessage) (string, error) {
	spec, ok := lookupTool(name)
	if !ok {
		return "", errorsx.Public(codeInvalid, fmt.Sprintf("There is no tool named %q. The tools are: %s.", name, strings.Join(ToolNames(), ", ")), nil)
	}
	return spec.run(ctx, env, root, args)
}

func decodeArgs(raw json.RawMessage, target any) error {
	if err := mcpargs.Decode(raw, target); err != nil {
		return errorsx.Public(codeInvalid, err.Error(), err)
	}
	return nil
}

// limit is the requested count clamped to [1, max], def when unset.
func limit(requested *int, def, max int) int {
	if requested == nil || *requested <= 0 {
		return def
	}
	return min(*requested, max)
}

// reply joins a summary and the output; truncated marks a clipped output.
func reply(summary string, truncated bool, body string) string {
	if truncated {
		summary += " (truncated)"
	}
	if body == "" {
		return summary
	}
	return summary + "\n" + strings.TrimRight(body, "\n")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
