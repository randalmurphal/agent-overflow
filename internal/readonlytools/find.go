package readonlytools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/workspacefiles"
)

const (
	findDefault = 200
	findMax     = 500
)

type findArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	MaxResults *int   `json:"max_results"`
}

func runFind(ctx context.Context, _ toolEnv, root Root, raw json.RawMessage) (string, error) {
	var args findArgs
	if err := decodeArgs(raw, &args); err != nil {
		return "", err
	}
	match, err := compileGlob(args.Pattern)
	if err != nil {
		return "", err
	}
	rel, err := root.Rel(args.Path)
	if err != nil {
		return "", err
	}
	max := limit(args.MaxResults, findDefault, findMax)
	var found []string
	truncated := false
	err = listFiles(ctx, root, rel, func(name string) bool {
		if !match(name) {
			return true
		}
		if len(found) == max {
			truncated = true
			return false
		}
		found = append(found, name)
		return true
	})
	if err != nil {
		return "", err
	}
	slices.Sort(found)
	return reply(plural(len(found), "file", "files"), truncated, strings.Join(found, "\n")), nil
}

// compileGlob returns a matcher for a workspace-relative slash path. A
// pattern without `/` matches the file name, one with `/` the whole path,
// where `**` matches any number of directories. A leading `!` negates. The
// empty pattern matches everything.
func compileGlob(pattern string) (func(string) bool, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return func(string) bool { return true }, nil
	}
	negate := strings.HasPrefix(pattern, "!")
	pattern = strings.TrimPrefix(pattern, "!")
	segments := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	for _, seg := range segments {
		if _, err := path.Match(seg, ""); err != nil {
			return nil, errorsx.Public(codeInvalid, "The glob pattern is malformed.", err)
		}
	}
	segments = slices.CompactFunc(segments, func(a, b string) bool { return a == "**" && b == "**" })
	byName := !strings.Contains(pattern, "/")
	return func(name string) bool {
		var ok bool
		if byName {
			ok, _ = path.Match(segments[0], path.Base(name))
		} else {
			ok = matchSegments(segments, strings.Split(name, "/"))
		}
		return ok != negate
	}, nil
}

func matchSegments(pattern, segs []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pattern[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pattern[0], segs[0]); !ok {
			return false
		}
		pattern, segs = pattern[1:], segs[1:]
	}
	return len(segs) == 0
}

// listFiles calls fn with every file under rel as a workspace-relative
// slash path until fn returns false. In a repository git lists them, so
// .gitignore applies; elsewhere, or when git cannot list them, a walk
// through an os.Root that never follows symlinks does. Both skip
// workspacefiles.IgnoredDirs.
func listFiles(ctx context.Context, root Root, rel RelPath, fn func(string) bool) error {
	if _, err := os.Lstat(filepath.Join(root.path, ".git")); err == nil {
		emitted := false
		res := runChild(ctx, root, &nulSink{fn: func(name string) bool {
			if ignoredPath(name) {
				return true
			}
			emitted = true
			return fn(name)
		}}, func(ctx context.Context) *exec.Cmd {
			return exec.CommandContext(ctx, "git", gitArgv("ls-files", []string{"-z", "--cached", "--others", "--exclude-standard"}, pathArgs(rel))...)
		})
		switch {
		case res.stopped || res.err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case res.timedOut:
			return errorsx.Public(codeFailed, "Listing the files timed out.", res.err)
		case emitted:
			return errorsx.Public(codeFailed, "git could not list the files: "+res.stderr, res.err)
		}
	}
	return walkFiles(ctx, root, rel, fn)
}

func pathArgs(rel RelPath) []string {
	if rel.isRoot() {
		return nil
	}
	return []string{"--", rel.slash}
}

func ignoredPath(name string) bool {
	for seg := range strings.SplitSeq(path.Dir(name), "/") {
		if _, skip := workspacefiles.IgnoredDirs[seg]; skip {
			return true
		}
	}
	return false
}

func walkFiles(ctx context.Context, root Root, rel RelPath, fn func(string) bool) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	r, err := os.OpenRoot(root.path)
	if err != nil {
		return errorsx.Public(codeFailed, "The workspace cannot be read.", err)
	}
	defer func() { _ = r.Close() }()
	err = fs.WalkDir(r.FS(), rel.slash, func(name string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if name == rel.slash {
				return err
			}
			return nil
		}
		if d.IsDir() {
			if _, skip := workspacefiles.IgnoredDirs[d.Name()]; skip && name != rel.slash {
				return fs.SkipDir
			}
			return nil
		}
		if !fn(name) {
			return fs.SkipAll
		}
		return nil
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		return errorsx.Public(codeFailed, "Listing the files timed out.", err)
	case errors.Is(err, context.Canceled):
		return err
	}
	return errorsx.Public(codeFailed, "The workspace cannot be read.", err)
}

// nulSink splits git's -z output into names, dropping a name repeated
// back to back (an unmerged path's stages).
type nulSink struct {
	fn      func(string) bool
	partial []byte
	last    string
}

func (s *nulSink) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, 0)
		if i < 0 {
			s.partial = append(s.partial, p...)
			return n, nil
		}
		name := string(append(s.partial, p[:i]...))
		s.partial, p = s.partial[:0], p[i+1:]
		if name == s.last {
			continue
		}
		s.last = name
		if !s.fn(name) {
			return n - len(p), errStop
		}
	}
	return n, nil
}
