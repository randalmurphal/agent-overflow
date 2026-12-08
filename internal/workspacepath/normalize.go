package workspacepath

import (
	"fmt"
	"path/filepath"
	"strings"
)

// NormalizeRelative validates a user-supplied workspace-relative
// path and returns the OS-cleaned form. The result is guaranteed:
//
//   - non-empty
//   - not an absolute path
//   - not `.` or `..`
//   - does not begin with a parent-directory traversal segment
//
// The check is lexical only: a symlink inside the workspace can still lead
// a joined path outside it. Callers do file I/O through an os.Root opened on
// the workspace (workspacefiles.OpenRegularInRoot, WriteRegularInRoot), not
// through filepath.Join. Errors prefix `workspace path` so the calling
// binding can surface them verbatim.
func NormalizeRelative(relativePath string) (string, error) {
	trimmed := strings.TrimSpace(relativePath)
	if trimmed == "" {
		return "", fmt.Errorf("workspace path is required")
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("workspace path must be relative")
	}

	normalized := filepath.Clean(trimmed)
	parentPrefix := ".." + string(filepath.Separator)
	if normalized == "." || normalized == ".." || strings.HasPrefix(normalized, parentPrefix) {
		return "", fmt.Errorf("workspace path must stay within the workspace root")
	}
	return normalized, nil
}
