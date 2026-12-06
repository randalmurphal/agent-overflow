package waitfor

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestUntil(t *testing.T) {
	t.Run("immediate", func(t *testing.T) {
		calls := 0
		Until(t, "immediate condition", func() bool { calls++; return true })
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
	})
	t.Run("polls", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			Within(t, time.Second, "eventual condition", func() bool { calls++; return calls == 3 })
			if calls != 3 {
				t.Fatalf("calls = %d, want 3", calls)
			}
		})
	})
}

func TestWithinTimeout(t *testing.T) {
	if os.Getenv("AO_WAITFOR_TIMEOUT_CHILD") == "1" {
		synctest.Test(t, func(t *testing.T) {
			Within(t, 3*time.Millisecond, "named condition", func() bool { return false })
		})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWithinTimeout$")
	cmd.Env = append(os.Environ(), "AO_WAITFOR_TIMEOUT_CHILD=1")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("timeout child unexpectedly passed")
	}
	if !strings.Contains(string(output), "timed out waiting for named condition after 3ms") {
		t.Fatalf("missing timeout message: %s", output)
	}
}
