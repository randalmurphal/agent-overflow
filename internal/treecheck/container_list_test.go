package treecheck

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// containerListAllowlist is shrink-only: every production file that imports
// container/list directly. New in-memory bounded LRU caches belong on
// internal/boundedcache rather than hand-rolling another list + map pair.
var containerListAllowlist = map[string]string{
	"internal/app/app_review_diff_records.go": "connection-tied diff pins with three-dimensional bounds and background cancellation",
	"internal/boundedcache/lru.go":            "shared bounded LRU cache primitive",
	"internal/cilog/store.go":                 "on-disk CI log cache with pin refcounts and versioned files",
	"internal/contentcache/cache.go":          "dual-key ticketed byte cache with lazy TTL sweep timer",
	"internal/localimage/diskstore.go":        "on-disk image derivative store with block-rounded sizes and mtime scan",
	"internal/reviewimage/store.go":           "shared byte budget across cached entries, in-flight loads and active readers",
	"internal/store/stmt_cache.go":            "SQLite prepared statement cache with busy flags and stmt.Close lifecycle",
	"internal/transport/connstate.go":         "LIFO connection teardown registration list, not a cache",
}

func containerListCheck() goFileCheck {
	seen := map[string]bool{}
	return goFileCheck{
		name: "InMemoryLRUCachesUseBoundedCache",
		visit: func(_ *token.FileSet, path string, file *ast.File) {
			if strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/testdata/") || importAlias(file, "container/list") == "" {
				return
			}
			seen[path] = true
		},
		report: func(t *testing.T) {
			var added, stale []string
			for path := range seen {
				if _, ok := containerListAllowlist[path]; !ok {
					added = append(added, path)
				}
			}
			for path := range containerListAllowlist {
				if !seen[path] {
					stale = append(stale, path)
				}
			}
			slices.Sort(added)
			slices.Sort(stale)
			if len(added) > 0 {
				t.Errorf("new container/list importers (use internal/boundedcache for in-memory LRU caches, or justify a bespoke data structure in containerListAllowlist):\n  %s", strings.Join(added, "\n  "))
			}
			if len(stale) > 0 {
				t.Errorf("stale entries in containerListAllowlist (remove them):\n  %s", strings.Join(stale, "\n  "))
			}
		},
	}
}
