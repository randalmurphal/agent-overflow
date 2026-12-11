package sshsetup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Bounds on what ConfigHosts reads. The include depth is OpenSSH's own.
const (
	maxConfigIncludeDepth = 16
	maxConfigFiles        = 64
	maxConfigFileBytes    = 1 << 20
	maxConfigLineBytes    = 64 << 10
	maxConfigHosts        = 256
)

// UserHome is the home directory OpenSSH reads ~/.ssh/config from: the
// passwd entry's, not $HOME. Tests inject a home instead.
func UserHome() (string, error) {
	if testing.Testing() {
		return "", errors.New("tests must inject the SSH configuration's home")
	}
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("find this user's home directory: %w", err)
	}
	if u.HomeDir == "" {
		return "", errors.New("find this user's home directory: the user entry names none")
	}
	return u.HomeDir, nil
}

// ConfigHosts lists the Host aliases in home's OpenSSH user configuration
// (home/.ssh/config and the files it includes) that a Request accepts as its
// Target, in the order they appear, without duplicates. It reads Host
// patterns and nothing else: no other keyword's value is kept, Match blocks
// and the Includes inside them are skipped unevaluated, and patterns
// validTarget refuses (wildcards, negations, a leading dash) are dropped.
//
// Includes follow OpenSSH's user-configuration rules: a relative path is
// under home/.ssh, ~/ is home, and globs expand in lexical order as
// glob(3) does, so a wildcard does not match a leading dot. A path with a
// %-token or ${...} variable is skipped. An Include inside a Host block is
// read as if it were not, so its aliases are offered although OpenSSH
// applies them only when that block matches. Only regular files are read:
// each is checked before it is opened, so a device is never opened, then
// opened without blocking and checked again on the descriptor. A file
// already being read is not reentered. Reading stops at
// maxConfigIncludeDepth, maxConfigFiles, maxConfigFileBytes a file and
// maxConfigHosts aliases, and when ctx ends; a spent bound or an ended ctx
// expands no further Include. A line longer than maxConfigLineBytes ends
// its file.
//
// A missing configuration is an empty list. An Include that is missing,
// unreadable or not a regular file adds nothing, so one broken fragment
// does not hide the rest; only a main configuration that exists and cannot
// be read, or an ended ctx, is an error.
func ConfigHosts(ctx context.Context, home string) ([]string, error) {
	return readConfigHosts(ctx, home, os.Stat, filepath.Glob)
}

// ConfigHostsFor resolves the home directory from an explicit isolation pair
// and reads its SSH Host aliases. When isolated is false it uses UserHome;
// when isolated is true and home is empty it returns an empty non-nil slice.
func ConfigHostsFor(ctx context.Context, isolated bool, home string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !isolated {
		var err error
		if home, err = UserHome(); err != nil {
			return nil, err
		}
	} else if home == "" {
		return []string{}, nil
	}
	return ConfigHosts(ctx, home)
}

// readConfigHosts is ConfigHosts with its stat and glob, which tests
// replace to change a file between its check and its open, and to watch
// what is expanded.
func readConfigHosts(ctx context.Context, home string, stat func(string) (fs.FileInfo, error), glob func(string) ([]string, error)) ([]string, error) {
	if home == "" {
		return nil, errors.New("read the SSH configuration: no home directory")
	}
	r := configReader{ctx: ctx, home: home, stat: stat, glob: glob, seen: map[string]bool{}, hosts: []string{}}
	err := r.readFile(filepath.Join(home, ".ssh", "config"), 0)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		// The error names the file.
		return nil, fmt.Errorf("read the SSH configuration: %w", err)
	}
	return r.hosts, nil
}

type configReader struct {
	ctx   context.Context
	home  string
	stat  func(string) (fs.FileInfo, error)
	glob  func(string) ([]string, error)
	files int
	// stack holds the files being read, so an Include cycle is skipped.
	stack []os.FileInfo
	seen  map[string]bool
	hosts []string
}

func (r *configReader) full() bool { return len(r.hosts) >= maxConfigHosts }

// spent reports that nothing more may be read.
func (r *configReader) spent() bool {
	return r.full() || r.files >= maxConfigFiles || r.ctx.Err() != nil
}

// readFile reads one configuration file, depth Includes below the main one.
func (r *configReader) readFile(path string, depth int) error {
	if r.spent() {
		return nil
	}
	r.files++
	checked, err := r.stat(path)
	if err != nil {
		return err
	}
	if !checked.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	// Closing a file only read reports nothing the hosts depend on.
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// The path may name another file than the one checked.
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	for _, open := range r.stack {
		if os.SameFile(open, info) {
			return nil
		}
	}
	r.stack = append(r.stack, info)
	defer func() { r.stack = r.stack[:len(r.stack)-1] }()

	limited := &io.LimitedReader{R: f, N: maxConfigFileBytes}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, 4096), maxConfigLineBytes)
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		// A file cut at the byte cap ends mid-line; that fragment is not a
		// line of the file.
		if atEOF && limited.N == 0 && len(data) > 0 && bytes.IndexByte(data, '\n') < 0 {
			return len(data), nil, nil
		}
		return bufio.ScanLines(data, atEOF)
	})
	inMatch := false
	for !r.full() && scanner.Scan() {
		keyword, args, ok := configLine(scanner.Text())
		if !ok {
			continue
		}
		switch keyword {
		case "host":
			inMatch = false
			r.addHosts(args)
		case "match":
			inMatch = true
		case "include":
			if !inMatch && depth < maxConfigIncludeDepth {
				r.include(args, depth+1)
			}
		}
	}
	// A line past maxConfigLineBytes ends the file with what it had.
	if err := scanner.Err(); err != nil && !errors.Is(err, bufio.ErrTooLong) {
		return err
	}
	return nil
}

func (r *configReader) addHosts(patterns []string) {
	for _, pattern := range patterns {
		if r.full() {
			return
		}
		if r.seen[pattern] || validTarget(pattern) != nil {
			continue
		}
		r.seen[pattern] = true
		r.hosts = append(r.hosts, pattern)
	}
}

func (r *configReader) include(patterns []string, depth int) {
	for _, pattern := range patterns {
		if r.spent() {
			return
		}
		if strings.ContainsRune(pattern, '%') || strings.Contains(pattern, "${") {
			continue
		}
		switch {
		case strings.HasPrefix(pattern, "~/"):
			pattern = filepath.Join(r.home, pattern[2:])
		case strings.HasPrefix(pattern, "~"):
			// Another user's home: not this configuration's.
			continue
		case !filepath.IsAbs(pattern):
			pattern = filepath.Join(r.home, ".ssh", pattern)
		}
		paths, err := r.glob(pattern)
		if err != nil {
			continue
		}
		// Glob's matches are in lexical order, the order OpenSSH reads them.
		for _, path := range paths {
			if hiddenMatch(pattern, path) {
				continue
			}
			// An Include that cannot be read adds nothing; see ConfigHosts.
			// readFile reads nothing once the bounds or ctx are spent.
			_ = r.readFile(path, depth)
		}
	}
}

// hiddenMatch reports whether glob matched a name starting with '.' that
// its pattern does not start with '.', which glob(3) never matches and
// filepath.Glob does.
func hiddenMatch(pattern, match string) bool {
	patterns := strings.Split(pattern, string(filepath.Separator))
	names := strings.Split(match, string(filepath.Separator))
	if len(patterns) != len(names) {
		return true
	}
	for i, name := range names {
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(patterns[i], ".") {
			return true
		}
	}
	return false
}

// configLine splits a configuration line into its lowercased keyword and
// arguments as OpenSSH does: the keyword ends at whitespace or '=', quotes
// group an argument, a backslash escapes only a quote, a backslash or an
// unquoted space and is kept before anything else (so an Include's \* stays
// a literal * for its glob), and an unquoted '#' starting an argument ends
// the line. A line with an unterminated quote is not a line OpenSSH accepts.
func configLine(line string) (string, []string, bool) {
	line = strings.TrimLeft(line, " \t")
	if line == "" || line[0] == '#' {
		return "", nil, false
	}
	end := strings.IndexAny(line, " \t=")
	if end < 0 {
		return strings.ToLower(line), nil, true
	}
	keyword := strings.ToLower(line[:end])
	rest := strings.TrimPrefix(strings.TrimLeft(line[end:], " \t"), "=")
	args, ok := splitArgs(rest)
	return keyword, args, ok
}

func splitArgs(s string) ([]string, bool) {
	var args []string
	var current strings.Builder
	inArg := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '"' || s[i+1] == '\\' || (quote == 0 && s[i+1] == ' ')):
			i++
			current.WriteByte(s[i])
			inArg = true
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			current.WriteByte(c)
		case c == ' ' || c == '\t':
			if inArg {
				args = append(args, current.String())
				current.Reset()
				inArg = false
			}
		case c == '#' && !inArg:
			return args, true
		case c == '"' || c == '\'':
			quote, inArg = c, true
		default:
			current.WriteByte(c)
			inArg = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inArg {
		args = append(args, current.String())
	}
	return args, true
}
