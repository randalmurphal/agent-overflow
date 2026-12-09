# `internal/workspacepath`

Pure lexical path checks. For user-supplied workspace-relative paths,
`NormalizeRelative` trims and cleans with platform-native `filepath`
semantics, then rejects empty, absolute, dot, and parent-escaping results.

The package does not read the filesystem, resolve symlinks, establish
existence, or check workspace ownership. A lexically accepted path can still
leave the workspace through a symlink, so callers do I/O on it through an
`os.Root` opened on their verified workspace root (`internal/workspacefiles`),
never through `filepath.Join`.
`Within` reports whether a path lies under a root by `filepath.Rel` rules;
callers that compare real locations resolve symlinks first.

Provider-supplied absolute-to-relative normalization belongs to
`internal/triage/tool_paths.go` and has different semantics.

Keep errors suitable for direct user display and do not log rejected input.
