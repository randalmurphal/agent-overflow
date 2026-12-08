package readonlytools

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/appimage"
	"agent-overflow/internal/gitenv"
)

const (
	// callTimeout bounds one tool call, well inside agy's 180 s MCP timeout.
	callTimeout = 20 * time.Second
	// waitDelay bounds the wait for a killed child's pipes to close.
	waitDelay  = 2 * time.Second
	stderrMax  = 4 << 10
	maxColumns = 400
)

// errStop is what an output sink returns once it has what it needs; the
// child is then killed and its exit error ignored.
var errStop = errors.New("readonlytools: output complete")

// childResult is how one child ended.
type childResult struct {
	// stopped: the sink refused more output and the child was killed.
	stopped bool
	// timedOut: callTimeout ended the child.
	timedOut bool
	stderr   string
	// exitCode is the child's exit status, -1 when it did not exit normally.
	exitCode int
	err      error
}

// runChild runs the command newCmd builds under ctx bounded by callTimeout,
// in the root, with the child environment and no shell, feeding stdout to
// out. A sink error ends the child at once.
func runChild(ctx context.Context, root Root, out io.Writer, newCmd func(context.Context) *exec.Cmd) childResult {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cmd := newCmd(ctx)
	cmd.Dir = root.path
	cmd.Env = childEnv(root, os.Environ())
	cmd.WaitDelay = waitDelay
	sink := &stopWriter{w: out, cancel: cancel}
	stderr := &capWriter{max: stderrMax}
	cmd.Stdout, cmd.Stderr = sink, stderr
	err := cmd.Run()
	res := childResult{stopped: sink.stopped, stderr: strings.TrimSpace(stderr.buf.String()), exitCode: -1, err: err}
	if cmd.ProcessState != nil {
		res.exitCode = cmd.ProcessState.ExitCode()
	}
	if !res.stopped && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.timedOut = true
	}
	return res
}

// childEnv is the environment of every rg and git child: the app's own
// environment with AppImage markers scrubbed and every inherited GIT_*
// and ripgrep config variable removed, so nothing outside the workspace
// redirects the repository, the config or the pager; then git's credential
// prompts closed and its optional index writes and lazy fetches turned off.
// GIT_CEILING_DIRECTORIES stops repository discovery at the root, so a
// workspace that is not a repository never reads an enclosing one. A
// linked worktree's .git file still leads to its main repository.
func childEnv(root Root, base []string) []string {
	env := make([]string, 0, len(base)+12)
	for _, kv := range appimage.Scrub(base) {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_") || name == "RIPGREP_CONFIG_PATH" {
			continue
		}
		env = append(env, kv)
	}
	env = gitenv.NonInteractive(env)
	env = append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_PAGER=cat", "PAGER=cat")
	if parent := filepath.Dir(root.path); parent != root.path {
		env = append(env, "GIT_CEILING_DIRECTORIES="+parent)
	}
	return env
}

// stopWriter forwards to w and cancels the child once w refuses more.
type stopWriter struct {
	w       io.Writer
	cancel  context.CancelFunc
	stopped bool
}

func (s *stopWriter) Write(p []byte) (int, error) {
	if s.stopped {
		return 0, errStop
	}
	n, err := s.w.Write(p)
	if err != nil {
		s.stopped = true
		s.cancel()
	}
	return n, err
}

// capWriter keeps the first max bytes and discards the rest, so a verbose
// stderr neither grows memory nor ends the child.
type capWriter struct {
	buf bytes.Buffer
	max int
}

func (c *capWriter) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// lineSink keeps whole lines up to maxLines and maxBytes, then refuses
// more. A line cut by the byte cap is dropped.
type lineSink struct {
	buf      bytes.Buffer
	lines    int
	maxLines int
	maxBytes int
	partial  []byte
	full     bool
}

func (l *lineSink) Write(p []byte) (int, error) {
	consumed := 0
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			l.partial = append(l.partial, p...)
			if len(l.partial) > l.maxBytes {
				l.full = true
				return consumed, errStop
			}
			return consumed + len(p), nil
		}
		line := p[:i+1]
		if l.lines >= l.maxLines || l.buf.Len()+len(l.partial)+len(line) > l.maxBytes {
			l.full = true
			return consumed, errStop
		}
		l.buf.Write(l.partial)
		l.buf.Write(line)
		l.partial = l.partial[:0]
		l.lines++
		consumed += len(line)
		p = p[i+1:]
	}
	return consumed, nil
}

// finish keeps a final line that ended without a newline.
func (l *lineSink) finish() {
	if len(l.partial) == 0 || l.full {
		return
	}
	if l.lines < l.maxLines && l.buf.Len()+len(l.partial) <= l.maxBytes {
		l.buf.Write(l.partial)
		l.buf.WriteByte('\n')
		l.lines++
	} else {
		l.full = true
	}
	l.partial = nil
}
