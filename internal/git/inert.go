package git

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// Inert git runs a command over content another computer chose without
// running anything that configuration could attach to it: no hook (the
// repository's, a global or system one, or one a hooksPath finds inside the
// checkout, the reference-transaction hook included), no fsmonitor, and no
// checkout filter. Global and system configuration are not read at all;
// the repository's own configuration still supplies its objects and refs,
// and every filter driver it names is replaced by none.

// inertEnv keeps global and system configuration out of an inert command.
var inertEnv = []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}

// inertConfig is the `-c` prefix of an inert command in cwd's repository:
// hooks and fsmonitor off, and each filter driver the repository's own
// configuration defines emptied and made optional, so a checkout or index
// update runs no smudge, clean or process filter.
func (c *Core) inertConfig(ctx context.Context, cwd string) ([]string, error) {
	args := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}
	result, err := c.runSpec(commandSpec{ctx: ctx, binary: "git", cwd: cwd, extraEnv: inertEnv,
		args: []string{"config", "--includes", "--null", "--name-only", "--get-regexp", `^filter\.`}})
	if err != nil {
		return nil, err
	}
	switch result.exitCode {
	case 0:
	case 1:
		// No filter is configured.
		return args, nil
	default:
		return nil, fmt.Errorf("read the repository's filters: %s", strings.TrimSpace(result.stderr))
	}
	seen := map[string]bool{}
	for _, name := range strings.Split(result.stdout, "\x00") {
		name = strings.TrimSpace(name)
		dot := strings.LastIndexByte(name, '.')
		if !strings.HasPrefix(name, "filter.") || dot <= len("filter.") {
			continue
		}
		driver := name[len("filter."):dot]
		if seen[driver] {
			continue
		}
		seen[driver] = true
		for _, key := range []string{"smudge=", "clean=", "process=", "required=false"} {
			args = append(args, "-c", "filter."+driver+"."+key)
		}
	}
	return args, nil
}

// executeInert runs one inert git command in cwd. A nil ctx is the default
// bound, as for Execute.
func (c *Core) executeInert(ctx context.Context, cwd string, args ...string) (stdout, stderr string, err error) {
	prefix, err := c.inertConfig(ctx, cwd)
	if err != nil {
		return "", "", err
	}
	return c.executeSpec(commandSpec{ctx: ctx, binary: "git", cwd: cwd, extraEnv: inertEnv, args: append(prefix, args...)})
}

// ExecuteInert runs one inert git command in cwd, for a ref or branch change
// another computer's work asks for.
func (c *Core) ExecuteInert(ctx context.Context, cwd string, args ...string) (stdout, stderr string, err error) {
	return c.executeInert(ctx, cwd, args...)
}
