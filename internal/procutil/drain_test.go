package procutil

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestRunDrainedHelperBlocks is the child of the test below, not a test. It
// runs until its standard input ends, which the parent holds open.
func TestRunDrainedHelperBlocks(t *testing.T) {
	if os.Getenv("PROCUTIL_TEST_BLOCK") != "1" {
		t.Skip("helper process")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// TestRunDrainedReportsTheContextThatKilledTheProcess: a process the
// context killed before it exited reports the context's error, not only its
// "signal: killed" exit. Once it is dead its pipes are at EOF, so the drain
// can finish before it looks at the context: each run here is a draw of
// that order.
func TestRunDrainedReportsTheContextThatKilledTheProcess(t *testing.T) {
	for range 40 {
		stdin, held, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunDrainedHelperBlocks$")
		cmd.Env = append(os.Environ(), "PROCUTIL_TEST_BLOCK=1")
		cmd.Stdin = stdin
		err = RunDrained(ctx, cmd, nil, nil, time.Minute)
		cancel()
		if closeErr := errors.Join(stdin.Close(), held.Close()); closeErr != nil {
			t.Fatal(closeErr)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunDrained of a process the context killed = %v, want the context's error", err)
		}
	}
}
