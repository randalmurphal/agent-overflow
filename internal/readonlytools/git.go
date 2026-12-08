package readonlytools

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"unicode"

	"agent-overflow/internal/errorsx"
)

const (
	gitOutMax   = 64 << 10
	gitLinesMax = 4000
)

// gitGlobal precedes every subcommand: no pager, no index refresh, pathspecs
// taken literally, and the config entries that run a program neutralized
// (log.showSignature runs gpg.program on every signed commit shown).
var gitGlobal = []string{
	"--no-pager", "--no-optional-locks", "--literal-pathspecs",
	"-c", "core.fsmonitor=false", "-c", "diff.external=", "-c", "core.pager=cat", "-c", "log.showSignature=false",
}

func gitArgv(command string, injected, args []string) []string {
	argv := slices.Concat(gitGlobal, []string{command}, injected, args)
	return slices.Clip(argv)
}

// flagKind is how a flag takes a value.
type flagKind uint8

const (
	// bare takes none.
	bare flagKind = iota
	// valued takes one, as `--flag=v`, `--flag v`, `-Xv` or `-X v`.
	valued
	// optional takes one only as `--flag=v`.
	optional
)

// gitCommand is one allowed subcommand: the exact flags it accepts and the
// flags always placed before the caller's. A flag outside the table is
// refused, which also refuses git's unique-prefix abbreviations of long
// options (`--out` for `--output`).
type gitCommand struct {
	flags    map[string]flagKind
	injected []string
	// numericShort admits `-<n>` (log's count).
	numericShort bool
}

func flagSet(sets ...map[string]flagKind) map[string]flagKind {
	out := map[string]flagKind{}
	for _, set := range sets {
		for k, v := range set {
			out[k] = v
		}
	}
	return out
}

var diffFlags = map[string]flagKind{
	"--stat": optional, "--numstat": bare, "--shortstat": bare, "--name-only": bare, "--name-status": bare,
	"-p": bare, "--patch": bare, "-U": valued, "--unified": valued, "-w": bare, "--ignore-all-space": bare,
	"--word-diff": optional, "--diff-filter": valued, "-M": bare, "--find-renames": optional, "--no-renames": bare,
	"--relative": optional, "--summary": bare,
}

var formatFlags = map[string]flagKind{
	"--oneline": bare, "--format": valued, "--pretty": optional, "--abbrev-commit": bare, "--decorate": optional,
	"--date": valued, "-s": bare, "--no-patch": bare,
}

var noExternal = []string{"--no-ext-diff", "--no-textconv"}

var gitCommands = map[string]gitCommand{
	"status": {flags: map[string]flagKind{
		"-s": bare, "--short": bare, "-b": bare, "--branch": bare, "--porcelain": optional,
		"--untracked-files": optional, "--ignored": bare, "-z": bare,
	}},
	"diff": {flags: flagSet(diffFlags, map[string]flagKind{
		"--cached": bare, "--staged": bare, "--merge-base": bare,
	}), injected: noExternal},
	"log": {flags: flagSet(diffFlags, formatFlags, map[string]flagKind{
		"-n": valued, "--max-count": valued, "--skip": valued, "--since": valued, "--until": valued,
		"--after": valued, "--before": valued, "--author": valued, "--grep": valued, "-i": bare,
		"--regexp-ignore-case": bare, "-S": valued, "-G": valued, "--follow": bare, "--reverse": bare,
		"--first-parent": bare, "--no-merges": bare, "--merges": bare, "--all": bare, "--graph": bare,
	}), injected: noExternal, numericShort: true},
	"show": {flags: flagSet(diffFlags, formatFlags), injected: noExternal},
	"rev-parse": {flags: map[string]flagKind{
		"--abbrev-ref": bare, "--short": optional, "--verify": bare, "--symbolic-full-name": bare,
		"--show-toplevel": bare, "--show-prefix": bare, "--is-inside-work-tree": bare, "-q": bare, "--quiet": bare,
	}},
	"ls-files": {flags: map[string]flagKind{
		"--cached": bare, "--others": bare, "--modified": bare, "--deleted": bare, "--exclude-standard": bare,
		"--stage": bare, "--unmerged": bare, "--full-name": bare, "-z": bare,
	}},
	"blame": {flags: map[string]flagKind{
		"-L": valued, "-w": bare, "-M": bare, "-C": bare, "--porcelain": bare, "--line-porcelain": bare,
		"-e": bare, "--show-email": bare, "-s": bare, "-l": bare, "--date": valued,
	}, injected: []string{"--no-textconv"}},
	// branch lists only: --list is always placed first, so a positional is
	// a pattern and never a new branch's name.
	"branch": {flags: map[string]flagKind{
		"-a": bare, "--all": bare, "-r": bare, "--remotes": bare, "-v": bare, "-vv": bare, "--verbose": bare,
		"--contains": valued, "--no-contains": valued, "--merged": optional, "--no-merged": optional,
		"--points-at": valued, "--sort": valued, "--format": valued, "--show-current": bare,
	}, injected: []string{"--list"}},
}

func gitCommandNames() []string {
	names := make([]string, 0, len(gitCommands))
	for name := range gitCommands {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

type gitArgs struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func runGitRead(ctx context.Context, _ toolEnv, root Root, raw json.RawMessage) (string, error) {
	var in gitArgs
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	// Outside a repository git diff compares two paths as plain files
	// (an implicit --no-index), which no argument check here governs.
	if !root.isRepo() {
		return "", errorsx.Public(codeInvalid, "The workspace is not a git repository.", nil)
	}
	argv, err := gitReadArgv(root, in.Command, in.Args)
	if err != nil {
		return "", err
	}
	out := &lineSink{maxLines: gitLinesMax, maxBytes: gitOutMax}
	res := runChild(ctx, root, out, func(ctx context.Context) *exec.Cmd {
		return exec.CommandContext(ctx, "git", argv...)
	})
	switch {
	case res.stopped:
	case ctx.Err() != nil:
		return "", ctx.Err()
	case res.timedOut:
		return "", errorsx.Public(codeFailed, "git timed out.", res.err)
	case res.err != nil:
		msg := "git " + in.Command + " failed"
		if res.stderr != "" {
			msg += ": " + res.stderr
		}
		return "", errorsx.Public(codeFailed, msg, res.err)
	default:
		out.finish()
	}
	return reply(fmt.Sprintf("git %s: %s", in.Command, plural(out.lines, "line", "lines")), out.full, out.buf.String()), nil
}

// gitReadArgv validates one git_read call and returns git's argv. Flags must
// be on the command's list; a value is attached to its flag so git never
// reads it as another option. A positional before `--` is a revision, a
// branch pattern or a path: it may not start with `-`, and read as a path
// it must stay inside the workspace through any symlink, as every
// argument after `--` must.
func gitReadArgv(root Root, command string, args []string) ([]string, error) {
	spec, ok := gitCommands[command]
	if !ok {
		return nil, errorsx.Public(codeInvalid, "command must be one of: "+strings.Join(gitCommandNames(), ", ")+".", nil)
	}
	var out, paths []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.ContainsFunc(arg, func(r rune) bool { return r == 0 || unicode.IsControl(r) && r != '\t' }) {
			return nil, errorsx.Public(codeInvalid, "Arguments may not contain control characters.", nil)
		}
		if arg == "--" {
			for _, p := range args[i+1:] {
				rel, err := root.RelPathspec(p)
				if err != nil {
					return nil, err
				}
				paths = append(paths, rel.slash)
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if _, err := root.RelPathspec(arg); arg == "-" || err != nil {
				return nil, errorsx.Public(codeInvalid, fmt.Sprintf("%q is not a revision or a path inside this workspace.", arg), err)
			}
			out = append(out, arg)
			continue
		}
		if spec.numericShort && len(arg) > 1 && strings.Trim(arg[1:], "0123456789") == "" {
			out = append(out, arg)
			continue
		}
		token, flag, value, err := splitFlag(spec, arg, args, &i)
		if err != nil {
			return nil, err
		}
		if (flag == "--format" || flag == "--pretty") && strings.Contains(value, "%G") {
			return nil, errorsx.Public(codeInvalid, "Signature placeholders (%G) are not available.", nil)
		}
		out = append(out, token)
	}
	injected := spec.injected
	if command == "branch" && slices.Contains(out, "--show-current") {
		if len(out) != 1 || len(paths) != 0 {
			return nil, errorsx.Public(codeInvalid, "--show-current takes no other arguments.", nil)
		}
		injected = nil
	}
	if len(paths) > 0 {
		out = append(append(out, "--"), paths...)
	}
	return gitArgv(command, injected, out), nil
}

// splitFlag checks arg against the command's flags and returns the token
// git receives, with any value attached (`--flag=v`, `-Xv`), plus the flag
// and value. A valued flag written without its value takes the next
// argument, whatever it looks like.
func splitFlag(spec gitCommand, arg string, args []string, i *int) (token, flag, value string, err error) {
	next := func(flag string) (string, error) {
		if *i+1 >= len(args) {
			return "", errorsx.Public(codeInvalid, flag+" needs a value.", nil)
		}
		*i++
		return args[*i], nil
	}
	if strings.HasPrefix(arg, "--") {
		flag, value, hasValue := strings.Cut(arg, "=")
		switch kind, ok := spec.flags[flag]; {
		case !ok || kind == bare && hasValue:
			return "", "", "", refuseFlag(spec, arg)
		case kind == valued && !hasValue:
			if value, err = next(flag); err != nil {
				return "", "", "", err
			}
			return flag + "=" + value, flag, value, nil
		}
		return arg, flag, value, nil
	}
	if kind, ok := spec.flags[arg]; ok && kind == bare {
		return arg, arg, "", nil
	}
	flag, value = arg[:2], arg[2:]
	if kind, ok := spec.flags[flag]; !ok || kind != valued {
		return "", "", "", refuseFlag(spec, arg)
	}
	if value == "" {
		if value, err = next(flag); err != nil {
			return "", "", "", err
		}
	}
	return flag + value, flag, value, nil
}

func refuseFlag(spec gitCommand, flag string) error {
	allowed := make([]string, 0, len(spec.flags))
	for name := range spec.flags {
		allowed = append(allowed, name)
	}
	slices.Sort(allowed)
	return errorsx.Public(codeInvalid, fmt.Sprintf("%q is not allowed here. Allowed flags: %s.", flag, strings.Join(allowed, " ")), nil)
}
