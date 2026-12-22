package supervise

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The lines go on while a restore reports no bytes, as during its fsync, are
// paced however often it does report, and end with it.
func TestRestoreProgressIsLoggedAtItsIntervalUntilTheRestoreEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lines []string
		progress, stop := LogRestoreProgress(func(format string, args ...any) {
			lines = append(lines, strings.TrimPrefix(fmt.Sprintf(format, args...), "supervise: finishing an interrupted restore of the database: "))
		})
		synctest.Sleep(time.Minute)
		if len(lines) != 0 {
			t.Fatalf("logged %q with no restore", lines)
		}
		for done := range int64(1000) {
			progress((done+1)<<20, 1000<<20)
		}
		synctest.Sleep(2 * restoreLogInterval)
		want := []string{"1 MB of 1000 MB copied", "1000 MB of 1000 MB copied", "1000 MB of 1000 MB copied"}
		if !slices.Equal(lines, want) {
			stop()
			t.Fatalf("lines = %q, want %q", lines, want)
		}
		stop()
		synctest.Sleep(time.Minute)
		if len(lines) != len(want) {
			t.Fatalf("logged %q after the restore ended", lines[len(want):])
		}
	})
}
