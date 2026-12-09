package workspacepath

import (
	"path/filepath"
	"strings"
)

// Within reports whether path is root or lies under it. The comparison is
// lexical on the cleaned paths with platform-native filepath rules: it does
// not resolve symlinks, so a caller that compares real locations resolves
// both paths first. A relative path is never within an absolute root, nor
// the other way around.
func Within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
