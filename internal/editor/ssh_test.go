package editor

import (
	"slices"
	"testing"
)

func TestSSHEditorArguments(t *testing.T) {
	const root = "/work/a #1"
	for _, tc := range []struct {
		id, file string
		style    LaunchStyle
		want     []string
	}{
		{"code", "", LaunchStyleGoto, []string{"--folder-uri", "vscode-remote://ssh-remote+air/work/a%20%231"}},
		{"code", "/repo2/foo", LaunchStyleGoto, []string{"--goto", "--file-uri", "vscode-remote://ssh-remote+air/repo2/foo:42:7"}},
		{"cursor", "src/a?.go", LaunchStyleGoto, []string{"--folder-uri", "vscode-remote://ssh-remote+air/work/a%20%231", "--goto", "--file-uri", "vscode-remote://ssh-remote+air/work/a%20%231/src/a%3F.go:42:7"}},
		{"zed", "", LaunchStylePathLineColumn, []string{"ssh://air/work/a%20%231"}},
		{"zed", root + "/-x", LaunchStylePathLineColumn, []string{"ssh://air/work/a%20%231", "ssh://air/work/a%20%231/-x:42:7"}},
		{"zed", "/elsewhere/a?.go", LaunchStylePathLineColumn, []string{"ssh://air/elsewhere/a%3F.go:42:7"}},
	} {
		args, err := sshArgs(&Editor{ID: tc.id, LaunchStyle: tc.style}, "air", root, tc.file, 42, 7)
		if err != nil || !slices.Equal(args, tc.want) {
			t.Errorf("%s: %q, %v", tc.id, args, err)
		}
	}
	for _, tc := range []struct{ id, alias, root, file string }{
		{"code", "-oProxy", "/repo", "x"}, {"code", "other/path", "/repo", "x"}, {"code", "air", "/repo", "../outside"}, {"zed", "air", "", "relative"}, {"subl", "air", "/repo", "x"}, {"code", "air", "relative", "x"}, {"zed", "air", "/repo", "~/secret"},
	} {
		if _, err := sshArgs(&Editor{ID: tc.id}, tc.alias, tc.root, tc.file, 0, 0); err == nil {
			t.Errorf("accepted %+v", tc)
		}
	}
}
