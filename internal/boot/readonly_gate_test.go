package boot

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/provider/agy"
)

// A read-only agy process runs this executable with
// agy.ReadOnlyGateSubcommand before every tool call. Main answers it as the
// gate, before any boot: a write is denied with the gate's reason.
func TestMainAnswersTheReadOnlyGate(t *testing.T) {
	if os.Getenv("AO_TEST_READ_ONLY_GATE") == "1" {
		os.Args = []string{os.Args[0], agy.ReadOnlyGateSubcommand}
		mainForTest()
		os.Exit(99)
	}
	kerneltest.IsolateSpawns(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestMainAnswersTheReadOnlyGate$")
	// AO_IN_SESSION keeps a Main that missed the gate from booting anything.
	cmd.Env = append(os.Environ(), "AO_TEST_READ_ONLY_GATE=1", "AO_IN_SESSION=1")
	cmd.Stdin = strings.NewReader(`{"toolCall":{"name":"write_file"}}`)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("gate run: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	var decision struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &decision); err != nil {
		t.Fatalf("gate output %q: %v (stderr %s)", stdout.String(), err, stderr.String())
	}
	if want := agy.ReadOnlyVerdictFor("write_file").Reason; decision.Decision != "deny" || decision.Reason != want {
		t.Fatalf("gate decision = %+v, want deny with %q", decision, want)
	}
}
