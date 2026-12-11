package sshsetup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// write creates home-relative files, making their directories.
func write(t *testing.T, home string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// configHosts runs ConfigHosts and fails rather than hangs on a file that
// blocks.
func configHosts(t *testing.T, home string) ([]string, error) {
	t.Helper()
	return within(t, func() ([]string, error) { return ConfigHosts(t.Context(), home) })
}

// within runs read and fails rather than hangs on a file that blocks.
func within(t *testing.T, read func() ([]string, error)) ([]string, error) {
	t.Helper()
	type answer struct {
		hosts []string
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		hosts, err := read()
		done <- answer{hosts, err}
	}()
	select {
	case a := <-done:
		return a.hosts, a.err
	case <-time.After(10 * time.Second):
		t.Fatal("ConfigHosts blocked")
		return nil, nil
	}
}

func TestConfigHosts(t *testing.T) {
	t.Parallel()
	numbered := func(prefix string, n int, line func(i int) string) map[string]string {
		files := map[string]string{}
		for i := range n {
			files[fmt.Sprintf("%s%02d.conf", prefix, i)] = line(i)
		}
		return files
	}
	depthChain := map[string]string{".ssh/config": "Host level00\nInclude chain/01\n"}
	for i := 1; i <= 20; i++ {
		depthChain[fmt.Sprintf(".ssh/chain/%02d", i)] = fmt.Sprintf("Host level%02d\nInclude chain/%02d\n", i, i+1)
	}
	var levels []string
	for i := 0; i <= maxConfigIncludeDepth; i++ {
		levels = append(levels, fmt.Sprintf("level%02d", i))
	}
	manyFiles := numbered(".ssh/many/f", 70, func(i int) string { return fmt.Sprintf("Host f%02d\n", i) })
	manyFiles[".ssh/config"] = "Include many/*\n"
	var firstFiles []string
	for i := range maxConfigFiles - 1 {
		firstFiles = append(firstFiles, fmt.Sprintf("f%02d", i))
	}
	var manyHosts, firstHosts []string
	for i := range 300 {
		manyHosts = append(manyHosts, fmt.Sprintf("h%03d", i))
	}
	firstHosts = manyHosts[:maxConfigHosts]
	// The cap falls inside "Host straddling", leaving "Host strad".
	head := "Host big-first\n"
	cut := "Host strad"
	padding := maxConfigFileBytes - len(head) - len(cut)
	// Comment lines short enough to scan, so the byte cap is what ends it.
	var oversized strings.Builder
	oversized.WriteString(head)
	for padding > 0 {
		line := min(padding, 1024)
		oversized.WriteString("#" + strings.Repeat("x", line-2) + "\n")
		padding -= line
	}
	oversized.WriteString("Host straddling\nHost big-after\n")

	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name: "only aliases setup accepts, in order, once",
			files: map[string]string{".ssh/config": `Host gpu *.corp db? !bastion gpu "quoted" 'single' -oProxyCommand=touch user@box a#b [::1] "two words"
Host -oProxyCommand=touch\ /tmp/pwned
Host trailing # comment words
Host "escaped\"quote"
Host back\slash "in\side" "quoted\\back"
Host unterminated "quote
`},
			want: []string{"gpu", "quoted", "single", "user@box", "[::1]", "trailing"},
		},
		{
			name:  "keyword spellings",
			files: map[string]string{".ssh/config": "host=equals\nHOST  upper\n\t Host\tindented\nHost = spaced\nHostName not-an-alias\n"},
			want:  []string{"equals", "upper", "indented", "spaced"},
		},
		{
			name: "other keywords are never read",
			files: map[string]string{".ssh/config": `Host gpu
  HostName 192.0.2.10
  User root
  Port 2222
  IdentityFile ~/.ssh/secret_key
  ProxyCommand ssh -W %h:%p jump
  ProxyJump jumphost
`},
			want: []string{"gpu"},
		},
		{
			name: "match blocks and their includes are skipped",
			files: map[string]string{
				".ssh/config": `Host before
Match exec "touch MARKER"
  Include matched.conf
  Host matchhost
Match host x
  Include matched.conf
Host after
  Include hosted.conf
`,
				".ssh/matched.conf": "Host from-match\n",
				".ssh/hosted.conf":  "Host from-host-block\n",
			},
			want: []string{"before", "matchhost", "after", "from-host-block"},
		},
		{
			name: "includes: relative glob, absolute, home, in lexical order",
			files: map[string]string{
				".ssh/config":        "Include conf.d/*.conf ABS ~/elsewhere/home.conf\nHost main-after\n",
				".ssh/conf.d/b.conf": "Host b\n",
				".ssh/conf.d/a.conf": "Host a\nInclude nested.conf\n",
				".ssh/conf.d/skip":   "Host not-a-conf\n",
				// Relative is under ~/.ssh even from a nested file.
				".ssh/nested.conf":    "Host nested\n",
				"abs/abs.conf":        "Host absolute\n",
				"elsewhere/home.conf": "Host tilde\n",
			},
			want: []string{"a", "nested", "b", "absolute", "tilde", "main-after"},
		},
		{
			name: "tokens, variables and other homes are not expanded",
			files: map[string]string{
				".ssh/config":         "Include %d/x.conf ${HOME}/x.conf $HOME/y.conf ~root/x.conf missing.conf missing/*\nHost kept\n",
				".ssh/%d/x.conf":      "Host percent\n",
				".ssh/${HOME}/x.conf": "Host env\n",
				".ssh/~root/x.conf":   "Host other-home\n",
			},
			want: []string{"kept"},
		},
		{
			name: "wildcards skip hidden files as glob(3) does",
			files: map[string]string{
				".ssh/config":                "Include conf.d/* conf.d/.named.conf hidden.d/.*.conf\n",
				".ssh/conf.d/.hidden.conf":   "Host from-hidden\n",
				".ssh/conf.d/.named.conf":    "Host named-hidden\n",
				".ssh/conf.d/visible.conf":   "Host visible\n",
				".ssh/hidden.d/.dotted.conf": "Host dotted-pattern\n",
			},
			want: []string{"visible", "named-hidden", "dotted-pattern"},
		},
		{
			name: "an escaped wildcard is literal",
			files: map[string]string{
				".ssh/config":           "Include conf.d/lit\\*.conf\n",
				".ssh/conf.d/lit*.conf": "Host literal-star\n",
				".ssh/conf.d/litX.conf": "Host glob-match\n",
			},
			want: []string{"literal-star"},
		},
		{
			name: "include cycles end",
			files: map[string]string{
				// Without the cycle check the fan-out spends the file cap
				// before z.conf.
				".ssh/config": "Host main\nInclude a.conf\nInclude z.conf\n",
				".ssh/a.conf": "Host a\nInclude b.conf b.conf\n",
				".ssh/b.conf": "Host b\nInclude a.conf a.conf\n",
				".ssh/z.conf": "Host after-cycle\n",
			},
			want: []string{"main", "a", "b", "after-cycle"},
		},
		{
			name:  "a file including itself",
			files: map[string]string{".ssh/config": "Host main\nInclude config\nHost after\n"},
			want:  []string{"main", "after"},
		},
		{name: "include depth stops at OpenSSH's", files: depthChain, want: levels},
		{name: "file cap", files: manyFiles, want: firstFiles},
		{
			name:  "host cap",
			files: map[string]string{".ssh/config": "Host " + strings.Join(manyHosts, " ") + "\n"},
			want:  firstHosts,
		},
		{
			name: "oversized file stops at the byte cap without a cut alias",
			files: map[string]string{
				".ssh/config":   "Include big.conf\nHost main-after\n",
				".ssh/big.conf": oversized.String(),
			},
			want: []string{"big-first", "main-after"},
		},
		{
			name: "an over-long line ends only its file",
			files: map[string]string{
				".ssh/config":    "Include long.conf\nHost main-after\n",
				".ssh/long.conf": "Host before-long\n# " + strings.Repeat("x", maxConfigLineBytes+1) + "\nHost after-long\n",
			},
			want: []string{"before-long", "main-after"},
		},
		{
			name:  "an over-long line in the main configuration keeps what it read",
			files: map[string]string{".ssh/config": "Host before-long\n# " + strings.Repeat("x", maxConfigLineBytes+1) + "\nHost after-long\n"},
			want:  []string{"before-long"},
		},
		{
			name:  "CRLF lines",
			files: map[string]string{".ssh/config": "Host crlf\r\n  HostName x\r\nHost two three\r\n"},
			want:  []string{"crlf", "two", "three"},
		},
		{name: "missing configuration", files: map[string]string{}, want: []string{}},
		{name: "empty configuration", files: map[string]string{".ssh/config": ""}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			files := map[string]string{}
			for name, content := range tt.files {
				content = strings.ReplaceAll(content, "ABS", filepath.Join(home, "abs", "*.conf"))
				content = strings.ReplaceAll(content, "MARKER", filepath.Join(home, "marker"))
				files[name] = content
			}
			write(t, home, files)
			got, err := configHosts(t, home)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || !slices.Equal(got, tt.want) {
				t.Fatalf("hosts = %#v, want %#v", got, tt.want)
			}
			for _, host := range got {
				if err := validTarget(host); err != nil {
					t.Fatalf("%q is not a target setup accepts: %v", host, err)
				}
			}
			if _, err := os.Stat(filepath.Join(home, "marker")); err == nil {
				t.Fatal("a Match exec command ran")
			}
		})
	}
}

func TestConfigHostsFollowsSymlinksToRegularFiles(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, home, map[string]string{
		".ssh/config":             "Include linked.conf loop1.conf dir.conf dangling.conf\nHost after\n",
		"dotfiles/real.conf":      "Host linked\n",
		"dotfiles/dir/inner.conf": "Host inner\n",
	})
	ssh := filepath.Join(home, ".ssh")
	for link, target := range map[string]string{
		"linked.conf":   filepath.Join(home, "dotfiles", "real.conf"),
		"loop1.conf":    filepath.Join(ssh, "loop2.conf"),
		"loop2.conf":    filepath.Join(ssh, "loop1.conf"),
		"dir.conf":      filepath.Join(home, "dotfiles", "dir"),
		"dangling.conf": filepath.Join(home, "nowhere"),
	} {
		if err := os.Symlink(target, filepath.Join(ssh, link)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := configHosts(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"linked", "after"}; !slices.Equal(got, want) {
		t.Fatalf("hosts = %#v, want %#v", got, want)
	}
}

func TestConfigHostsMainConfigurationErrors(t *testing.T) {
	t.Parallel()
	if _, err := ConfigHosts(t.Context(), ""); err == nil {
		t.Fatal("an empty home read a configuration")
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh", "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	hosts, err := configHosts(t, home)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a directory as the configuration = %v, %v; want an error", hosts, err)
	}
	if path := filepath.Join(home, ".ssh", "config"); strings.Count(err.Error(), path) != 1 {
		t.Fatalf("error %q names %s other than once", err, path)
	}
}

func TestUserHomeRefusesInTests(t *testing.T) {
	t.Parallel()
	if home, err := UserHome(); err == nil {
		t.Fatalf("UserHome answered %q inside a test binary", home)
	}
}

// recordingGlob is filepath.Glob that records each pattern it expands and
// runs after on each.
func recordingGlob(expanded *[]string, after func()) func(string) ([]string, error) {
	return func(pattern string) ([]string, error) {
		*expanded = append(*expanded, filepath.Base(pattern))
		if after != nil {
			after()
		}
		return filepath.Glob(pattern)
	}
}

// A spent file cap or an ended request expands no further Include.
func TestConfigHostsStopsExpandingIncludes(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	files := map[string]string{".ssh/config": "Include many/*\nInclude later-*\n"}
	for i := range maxConfigFiles + 5 {
		files[fmt.Sprintf(".ssh/many/f%02d.conf", i)] = "Include none-*\n"
	}
	write(t, home, files)

	var expanded []string
	if _, err := readConfigHosts(t.Context(), home, os.Stat, recordingGlob(&expanded, nil)); err != nil {
		t.Fatal(err)
	}
	// The main file and 63 of many/* spend the cap. many/* and the Includes
	// of the 62 read before the last expand; the last one's and later-* do
	// not.
	if want := maxConfigFiles - 1; len(expanded) != want || slices.Contains(expanded, "later-*") {
		t.Fatalf("expanded %d patterns, later-* included: %v; want %d", len(expanded), slices.Contains(expanded, "later-*"), want)
	}

	ctx, cancel := context.WithCancel(t.Context())
	expanded = nil
	hosts, err := readConfigHosts(ctx, home, os.Stat, recordingGlob(&expanded, cancel))
	if !errors.Is(err, context.Canceled) || hosts != nil {
		t.Fatalf("an ended request = %#v, %v; want context.Canceled", hosts, err)
	}
	if want := []string{"*"}; !slices.Equal(expanded, want) {
		t.Fatalf("an ended request expanded %v; want only %v", expanded, want)
	}
}

func TestConfigHostsFor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, home, map[string]string{".ssh/config": "Host nexus\n"})

	hosts, err := ConfigHostsFor(t.Context(), true, home)
	if err != nil || !slices.Equal(hosts, []string{"nexus"}) {
		t.Fatalf("isolated populated = %#v, %v; want [nexus]", hosts, err)
	}

	empty, err := ConfigHostsFor(t.Context(), true, "")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("isolated empty = %#v, %v; want empty non-nil slice", empty, err)
	}

	if _, err := ConfigHostsFor(t.Context(), false, ""); err == nil {
		t.Fatal("non-isolated under testing.Testing() succeeded; want UserHome refusal")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ConfigHostsFor(ctx, true, home); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx = %v; want context.Canceled", err)
	}
}
