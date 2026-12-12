package agy

import (
	"context"
	"os"
	"testing"

	"agent-overflow/internal/testutil/providerpath"
)

func TestMain(m *testing.M) {
	// TestReadOnlyGateHookCommandRunsTheGateThroughAShell runs this binary
	// as the read-only gate, as main() handles in the shipped binary.
	if len(os.Args) > 1 && os.Args[1] == ReadOnlyGateSubcommand {
		os.Exit(RunReadOnlyGate(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// TestMemoryContextHookCommandRunsThroughAShell runs this binary as
	// the memory hook.
	if len(os.Args) > 1 && os.Args[1] == MemoryContextSubcommand {
		os.Exit(RunMemoryContext(context.Background(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// TestConversationDBLookupsKeepThisProcessesWALReadLock runs this
	// binary as another process checkpointing a conversation DB.
	if len(os.Args) > 2 && os.Args[1] == checkpointRestartArg {
		os.Exit(runCheckpointRestart(os.Args[2]))
	}
	os.Exit(providerpath.Run(m))
}
