package wsllauncher

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"agent-overflow/internal/startupprogress"
	"agent-overflow/internal/supervise"
)

// updatePayloadTimeout bounds one payload file operation inside the distro.
const updatePayloadTimeout = 2 * time.Minute

// UpdatePayloads is the WSL half of UpdateHost: update commands and payload
// files inside a distro, through wsl.exe. Runner's settings apply to every
// command; its Distro is the one each call names.
type UpdatePayloads struct {
	Runner UpdateCommandRunner
}

// RunCommand runs one update command of the backend at payload.
func (p UpdatePayloads) RunCommand(ctx context.Context, distro, payload, command string, args []string, onProgress func(startupprogress.Progress)) (supervise.UpdateEvent, error) {
	runner := p.Runner
	runner.Distro = distro
	return runner.Run(ctx, payload, command, args, onProgress)
}

// CommitPayload renames the staged payload over the stable path. Both are on
// the distro's filesystem, so the rename is atomic, and a staged payload that
// is already gone was moved by an earlier commit.
func (p UpdatePayloads) CommitPayload(ctx context.Context, record supervise.LauncherRecord) error {
	return p.shell(ctx, record.Distro, `if [ -e "$1" ]; then mv -f -- "$1" "$2"; fi`, record.StagedPayload, record.StablePayload)
}

// RemoveStagedPayload deletes the staged payload if it is present.
func (p UpdatePayloads) RemoveStagedPayload(ctx context.Context, record supervise.LauncherRecord) error {
	return p.shell(ctx, record.Distro, `rm -f -- "$1"`, record.StagedPayload)
}

// Preflight asks the backend at payload what it is.
func (p UpdatePayloads) Preflight(ctx context.Context, distro, payload string) (supervise.Preflight, error) {
	ctx, cancel := context.WithTimeout(ctx, updatePayloadTimeout)
	defer cancel()
	out, err := p.output(ctx, distro, payload, supervise.PreflightSubcommand)
	if err != nil {
		return supervise.Preflight{}, err
	}
	return supervise.ParsePreflight(out)
}

// shell runs script with /bin/sh inside the distro. The paths are
// positional arguments, never spliced into the script.
func (p UpdatePayloads) shell(ctx context.Context, distro, script string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, updatePayloadTimeout)
	defer cancel()
	_, err := p.output(ctx, distro, append([]string{"/bin/sh", "-c", "set -e; " + script, "agent-overflow-update"}, args...)...)
	return err
}

func (p UpdatePayloads) output(ctx context.Context, distro string, argv ...string) (string, error) {
	if distro == "" {
		return "", fmt.Errorf("wsllauncher: no distro to run %s in", argv[0])
	}
	runner := p.Runner.Command
	if runner == nil {
		runner = exec.CommandContext
	}
	cmd := runner(ctx, "wsl.exe", append([]string{"-d", distro, "--exec"}, argv...)...)
	hideConsole(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("wsl.exe %s: %w (stderr: %s)", strings.Join(argv, " "), err, DecodeWSLText(stderr.Bytes()))
	}
	return string(out), nil
}

// installPayloadScript creates the parent directory $1, copies $2 to the
// temporary $3, marks it executable and renames it over $4, removing the
// temporary file if any step fails. The paths are positional arguments,
// never spliced into the script.
const installPayloadScript = `set -e; mkdir -p -- "$1"; rm -f -- "$3"; trap 'rm -f -- "$3"' EXIT; ` +
	`cp -- "$2" "$3"; chmod -- +x "$3"; mv -f -- "$3" "$4"; trap - EXIT`

// installPayloadArgv is the /bin/sh command line that installs the payload
// at wslHostPath (the Windows file, seen from the distro) as wslPath,
// staged through tmpPath beside it.
func installPayloadArgv(wslHostPath, wslPath, tmpPath string) []string {
	return []string{"/bin/sh", "-c", installPayloadScript, "agent-overflow-install", parentDir(wslPath), wslHostPath, tmpPath, wslPath}
}

// parentDir returns the parent of a Linux-style path. filepath.Dir uses
// backslashes on Windows; the WSL-side path needs POSIX semantics.
func parentDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			if i == 0 {
				return "/"
			}
			return p[:i]
		}
	}
	return "."
}
