package treecheck

import (
	"fmt"
	"go/ast"
	"go/token"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/reporoot"
)

// compatExpireName is the directive that marks a compatibility shim with
// the release by which it is deleted (docs/architecture/conventions.md,
// Compatibility shims): `//ao:compat-expire <version>`, or the same at the
// start of a line of a block comment.
const compatExpireName = "ao:compat-expire"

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
					for _, problem := range compatExpireProblems(comment.Text, current) {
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
// frontend's TypeScript and Svelte script sources.
func TestFrontendCompatShimsHaveNotExpired(t *testing.T) {
	t.Parallel()
	current := appVersion(t)
	root := reporoot.Dir(t)
	err := reporoot.Walk(t, "frontend/src", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		svelte := strings.HasSuffix(path, ".svelte")
		if !svelte && !strings.HasSuffix(path, ".ts") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(src), compatExpireName) {
			return nil
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(path, root), string(os.PathSeparator))
		for _, comment := range frontendComments(string(src), svelte) {
			for _, problem := range compatExpireProblems(comment.text, current) {
				t.Errorf("%s:%d: %s", rel, comment.line, problem)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk frontend/src: %v", err)
	}
}

// compatExpireArgs returns the argument of each directive one comment
// carries, delimiters included in comment: a `//` comment whose text
// begins with the directive, or a line of a `/* */` comment that does once
// its leading `*` is dropped. A mention of the directive elsewhere in a
// comment's prose is not one.
func compatExpireArgs(comment string) []string {
	var lines []string
	switch {
	case strings.HasPrefix(comment, "//"):
		lines = []string{strings.TrimPrefix(comment, "//")}
	case strings.HasPrefix(comment, "/*"):
		body := strings.TrimSuffix(strings.TrimPrefix(comment, "/*"), "*/")
		for _, line := range strings.Split(body, "\n") {
			lines = append(lines, strings.TrimPrefix(strings.TrimSpace(line), "*"))
		}
	default:
		return nil
	}
	var args []string
	for _, line := range lines {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), compatExpireName)
		if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		arg := ""
		if fields := strings.Fields(rest); len(fields) > 0 {
			arg = fields[0]
		}
		args = append(args, arg)
	}
	return args
}

// compatExpireProblems reports what is wrong with each directive comment
// carries: an expiry the current version has reached, or a malformed
// version.
func compatExpireProblems(comment string, current [3]int) []string {
	var problems []string
	for _, arg := range compatExpireArgs(comment) {
		expiry, ok := parseReleaseVersion(arg)
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s needs a release version such as v0.0.25, got %q", compatExpireName, arg))
		case compareReleaseVersions(current, expiry) >= 0:
			problems = append(problems, fmt.Sprintf("compatibility shim expired at v%d.%d.%d (the app is v%d.%d.%d); delete it and its annotation",
				expiry[0], expiry[1], expiry[2], current[0], current[1], current[2]))
		}
	}
	return problems
}

// frontendComment is one comment in a frontend source, delimiters
// included, and the line it starts on.
type frontendComment struct {
	text string
	line int
}

// svelteScript finds a Svelte component's script blocks; the markup around
// them is HTML text and holds no script comments.
var svelteScript = regexp.MustCompile(`(?s)<script\b(?:[^>"']|"[^"]*"|'[^']*')*>(.*?)</script>`)

// frontendComments returns the comments of a TypeScript source, or of a
// Svelte component's script blocks.
func frontendComments(src string, svelte bool) []frontendComment {
	if !svelte {
		return scriptComments(src, 1)
	}
	var comments []frontendComment
	for _, block := range svelteScript.FindAllStringSubmatchIndex(src, -1) {
		start := block[2]
		line := 1 + strings.Count(src[:start], "\n")
		comments = append(comments, scriptComments(src[block[2]:block[3]], line)...)
	}
	return comments
}

// regexAfterWords are the keywords after which a `/` starts a regular
// expression rather than dividing.
var regexAfterWords = []string{"return", "typeof", "case", "do", "else", "in", "of", "new", "delete", "void", "throw", "yield", "await"}

// scriptComments lexes JavaScript or TypeScript far enough to find its
// comments: it steps over string, template and regular-expression literals,
// so text in them that looks like a comment is not one. line is the line
// src starts on.
func scriptComments(src string, line int) []frontendComment {
	var comments []frontendComment
	// templateDepth holds, for each template literal whose `${` is open,
	// the brace depth the substitution closes at.
	var templateDepth []int
	depth := 0
	prev := byte(0) // last significant character outside comments and literals
	prevWord := ""
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case strings.HasPrefix(src[i:], "//"):
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = len(src) - i
			}
			comments = append(comments, frontendComment{src[i : i+end], line})
			i += end
		case strings.HasPrefix(src[i:], "/*"):
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				end = len(src) - i - 2
			} else {
				end += 2
			}
			text := src[i : i+2+end]
			comments = append(comments, frontendComment{text, line})
			line += strings.Count(text, "\n")
			i += 2 + end
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(src) && src[j] != c && src[j] != '\n' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			i = closeLiteral(src, j)
			prev, prevWord = c, ""
		case c == '`' || (c == '}' && len(templateDepth) > 0 && depth == templateDepth[len(templateDepth)-1]):
			if c == '}' {
				templateDepth = templateDepth[:len(templateDepth)-1]
				depth--
			}
			// Inside the template text: until its end or a substitution.
			j := i + 1
			for j < len(src) && src[j] != '`' && !strings.HasPrefix(src[j:], "${") {
				if src[j] == '\\' {
					j++
				} else if src[j] == '\n' {
					line++
				}
				j++
			}
			if strings.HasPrefix(src[j:], "${") {
				depth++
				templateDepth = append(templateDepth, depth)
				i = j + 2
				prev, prevWord = '{', ""
			} else {
				i = min(j+1, len(src))
				prev, prevWord = '`', ""
			}
		case c == '/' && (prev == 0 || strings.IndexByte("(,=:[!&|?{};+-*%<>~^", prev) >= 0 || slices.Contains(regexAfterWords, prevWord)):
			j := i + 1
			inClass := false
			for j < len(src) && src[j] != '\n' && (inClass || src[j] != '/') {
				switch src[j] {
				case '\\':
					j++
				case '[':
					inClass = true
				case ']':
					inClass = false
				}
				j++
			}
			i = closeLiteral(src, j)
			prev, prevWord = '/', ""
		case c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9':
			j := i
			for j < len(src) && (src[j] == '_' || src[j] == '$' || src[j] >= 'a' && src[j] <= 'z' || src[j] >= 'A' && src[j] <= 'Z' || src[j] >= '0' && src[j] <= '9') {
				j++
			}
			prev, prevWord = 'a', src[i:j]
			i = j
		default:
			switch c {
			case '{':
				depth++
			case '}':
				depth--
			}
			prev, prevWord = c, ""
			i++
		}
	}
	return comments
}

// closeLiteral is where lexing resumes after a string or regular
// expression literal whose scan stopped at j: past its closing delimiter,
// or at the newline that ended an unterminated one, so the line is counted.
func closeLiteral(src string, j int) int {
	if j >= len(src) {
		return len(src)
	}
	if src[j] == '\n' {
		return j
	}
	return j + 1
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

// semverIdentifier is one dot-separated prerelease or build identifier.
var semverIdentifier = regexp.MustCompile(`^[0-9A-Za-z-]+$`)

// parseReleaseVersion reads a semantic version, MAJOR.MINOR.PATCH with an
// optional leading v, an optional -prerelease and an optional +build, and
// returns its core: a prerelease of a version counts as that version, and
// build metadata does not count. Empty identifiers, and numeric ones with
// a leading zero, are refused.
func parseReleaseVersion(raw string) ([3]int, bool) {
	raw = strings.TrimPrefix(raw, "v")
	raw, build, hasBuild := strings.Cut(raw, "+")
	if hasBuild && !validSemverIdentifiers(build, false) {
		return [3]int{}, false
	}
	raw, prerelease, hasPrerelease := strings.Cut(raw, "-")
	if hasPrerelease && !validSemverIdentifiers(prerelease, true) {
		return [3]int{}, false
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

// validSemverIdentifiers reports whether s is one or more dot-separated
// non-empty identifiers; numeric ones in a prerelease have no leading zero.
func validSemverIdentifiers(s string, prerelease bool) bool {
	for _, id := range strings.Split(s, ".") {
		if !semverIdentifier.MatchString(id) {
			return false
		}
		if _, err := strconv.Atoi(id); prerelease && err == nil && len(id) > 1 && id[0] == '0' {
			return false
		}
	}
	return true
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

func TestCompatExpireProblems(t *testing.T) {
	t.Parallel()
	current := [3]int{0, 0, 22}
	for _, tc := range []struct {
		name, comment string
		want          string // substring of the one problem; "" for none
	}{
		{"no directive", "// an ordinary comment", ""},
		{"future expiry", "//ao:compat-expire v0.0.23", ""},
		{"future minor", "//ao:compat-expire v0.1.0", ""},
		{"reached", "//ao:compat-expire v0.0.22", "expired at v0.0.22"},
		{"passed", "//ao:compat-expire v0.0.20", "expired at v0.0.20"},
		{"without v", "//ao:compat-expire 0.0.21", "expired at v0.0.21"},
		{"trailing note", "//ao:compat-expire v0.0.30 retiered projectSortMode", ""},
		{"space after the slashes", "// ao:compat-expire v0.0.19", "expired at v0.0.19"},
		{"quoted in prose", "// annotate it `//ao:compat-expire <version>` when it ships", ""},
		{"named in prose", "// a shim carries ao:compat-expire v0.0.1 on its line", ""},
		{"a longer word", "//ao:compat-expired v0.0.1", ""},
		{"block comment line", "/*\n * ao:compat-expire v0.0.21\n */", "expired at v0.0.21"},
		{"one-line block comment", "/* ao:compat-expire v0.0.21 */", "expired at v0.0.21"},
		{"block comment prose", "/*\n * Every shim carries ao:compat-expire v0.0.1, which the\n * treecheck reads.\n */", ""},
		{"missing version", "//ao:compat-expire", "needs a release version"},
		{"malformed version", "//ao:compat-expire soon", "needs a release version"},
		{"two parts", "//ao:compat-expire v0.1", "needs a release version"},
		{"leading zero", "//ao:compat-expire v0.0.023", "needs a release version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := compatExpireProblems(tc.comment, current)
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("compatExpireProblems(%q) = %q, want none", tc.comment, got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("compatExpireProblems(%q) = %q, want one naming %q", tc.comment, got, tc.want)
			}
		})
	}
}

func TestFrontendCommentsAreOnlyComments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		src    string
		svelte bool
		want   []frontendComment
	}{
		{"comment right after code", "const legacy = true;//ao:compat-expire v0.0.22\n",
			false, []frontendComment{{"//ao:compat-expire v0.0.22", 1}}},
		{"string literal", `const s = "see //ao:compat-expire v0.0.22 for details";` + "\n",
			false, nil},
		{"single-quoted string with an escaped quote", `const s = 'it\'s //ao:compat-expire v0.0.22';` + "\n",
			false, nil},
		{"template literal", "const s = `a ${b + `//x`} //ao:compat-expire v0.0.22`;\n",
			false, nil},
		{"template substitution holding an object", "const s = `${f({a: 1})} //no`; // yes\n",
			false, []frontendComment{{"// yes", 1}}},
		{"regular expression", "const re = /\\/\\/ao:compat-expire [/]x/;\nif (re.test(s)) {}\n",
			false, nil},
		{"regular expression after return", "function f() { return /\\/\\/x/.test(s) }\n",
			false, nil},
		{"division then comment", "const x = a / b; // note\n",
			false, []frontendComment{{"// note", 1}}},
		{"block comment", "/**\n * ao:compat-expire v0.0.22\n */\nconst x = 1;\n",
			false, []frontendComment{{"/**\n * ao:compat-expire v0.0.22\n */", 1}}},
		{"line numbers past a template", "const s = `a\nb`;\n// here\n",
			false, []frontendComment{{"// here", 3}}},
		{"unterminated string keeps the line count", "const s = 'open\n// next\n",
			false, []frontendComment{{"// next", 2}}},
		{"svelte script attribute holding a >", "<script lang=\"ts\" generics=\"T extends Record<string, unknown>\">\n  /* a */\n  // b\n</script>\n",
			true, []frontendComment{{"/* a */", 2}, {"// b", 3}}},
		{"svelte markup text", "<script lang=\"ts\">\n  // in script\n</script>\n\n<p>//ao:compat-expire v0.0.22</p>\n",
			true, []frontendComment{{"// in script", 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := frontendComments(tc.src, tc.svelte); !slices.Equal(got, tc.want) {
				t.Fatalf("frontendComments = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseReleaseVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want [3]int
		ok   bool
	}{
		{"0.0.22", [3]int{0, 0, 22}, true},
		{"v1.2.3", [3]int{1, 2, 3}, true},
		{"0.0.23-rc.1", [3]int{0, 0, 23}, true},
		{"0.0.23+build.1", [3]int{0, 0, 23}, true},
		{"0.0.23-rc.1+build.7", [3]int{0, 0, 23}, true},
		{"0.0.23-x-y.0", [3]int{0, 0, 23}, true},
		{"0.0.23+001", [3]int{0, 0, 23}, true},
		{"0.0.23-", [3]int{}, false},
		{"0.0.23-rc..1", [3]int{}, false},
		{"0.0.23-rc.", [3]int{}, false},
		{"0.0.23-rc.01", [3]int{}, false},
		{"0.0.23+", [3]int{}, false},
		{"0.0.23+build..1", [3]int{}, false},
		{"0.0.23+bu_ild", [3]int{}, false},
		{"0.0", [3]int{}, false},
		{"0.0.023", [3]int{}, false},
	} {
		got, ok := parseReleaseVersion(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseReleaseVersion(%q) = %v, %v; want %v, %v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAPrereleaseReachesItsVersion(t *testing.T) {
	t.Parallel()
	rc, _ := parseReleaseVersion("0.0.23-rc.1")
	if problems := compatExpireProblems("//ao:compat-expire v0.0.23", rc); len(problems) != 1 {
		t.Fatalf("a release candidate of the expiry version did not reach it: %q", problems)
	}
}

func TestAppVersionIsRead(t *testing.T) {
	t.Parallel()
	if version := appVersion(t); version == [3]int{} {
		t.Fatal("appVersion read 0.0.0")
	}
}
