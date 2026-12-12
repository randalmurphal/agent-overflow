package app

import (
	"context"
	"fmt"
	"os"
	"testing"

	"agent-overflow/internal/memory"
	"agent-overflow/internal/postshook"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil/testparallel"
	"agent-overflow/internal/wsldistro"
)

// TestMain runs the tests against the shared migrated store template, so the
// suite does not replay every migration per fixture. It leaves the working
// directory where go test started the binary, the package directory: the
// test cache records each file a test opens by that directory, so a test
// reads a file outside the package through reporoot (repo_files_test.go).
// brokenAgyReadOnlyGateEnv, set to "1", makes this test binary's read-only
// gate exit 1 with no output, as a crashed hook does.
const brokenAgyReadOnlyGateEnv = "AO_TEST_BREAK_AGY_READ_ONLY_GATE"

// brokenAgyMemoryHookEnv, set to "1", makes this test binary's agy memory
// hook write a line to stderr and exit 1, as a failed run does.
const brokenAgyMemoryHookEnv = "AO_TEST_BREAK_AGY_MEMORY_HOOK"

func TestMain(m *testing.M) {
	// A session that receives memory runs this binary as its SessionStart
	// hook (os.Executable in readSessionMemory), as main() handles in the
	// shipped binary.
	if len(os.Args) > 1 && os.Args[1] == memory.HookSubcommand {
		os.Exit(memory.RunHook(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// A posts session runs this binary as its turn-end check
	// (app_posts_hooks.go), as main() handles in the shipped binary.
	if len(os.Args) > 1 && os.Args[1] == postshook.Subcommand {
		os.Exit(postshook.Run(os.Args[2:], os.Stdin, os.Stdout))
	}
	// The agy memory tests run this binary as agy (runFakeAgyMemory).
	if len(os.Args) > 1 && os.Args[1] == fakeAgyMemorySubcommand {
		os.Exit(runFakeAgyMemory(os.Args[2:]))
	}
	// An agy process runs this binary as its memory hook
	// (agyProcessHooks), as main() handles in the shipped binary.
	if len(os.Args) > 1 && os.Args[1] == agy.MemoryContextSubcommand {
		// A provider smoke breaks the hook to prove agy fails open
		// (TestProviderSmokeAgyMemoryHookFailsOpen).
		if os.Getenv(brokenAgyMemoryHookEnv) == "1" {
			_, _ = os.Stderr.WriteString(agy.MemoryContextSubcommand + ": broken for the smoke\n")
			os.Exit(1)
		}
		os.Exit(agy.RunMemoryContext(context.Background(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// A read-only agy process runs this binary as its read-only gate
	// (agyProcessHooks), as main() handles in the shipped binary.
	if len(os.Args) > 1 && os.Args[1] == agy.ReadOnlyGateSubcommand {
		// A provider smoke breaks the gate to prove the audit catches a call
		// it let through (TestProviderSmokeAgyReadOnlyBrokenGateIsReported).
		if os.Getenv(brokenAgyReadOnlyGateEnv) == "1" {
			os.Exit(1)
		}
		os.Exit(agy.RunReadOnlyGate(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// A test run started from a terminal inside the app inherits the Windows
	// launcher's exports. Left set, a save or a WSL settings write under test
	// would reach the developer's real Windows Downloads folder or wsl.json.
	// Tests that exercise them set their own values with t.Setenv.
	for _, name := range []string{wsldistro.AppDataEnv, wsldistro.DownloadsEnv} {
		if err := os.Unsetenv(name); err != nil {
			panic(err)
		}
	}
	if err := testparallel.CapDefault(); err != nil {
		panic(err)
	}
	resolved, err := resolveGoEnv()
	if err != nil {
		panic(err)
	}
	goEnv = resolved
	removeHome, err := detachTestProcessHome()
	if err != nil {
		panic(err)
	}
	// The store template and the fixture templates are built in the run's
	// fixture directory, which storetest.Run owns.
	code := guardProviderPath(func() int { return storetest.Run(m) })
	if err := removeHome(); err != nil {
		fmt.Fprintf(os.Stderr, "remove detached test home: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
