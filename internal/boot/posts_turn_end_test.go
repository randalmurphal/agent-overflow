package boot

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/postshook"
)

// A posts session's provider runs this executable with
// postshook.Subcommand at every turn end. Main answers it as the turn-end
// check, before any boot: one whose grant cannot be read prints nothing
// and exits 0, which lets the turn end.
func TestMainAnswersTheTurnEndCheck(t *testing.T) {
	if grant := os.Getenv("AO_TEST_POSTS_TURN_END"); grant != "" {
		os.Args = []string{os.Args[0], postshook.Subcommand, grant}
		mainForTest()
		os.Exit(99)
	}
	kerneltest.IsolateSpawns(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestMainAnswersTheTurnEndCheck$")
	// AO_IN_SESSION keeps a Main that missed the check from booting anything.
	cmd.Env = append(os.Environ(), "AO_TEST_POSTS_TURN_END="+filepath.Join(t.TempDir(), "missing.json"), "AO_IN_SESSION=1")
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"Stop"}`)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("check run: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("the check printed %q", stdout.String())
	}
}
