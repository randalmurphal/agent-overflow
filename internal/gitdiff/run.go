package gitdiff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"agent-overflow/internal/appimage"
	"agent-overflow/internal/gitenv"
	"agent-overflow/internal/procutil"
)

// gitPipeWaitDelay is how long a run waits on an empty output pipe that a
// process git started still holds after git exits.
var gitPipeWaitDelay = time.Second

// defaultGitTimeout matches git.Core's 45s default subprocess deadline so
// bounded helpers such as ShowFileAtCommit cannot hang indefinitely when
// invoked without an explicit deadline on ctx.
var defaultGitTimeout = 45 * time.Second

// ErrOutputLimitExceeded is returned by runGitLimited when git stdout exceeds
// the caller's byte cap and the subprocess is cancelled early.
var ErrOutputLimitExceeded = errors.New("gitdiff: output exceeds byte limit")

type limitedWriter struct {
	limit    int64
	buf      bytes.Buffer
	exceeded bool
	onExceed func()
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.limit <= 0 {
		return w.buf.Write(p)
	}
	if w.exceeded {
		return len(p), nil
	}
	remaining := w.limit - int64(w.buf.Len())
	if int64(len(p)) <= remaining {
		return w.buf.Write(p)
	}
	if remaining > 0 {
		_, _ = w.buf.Write(p[:remaining])
	}
	w.exceeded = true
	if w.onExceed != nil {
		w.onExceed()
	}
	return len(p), nil
}

// runGitLimited runs `git <args>` while capping buffered stdout at maxBytes.
// When maxBytes > 0 and stdout exceeds maxBytes, the subprocess context is
// cancelled immediately so unbounded blobs are never buffered into memory.
func runGitLimited(
	ctx context.Context,
	workspace string,
	extraEnv []string,
	maxBytes int64,
	allowNonZero bool,
	args ...string,
) (stdout, stderr string, code int, err error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && defaultGitTimeout > 0 {
		var timeoutCancel context.CancelFunc
		ctx, timeoutCancel = context.WithTimeout(ctx, defaultGitTimeout)
		defer timeoutCancel()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", args...)
	cmd.Dir = workspace
	cmd.Env = gitEnv(extraEnv)
	out := &limitedWriter{limit: maxBytes, onExceed: cancel}
	errBuf := &boundedBuffer{limit: maxStreamStderrBytes}
	runErr := procutil.RunDrained(runCtx, cmd, out, errBuf, gitPipeWaitDelay)
	if out.exceeded {
		return "", errBuf.String(), 0, fmt.Errorf("%w (%d bytes)", ErrOutputLimitExceeded, maxBytes)
	}
	stdout = out.buf.String()
	stderr = errBuf.String()
	code, err = gitResult(ctx, runErr, allowNonZero, args, stderr)
	return stdout, stderr, code, err
}

// runGit runs `git <args>` with the given extra env vars. allowNonZero lets
// the caller handle exit codes without this helper treating them as errors —
// useful for probes (`rev-parse --verify`) and for `diff --no-index` which
// exits 1 when files differ.
func runGit(
	ctx context.Context,
	workspace string,
	extraEnv []string,
	allowNonZero bool,
	args ...string,
) (stdout, stderr string, code int, err error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workspace
	cmd.Env = gitEnv(extraEnv)
	var out, errBuf strings.Builder
	runErr := procutil.RunDrained(ctx, cmd, &out, &errBuf, gitPipeWaitDelay)
	stdout = out.String()
	stderr = errBuf.String()
	code, err = gitResult(ctx, runErr, allowNonZero, args, stderr)
	return stdout, stderr, code, err
}

func runGitWithStdin(
	ctx context.Context,
	workspace string,
	extraEnv []string,
	stdin []byte,
	allowNonZero bool,
	args ...string,
) (stdout, stderr string, code int, err error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workspace
	cmd.Env = gitEnv(extraEnv)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errBuf strings.Builder
	runErr := procutil.RunDrained(ctx, cmd, &out, &errBuf, gitPipeWaitDelay)
	stdout = out.String()
	stderr = errBuf.String()
	code, err = gitResult(ctx, runErr, allowNonZero, args, stderr)
	return stdout, stderr, code, err
}

// gitResult classifies a finished run. allowNonZero excuses only git's own
// exit status: a run the context ended is an error whatever git exited
// with, because a killed probe is not a negative answer.
func gitResult(ctx context.Context, runErr error, allowNonZero bool, args []string, stderr string) (int, error) {
	if runErr == nil {
		return 0, nil
	}
	code := 0
	if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
		code = exitErr.ExitCode()
		if allowNonZero && ctx.Err() == nil {
			return code, nil
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return code, fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
	}
	return code, fmt.Errorf("git %s: exit=%d: %s: %w",
		strings.Join(args, " "), code, strings.TrimSpace(stderr), runErr)
}

// gitEnv strips diff-driver overrides so user config can't inject an
// external command into automatic diff runs, closes every credential
// prompt (a diff in a partial clone fetches the objects it lacks), then
// appends extraEnv. The inherited base is scrubbed of AppImage launch
// artifacts like every other child environment (see internal/appimage).
func gitEnv(extraEnv []string) []string {
	base := appimage.Scrub(os.Environ())
	env := make([]string, 0, len(base)+len(extraEnv)+2)
	for _, entry := range base {
		if strings.HasPrefix(entry, "GIT_EXTERNAL_DIFF=") || strings.HasPrefix(entry, "GIT_DIFF_OPTS=") {
			continue
		}
		env = append(env, entry)
	}
	env = gitenv.NonInteractive(append(env, "GIT_EXTERNAL_DIFF=", "GIT_DIFF_OPTS="))
	return append(env, extraEnv...)
}
