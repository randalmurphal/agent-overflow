package agy

import (
	"os"
	"testing"

	"agent-overflow/internal/testutil/providerpath"
)

func TestMain(m *testing.M) {
	// TestReadOnlyGateHooksCommandRunsTheGateThroughAShell runs this binary
	// as the read-only gate, as main() handles in the shipped binary.
	if len(os.Args) > 1 && os.Args[1] == ReadOnlyGateSubcommand {
		os.Exit(RunReadOnlyGate(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(providerpath.Run(m))
}
