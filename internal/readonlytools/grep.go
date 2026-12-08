package readonlytools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/workspacefiles"
)

const (
	grepDefault    = 200
	grepMax        = 400
	grepOutMax     = 32 << 10
	grepContextMax = 5
	// grepFileMax and binarySniff match ripgrep's defaults closely enough
	// that the fallback finds what rg would: files over 1 MiB are skipped
	// (rg runs with --max-filesize=1M) and a NUL in the first 8 KiB marks
	// a binary file.
	grepFileMax = 1 << 20
	binarySniff = 8 << 10
)

const omittedTail = " [... omitted end of long line]"

type grepArgs struct {
	Pattern      string `json:"pattern"`
	Path         string `json:"path"`
	Glob         string `json:"glob"`
	IgnoreCase   bool   `json:"ignore_case"`
	FixedStrings bool   `json:"fixed_strings"`
	Context      *int   `json:"context"`
	FilesOnly    bool   `json:"files_only"`
	MaxResults   *int   `json:"max_results"`
}

func runGrep(ctx context.Context, env toolEnv, root Root, raw json.RawMessage) (string, error) {
	var args grepArgs
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	if args.Pattern == "" {
		return "", errorsx.Public(codeInvalid, "pattern is required.", nil)
	}
	rel, err := root.Rel(args.Path)
	if err != nil {
		return "", err
	}
	contextLines := 0
	if args.Context != nil {
		contextLines = min(max(*args.Context, 0), grepContextMax)
	}
	if args.FilesOnly {
		contextLines = 0
	}
	match, err := compileGlob(args.Glob)
	if err != nil {
		return "", err
	}
	out := &lineSink{maxLines: limit(args.MaxResults, grepDefault, grepMax), maxBytes: grepOutMax}
	if env.rg != "" {
		err = grepRG(ctx, env.rg, root, rel, args, match, contextLines, out)
	} else {
		err = grepGo(ctx, root, rel, args, match, contextLines, out)
	}
	if err != nil {
		return "", err
	}
	unit, units := "match", "matches"
	switch {
	case args.FilesOnly:
		unit, units = "file", "files"
	case contextLines > 0:
		unit, units = "line", "lines"
	}
	return reply(plural(out.lines, unit, units), out.full, out.buf.String()), nil
}

// grepRG runs ripgrep with its config file ignored, symlinks not followed,
// and the pattern and path each passed as one attached or positional value
// that rg cannot read as a flag. The glob is not rg's: a --glob overrides
// .gitignore and ignores a file named outright, so rg names each file with
// a NUL after it and rgFilter applies the same glob the Go search does.
func grepRG(ctx context.Context, rg string, root Root, rel RelPath, args grepArgs, match func(string) bool, contextLines int, out *lineSink) error {
	argv := []string{
		"--no-config", "--color=never", "--no-heading", "--with-filename", "--null", "--line-number", "--hidden",
		"--glob=!.git", "--path-separator=/", "--sort=path", "--max-filesize=1M",
		"--max-columns=" + strconv.Itoa(maxColumns), "--max-columns-preview",
	}
	if args.IgnoreCase {
		argv = append(argv, "--ignore-case")
	}
	if args.FixedStrings {
		argv = append(argv, "--fixed-strings")
	}
	if args.FilesOnly {
		argv = append(argv, "--files-with-matches")
	}
	if contextLines > 0 {
		argv = append(argv, "--context="+strconv.Itoa(contextLines))
	}
	argv = append(argv, "--regexp="+args.Pattern)
	if !rel.isRoot() {
		argv = append(argv, "--", rel.slash)
	}
	res := runChild(ctx, root, &rgFilter{out: out, match: match, filesOnly: args.FilesOnly}, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, rg, argv...)
	})
	switch {
	case res.stopped:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case res.timedOut:
		out.full = true
		return nil
	}
	out.finish()
	// rg exits 1 for no match and 2 for an error, which includes an
	// unreadable file among matches and a search with no file to read; only
	// another error with no output fails.
	if res.err == nil || res.exitCode == 1 || res.exitCode == 2 && (out.lines > 0 || strings.Contains(res.stderr, "No files were searched")) {
		return nil
	}
	msg := "The search failed"
	if res.stderr != "" {
		msg += ": " + res.stderr
	}
	return errorsx.Public(codeInvalid, msg, res.err)
}

// grepGo is the search when rg is not installed: the files listFiles
// names, opened through an os.Root so no symlink leads outside, matched
// with Go's regexp, printed as rg prints them.
func grepGo(ctx context.Context, root Root, rel RelPath, args grepArgs, match func(string) bool, contextLines int, out *lineSink) error {
	pattern := args.Pattern
	if args.FixedStrings {
		pattern = regexp.QuoteMeta(pattern)
	}
	if args.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return errorsx.Public(codeInvalid, "The pattern is not a valid regular expression: "+err.Error(), err)
	}
	r, err := os.OpenRoot(root.path)
	if err != nil {
		return errorsx.Public(codeFailed, "The workspace cannot be read.", err)
	}
	defer func() { _ = r.Close() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	first := true
	err = listFiles(ctx, root, rel, func(name string) bool {
		if ctx.Err() != nil {
			return false
		}
		if !match(name) {
			return true
		}
		data, ok := readSearchable(r, name)
		if !ok {
			return true
		}
		var w io.Writer = out
		if contextLines > 0 && !first {
			w = &separated{w: out}
		}
		found, werr := grepFile(w, name, data, re, contextLines, args.FilesOnly)
		first = first && !found
		return werr == nil
	})
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		out.full = true
		return nil
	case ctxErr != nil:
		return ctxErr
	case err != nil:
		return err
	}
	out.finish()
	return nil
}

// readSearchable reads a regular, text file of at most grepFileMax bytes;
// symlinks, special files, larger and binary files are skipped as rg skips
// them. Every check runs on the open descriptor.
func readSearchable(r *os.Root, name string) ([]byte, bool) {
	if info, err := r.Lstat(name); err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	data, err := workspacefiles.ReadOpened(f, info, grepFileMax)
	if err != nil || bytes.IndexByte(data[:min(len(data), binarySniff)], 0) >= 0 {
		return nil, false
	}
	return data, true
}

// rgFilter reads rg's --null output, keeps the records of files the glob
// matches, and writes them as the Go search prints them: `path:n:text`,
// `path-n-text`, `--` between groups that both have kept lines, and a bare
// path per file with --files-with-matches.
type rgFilter struct {
	out       *lineSink
	match     func(string) bool
	filesOnly bool
	partial   []byte
	wrote     bool
	separator bool
}

func (f *rgFilter) Write(p []byte) (int, error) {
	end := byte('\n')
	if f.filesOnly {
		end = 0
	}
	for i, b := range p {
		if b != end {
			f.partial = append(f.partial, b)
			if len(f.partial) > grepOutMax {
				f.out.full = true
				return i, errStop
			}
			continue
		}
		if err := f.record(f.partial); err != nil {
			return i, err
		}
		f.partial = f.partial[:0]
	}
	return len(p), nil
}

func (f *rgFilter) record(rec []byte) error {
	if f.filesOnly {
		if !f.match(string(rec)) {
			return nil
		}
		_, err := f.out.Write(append(rec, '\n'))
		return err
	}
	if string(rec) == "--" {
		f.separator = true
		return nil
	}
	name, rest, ok := bytes.Cut(rec, []byte{0})
	if !ok || !f.match(string(name)) {
		return nil
	}
	// rest is `n:text` or `n-text`; the mark after the number repeats
	// after the path.
	digits := bytes.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if digits <= 0 {
		return nil
	}
	mark := rest[digits]
	if f.separator && f.wrote {
		if _, err := f.out.Write([]byte("--\n")); err != nil {
			return err
		}
	}
	f.separator, f.wrote = false, true
	line := make([]byte, 0, len(name)+len(rest)+2)
	line = append(append(append(append(line, name...), mark), rest...), '\n')
	_, err := f.out.Write(line)
	return err
}

// grepFile writes one file's matches: `path:n:text` for a match and
// `path-n-text` for context, with `--` between separated groups.
func grepFile(w io.Writer, name string, data []byte, re *regexp.Regexp, contextLines int, filesOnly bool) (bool, error) {
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	matched := make([]bool, len(lines))
	hit := false
	for i, line := range lines {
		if re.MatchString(strings.TrimSuffix(line, "\r")) {
			matched[i], hit = true, true
		}
	}
	if !hit {
		return false, nil
	}
	if filesOnly {
		_, err := io.WriteString(w, name+"\n")
		return true, err
	}
	last := -1
	for i := range lines {
		if !matched[i] {
			continue
		}
		from, to := max(i-contextLines, last+1), min(i+contextLines, len(lines)-1)
		if last >= 0 && from > last+1 {
			if _, err := io.WriteString(w, "--\n"); err != nil {
				return true, err
			}
		}
		for j := from; j <= to; j++ {
			sep := "-"
			if matched[j] {
				sep = ":"
			}
			text := strings.TrimSuffix(lines[j], "\r")
			if len(text) > maxColumns {
				text = text[:maxColumns] + omittedTail
			}
			if _, err := fmt.Fprintf(w, "%s%s%d%s%s\n", name, sep, j+1, sep, text); err != nil {
				return true, err
			}
			last = j
		}
	}
	return true, nil
}

// separated writes `--` before the first write, which rg prints between
// files when it shows context.
type separated struct {
	w    io.Writer
	done bool
}

func (s *separated) Write(p []byte) (int, error) {
	if !s.done {
		s.done = true
		if _, err := io.WriteString(s.w, "--\n"); err != nil {
			return 0, err
		}
	}
	return s.w.Write(p)
}
