// ao-mockforge answers forge CLIs and ssh -G in an isolated boot
// (--harness, --soak). internal/git pins these reads here and identifies which
// one through AO_FORGE_CLI. It holds no forge behavior: it forwards its
// argv, working directory and stdin over the harness control channel and
// prints the harness's answer (internal/harness/forgefake), exiting with
// the answer's status.
//
// Outside a harness, with no control channel in its environment, it
// refuses every invocation. It never falls back to a real CLI.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/harness/control"
)

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// run forwards one invocation. A failure's detail goes to stderr; a run
// whose report stderr does not take exits 1, as the memory hook's does.
func run(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	code, err := forward(argv, stdin, stdout, stderr)
	if err == nil {
		return code
	}
	if _, writeErr := fmt.Fprintf(stderr, "ao-mockforge: %v\n", err); writeErr != nil {
		return 1
	}
	return code
}

// forward asks the harness for the answer and writes it. A non-nil error
// carries the status to exit with and the detail to report.
func forward(argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cli := os.Getenv(gitops.ForgeCLINameEnv)
	if cli == "" && len(argv) > 0 {
		cli = filepath.Base(argv[0])
	}
	args := argv[1:]
	if cli != "gh" && cli != "glab" && cli != "ssh" {
		return 2, fmt.Errorf("%s is unset and argv[0] is %q; run me as gh, glab or ssh", gitops.ForgeCLINameEnv, cli)
	}
	client, ok := control.FromEnv()
	if !ok {
		return 1, fmt.Errorf("%s: no harness control channel (%s, %s); this fake answers only inside an isolated boot",
			formatArgv(cli, args), control.EnvAddr, control.EnvToken)
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return 1, fmt.Errorf("%s: read stdin: %w", formatArgv(cli, args), err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 1, fmt.Errorf("%s: getwd: %w", formatArgv(cli, args), err)
	}
	result, err := client.Forge(control.ForgeCall{CLI: cli, Args: args, Cwd: cwd, Stdin: input, PID: os.Getpid()})
	if err != nil {
		return 1, fmt.Errorf("%s: the harness did not answer: %w", formatArgv(cli, args), err)
	}
	if _, err := stdout.Write(result.Stdout); err != nil {
		return 1, fmt.Errorf("write stdout: %w", err)
	}
	if _, err := io.WriteString(stderr, result.Stderr); err != nil {
		return 1, fmt.Errorf("write stderr: %w", err)
	}
	return result.ExitCode, nil
}

func formatArgv(cli string, args []string) string {
	quoted := make([]string, 0, len(args)+1)
	quoted = append(quoted, cli)
	for _, arg := range args {
		quoted = append(quoted, strconv.Quote(arg))
	}
	return strings.Join(quoted, " ")
}
