package workspacepath

import (
	"path/filepath"
	"testing"
)

func TestWithin(t *testing.T) {
	root := filepath.FromSlash("/work/repo")
	cases := []struct {
		name string
		path string
		root string
		want bool
	}{
		{"root itself", root, root, true},
		{"child", filepath.Join(root, "src", "a.go"), root, true},
		{"uncleaned root", filepath.Join(root, "src"), root + string(filepath.Separator), true},
		{"uncleaned path", root + filepath.FromSlash("/src/../src/a.go"), root, true},
		{"sibling sharing a prefix", root + "-other", root, false},
		{"parent", filepath.Dir(root), root, false},
		{"escape through dot-dot", root + filepath.FromSlash("/../other"), root, false},
		{"child named like dot-dot", filepath.Join(root, "..cache"), root, true},
		{"filesystem root contains everything", root, string(filepath.Separator), true},
		{"relative path under an absolute root", "repo", root, false},
		{"absolute path under a relative root", root, "work", false},
		{"relative child", filepath.FromSlash("a/b"), "a", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Within(tc.path, tc.root); got != tc.want {
				t.Fatalf("Within(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
			}
		})
	}
}
