package editor

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Use an SSH config name so authentication, ports and proxies stay in SSH.
// A peer supplies file paths, never CLI flags, an authority or a local path.
var sshAlias = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,254}$`)

func OpenSSH(ctx context.Context, e *Editor, alias, workspace, file string, line, col int) error {
	if e == nil || !e.Available || e.ResolvedPath == "" {
		return ErrNoEditor
	}
	args, err := sshArgs(e, alias, workspace, file, line, col)
	if err != nil {
		return err
	}
	return launch(ctx, e, args)
}

func sshArgs(e *Editor, alias, workspace, file string, line, col int) ([]string, error) {
	if !sshAlias.MatchString(alias) {
		return nil, errors.New("choose an SSH host alias from this computer's SSH config")
	}
	if strings.ContainsAny(workspace+file, "\x00\r\n") || strings.HasPrefix(file, "//") ||
		(workspace == "" && !path.IsAbs(file)) ||
		(workspace != "" && (!path.IsAbs(workspace) || strings.HasPrefix(workspace, "//"))) {
		return nil, errors.New("invalid SSH workspace or file path")
	}
	if workspace != "" {
		workspace = path.Clean(workspace)
	}
	if file != "" {
		if file == "~" || strings.HasPrefix(file, "~/") {
			return nil, errors.New("use a workspace path or an absolute remote path")
		}
		relative := !path.IsAbs(file)
		if relative {
			file = path.Join(workspace, file)
		}
		file = path.Clean(file)
		if file == workspace || file == "/" {
			return nil, errors.New("expected a file path")
		}
		if !strings.HasPrefix(file, strings.TrimSuffix(workspace, "/")+"/") {
			if relative {
				return nil, errors.New("file is outside this SSH workspace")
			}
			// A prompt or workflow file can live outside the checkout.
			// Do not open its parent as a trusted folder.
			workspace = ""
		}
	}
	positioned := file != "" && line > 0
	if positioned {
		file += fmt.Sprintf(":%d:%d", line, max(1, col))
	}
	uri := func(scheme, host, name string) string {
		return (&url.URL{Scheme: scheme, Host: host, Path: name}).String()
	}
	// Include the checkout with an in-project file so the editor can
	// match its window. A file alone can become a separate Zed project.
	var args []string
	switch e.ID {
	case "code", "code-insiders", "cursor", "windsurf", "codium":
		authority := "ssh-remote+" + alias
		if workspace != "" {
			args = []string{"--folder-uri", uri("vscode-remote", authority, workspace)}
		}
		if file != "" {
			if positioned {
				args = append(args, "--goto")
			}
			args = append(args, "--file-uri", uri("vscode-remote", authority, file))
		}
	case "zed":
		if workspace != "" {
			args = append(args, uri("ssh", alias, workspace))
		}
		if file != "" {
			args = append(args, uri("ssh", alias, file))
		}
	default:
		return nil, fmt.Errorf("%s does not support opening SSH workspaces here. Choose VS Code or Zed", e.Name)
	}
	return args, nil
}
