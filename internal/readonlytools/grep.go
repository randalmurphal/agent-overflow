package readonlytools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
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
	r, err := os.OpenRoot(root.path)
	if err != nil {
		return "", errorsx.Public(codeFailed, "The workspace cannot be read.", err)
	}
	defer func() { _ = r.Close() }()
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out := &lineSink{maxLines: limit(args.MaxResults, grepDefault, grepMax), maxBytes: grepOutMax}
	if env.rg != "" {
		err = grepRG(ctx, env.rg, root, r, rel, args, match, contextLines, out)
	} else {
		err = grepGo(ctx, root, r, rel, args, match, contextLines, out)
	}
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		out.full = true
	case ctxErr != nil:
		return "", ctxErr
	case err != nil:
		return "", err
	default:
		out.finish()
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

// eachFile calls fn with every file the search reads, until fn returns
// false: rel itself when it names a file, so a file named outright is read
// even when .gitignore lists it, otherwise every file listFiles names
// under rel. Either way only files the glob matches.
func eachFile(ctx context.Context, root Root, r *os.Root, rel RelPath, match func(string) bool, fn func(string) bool) error {
	if info, err := r.Lstat(rel.slash); err == nil && !info.IsDir() {
		if match(rel.slash) {
			fn(rel.slash)
		}
		return nil
	}
	return listFiles(ctx, root, rel, func(name string) bool { return !match(name) || fn(name) })
}

// rgArgMax bounds the file names one rg run is given.
const rgArgMax = 128 << 10

// grepRG runs ripgrep with its config file ignored, symlinks not followed,
// and the pattern and paths each passed as one attached or positional
// value that rg cannot read as a flag. Searching a directory with no glob,
// rg walks it. rg's --glob would override .gitignore and is ignored for a
// file named outright, so otherwise rg is given the files eachFile names,
// in runs whose names total about rgArgMax bytes. rg reads a file named
// outright however large or binary it is, and follows a symlink, so each
// name is first checked as the Go search checks it.
func grepRG(ctx context.Context, rg string, root Root, r *os.Root, rel RelPath, args grepArgs, match func(string) bool, contextLines int, out *lineSink) error {
	argv := []string{
		"--no-config", "--color=never", "--no-heading", "--with-filename", "--line-number", "--hidden", "--crlf",
		"--glob=!.git", "--path-separator=/", "--max-filesize=1M",
		"--max-columns=" + strconv.Itoa(maxColumns), "--max-columns-preview",
	}
	if !root.isRepo() {
		// The walk listFiles falls back to skips these; git's listing
		// does not, so a repository's tracked build/ stays searchable.
		for _, dir := range slices.Sorted(maps.Keys(workspacefiles.IgnoredDirs)) {
			argv = append(argv, "--glob=!"+dir+"/")
		}
	}
	if args.IgnoreCase {
		argv = append(argv, "--ignore-case")
	}
	if args.FixedStrings {
		argv = append(argv, "--fixed-strings")
	}
	var sink io.Writer = out
	if args.FilesOnly {
		// With --crlf rg ends each name with \r\n; with --null, a NUL.
		argv = append(argv, "--files-with-matches", "--null")
		sink = nulNames{out}
	}
	if contextLines > 0 {
		argv = append(argv, "--context="+strconv.Itoa(contextLines))
	}
	argv = append(argv, "--regexp="+args.Pattern, "--")
	if info, err := r.Lstat(rel.slash); args.Glob == "" && err == nil && info.IsDir() {
		if !rel.isRoot() {
			argv = append(argv, rel.slash)
		}
		_, err := runRG(ctx, rg, root, argv, sink, out)
		return err
	}
	var names []string
	size := 0
	var runErr error
	flush := func() bool {
		if len(names) == 0 {
			return true
		}
		// rg prints `--` between files when it shows context; between
		// runs the separator is this one's.
		w := sink
		if contextLines > 0 && out.lines > 0 {
			w = &separated{w: out}
		}
		more, err := runRG(ctx, rg, root, slices.Concat(argv, names), w, out)
		names, size, runErr = names[:0], 0, err
		return more && err == nil
	}
	err := eachFile(ctx, root, r, rel, match, func(name string) bool {
		if _, ok := readSearchable(r, name, binarySniff); !ok {
			return true
		}
		names = append(names, name)
		if size += len(name) + 1; size < rgArgMax {
			return true
		}
		return flush()
	})
	if err == nil && runErr == nil {
		flush()
	}
	return cmp.Or(runErr, err)
}

// runRG runs rg once, writing to w, which writes to out, and reports
// whether another run may add to out.
func runRG(ctx context.Context, rg string, root Root, argv []string, w io.Writer, out *lineSink) (bool, error) {
	before := out.lines
	res := runChild(ctx, root, w, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, rg, argv...)
	})
	switch {
	case res.stopped:
		return false, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case res.timedOut:
		out.full = true
		return false, nil
	}
	// rg exits 1 for no match and 2 for an error, which includes an
	// unreadable file among matches and a search with no file to read; only
	// another error with no output fails.
	if res.err == nil || res.exitCode == 1 || res.exitCode == 2 && (out.lines > before || strings.Contains(res.stderr, "No files were searched")) {
		return true, nil
	}
	msg := "The search failed"
	if res.stderr != "" {
		msg += ": " + res.stderr
	}
	return false, errorsx.Public(codeInvalid, msg, res.err)
}

// nulNames writes rg's NUL-terminated file names one per line.
type nulNames struct{ w io.Writer }

func (n nulNames) Write(p []byte) (int, error) {
	return n.w.Write(bytes.ReplaceAll(p, []byte{0}, []byte{'\n'}))
}

// grepGo is the search when rg is not installed: the files eachFile
// names, opened through an os.Root so no symlink leads outside, matched
// with Go's regexp, printed as rg prints them.
func grepGo(ctx context.Context, root Root, r *os.Root, rel RelPath, args grepArgs, match func(string) bool, contextLines int, out *lineSink) error {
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
	first := true
	return eachFile(ctx, root, r, rel, match, func(name string) bool {
		if ctx.Err() != nil {
			return false
		}
		data, ok := readSearchable(r, name, grepFileMax)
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
}

// readSearchable reads the first n bytes of a regular, text file of at
// most grepFileMax bytes; symlinks, special files, larger and binary files
// are skipped as rg skips them. Every check runs on the open descriptor.
func readSearchable(r *os.Root, name string, n int64) ([]byte, bool) {
	if info, err := r.Lstat(name); err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > grepFileMax {
		return nil, false
	}
	var data []byte
	if n < grepFileMax {
		data, err = io.ReadAll(io.LimitReader(f, n))
	} else {
		data, err = workspacefiles.ReadOpened(f, info, grepFileMax)
	}
	if err != nil || bytes.IndexByte(data[:min(len(data), binarySniff)], 0) >= 0 {
		return nil, false
	}
	return data, true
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
			// The line keeps a CRLF ending's \r, as rg --crlf prints it.
			text := lines[j]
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
