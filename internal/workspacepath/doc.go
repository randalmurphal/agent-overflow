// Package workspacepath holds lexical path checks. NormalizeRelative
// rejects empty, absolute and parent-escaping workspace-relative inputs and
// returns the OS-cleaned relative form; Within reports whether a path lies
// under a root.
package workspacepath
