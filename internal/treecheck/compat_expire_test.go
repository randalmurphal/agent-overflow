package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// compatExpireDirective finds an `//ao:compat-expire <version>` annotation
// on a compatibility shim (docs/architecture/conventions.md, Compatibility
// shims): a Go or frontend `//` comment that begins with the directive,
// on its own line or after code. A mention inside prose, as in this
// comment, is not one.
var compatExpireDirective = regexp.MustCompile(`(?:^|\s)//\s*ao:compat-expire\b(.*)`)

// compatExpireCheck fails while a Go file holds a compatibility shim whose
// expiry release the app version in build/config.yml has reached. The
// version names the release by which the shim is deleted; a prerelease of
// that version has reached it, so the shim leaves before its release
// candidate is cut.
func compatExpireCheck(current [3]int) goFileCheck {
	var problems []string
	return goFileCheck{
		name: "CompatShimsHaveNotExpired",
		visit: func(fset *token.FileSet, path string, file *ast.File) {
			for _, group := range file.Comments {
				for _, comment := range group.List {
					if problem := compatExpireProblem(comment.Text, current); problem != "" {
						problems = append(problems, fmt.Sprintf("%s: %s", fset.Position(comment.Pos()), problem))
					}
				}
			}
		},
		report: func(t *testing.T) {
			for _, problem := range problems {
				t.Error(problem)
			}
		},
	}
}

// TestFrontendCompatShimsHaveNotExpired is compatExpireCheck for the
// frontend sources.
func TestFrontendCompatShimsHaveNotExpired(t *testing.T) {
	t.Parallel()
	current := appVersion(t)
	root := reporoot.Dir(t)
	err := reporoot.Walk(t, "frontend/src", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".ts") && !strings.HasSuffix(path, ".svelte") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), "ao:compat-expire") {
			return nil
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(path, root), string(os.PathSeparator))
		for i, line := range strings.Split(string(src), "\n") {
			if problem := compatExpireProblem(line, current); problem != "" {
				t.Errorf("%s:%d: %s", rel, i+1, problem)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk frontend/src: %v", err)
	}
}

// compatExpireProblem reports what is wrong with the annotation text
// holds, if any: an expiry the current version has reached, or a malformed
// version. Text without the directive has no problem.
func compatExpireProblem(text string, current [3]int) string {
	match := compatExpireDirective.FindStringSubmatch(text)
	if match == nil {
		return ""
	}
	raw := strings.TrimSpace(match[1])
	if fields := strings.Fields(raw); len(fields) > 0 {
		raw = fields[0]
	}
	expiry, ok := parseReleaseVersion(raw)
	if !ok {
		return fmt.Sprintf("ao:compat-expire needs a release version such as v0.0.25, got %q", raw)
	}
	if compareReleaseVersions(current, expiry) >= 0 {
		return fmt.Sprintf("compatibility shim expired at v%d.%d.%d (the app is v%d.%d.%d); delete it and its annotation",
			expiry[0], expiry[1], expiry[2], current[0], current[1], current[2])
	}
	return ""
}

// appVersionLine is build/config.yml's info.version, the app's release
// version (scripts/sync-release-version.sh writes it).
var appVersionLine = regexp.MustCompile(`(?m)^  version: "([^"]+)"`)

func appVersion(t *testing.T) [3]int {
	t.Helper()
	config, err := os.ReadFile(reporoot.Path(t, "build/config.yml"))
	if err != nil {
		t.Fatalf("read build/config.yml: %v", err)
	}
	match := appVersionLine.FindSubmatch(config)
	if match == nil {
		t.Fatal("build/config.yml has no info.version")
	}
	version, ok := parseReleaseVersion(string(match[1]))
	if !ok {
		t.Fatalf("build/config.yml info.version %q is not a release version", match[1])
	}
	return version
}

// parseReleaseVersion reads MAJOR.MINOR.PATCH with an optional leading v
// and an optional prerelease suffix, which it drops.
func parseReleaseVersion(raw string) ([3]int, bool) {
	raw = strings.TrimPrefix(raw, "v")
	if core, _, found := strings.Cut(raw, "-"); found {
		raw = core
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var version [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return [3]int{}, false
		}
		version[i] = n
	}
	return version, true
}

func compareReleaseVersions(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func TestCompatExpireProblem(t *testing.T) {
	t.Parallel()
	current := [3]int{0, 0, 22}
	for _, tc := range []struct {
		name, text string
		want       string // substring of the problem; "" for none
	}{
		{"no directive", "// an ordinary comment", ""},
		{"future expiry", "//ao:compat-expire v0.0.23", ""},
		{"future minor", "//ao:compat-expire v0.1.0", ""},
		{"reached", "//ao:compat-expire v0.0.22", "expired at v0.0.22"},
		{"passed", "//ao:compat-expire v0.0.20", "expired at v0.0.20"},
		{"without v", "//ao:compat-expire 0.0.21", "expired at v0.0.21"},
		{"trailing note", "//ao:compat-expire v0.0.30 retiered projectSortMode", ""},
		{"frontend spacing", "  // ao:compat-expire v0.0.19", "expired at v0.0.19"},
		{"after code", `const legacyKey = "x" // ao:compat-expire v0.0.21`, "expired at v0.0.21"},
		{"quoted in prose", "// annotate it `//ao:compat-expire <version>` when it ships", ""},
		{"missing version", "//ao:compat-expire", "needs a release version"},
		{"malformed version", "//ao:compat-expire soon", "needs a release version"},
		{"two parts", "//ao:compat-expire v0.1", "needs a release version"},
		{"leading zero", "//ao:compat-expire v0.0.023", "needs a release version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := compatExpireProblem(tc.text, current)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("compatExpireProblem(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestParseReleaseVersionReachesAPrerelease(t *testing.T) {
	t.Parallel()
	rc, ok := parseReleaseVersion("0.0.23-rc.1")
	if !ok || rc != [3]int{0, 0, 23} {
		t.Fatalf("parseReleaseVersion(0.0.23-rc.1) = %v, %v", rc, ok)
	}
	if problem := compatExpireProblem("//ao:compat-expire v0.0.23", rc); problem == "" {
		t.Fatal("a release candidate of the expiry version did not reach it")
	}
}

func TestAppVersionIsRead(t *testing.T) {
	t.Parallel()
	if version := appVersion(t); version == [3]int{} {
		t.Fatal("appVersion read 0.0.0")
	}
}
