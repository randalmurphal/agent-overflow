package wsllauncher

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// startingChild is a child's two streams over a fake clock, and what
// awaitBootstrap logged of them.
type startingChild struct {
	t                  *testing.T
	stdoutR, stderrR   *io.PipeReader
	stdout, stderr     *io.PipeWriter
	mu                 sync.Mutex
	lines              []string
	started, waitEnded time.Time
	bs                 Bootstrap
	err                error
	returned           chan struct{}
}

func awaitChild(ctx context.Context, t *testing.T) *startingChild {
	c := &startingChild{t: t, started: time.Now(), returned: make(chan struct{})}
	c.stdoutR, c.stdout = io.Pipe()
	c.stderrR, c.stderr = io.Pipe()
	go func() {
		defer close(c.returned)
		c.bs, c.err = awaitBootstrap(ctx, c.stdoutR, c.stderrR, DefaultBootstrapPrefix, DefaultBootstrapIdleTimeout, func(stream, line string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.lines = append(c.lines, stream+": "+line)
		})
		c.waitEnded = time.Now()
	}()
	return c
}

func (c *startingChild) write(w io.Writer, text string) {
	c.t.Helper()
	if _, err := io.WriteString(w, text); err != nil {
		c.t.Fatalf("the launcher stopped reading: %v", err)
	}
}

// wantEnd waits for the wait to end and checks when it did, and why.
func (c *startingChild) wantEnd(after time.Duration, reason string) {
	c.t.Helper()
	<-c.returned
	if got := c.waitEnded.Sub(c.started); got != after {
		c.t.Errorf("the wait ended after %s (%v), want %s", got, c.err, after)
	}
	if c.err == nil || !strings.Contains(c.err.Error(), reason) {
		c.t.Errorf("err = %v, want %q", c.err, reason)
	}
}

// close ends both streams, as the caller of a failed wait does.
func (c *startingChild) close() {
	closeForTest(c.t, c.stdoutR)
	closeForTest(c.t, c.stderrR)
}

func TestTheBootstrapWaitEndsAfterTheIdleTimeoutOfSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := awaitChild(t.Context(), t)
		c.wantEnd(45*time.Second, "the backend wrote nothing for 45s")
		c.close()
	})
}

// Bytes on either stream extend the wait, before they make a line.
func TestTheBootstrapWaitIsExtendedByEitherStream(t *testing.T) {
	for _, name := range []string{"stdout", "stderr"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := awaitChild(t.Context(), t)
				stream := map[string]io.Writer{"stdout": c.stdout, "stderr": c.stderr}[name]
				for range 3 {
					synctest.Sleep(44 * time.Second)
					c.write(stream, ".")
				}
				c.wantEnd(3*44*time.Second+45*time.Second, "the backend wrote nothing for 45s")
				c.close()
			})
		})
	}
}

// A backend that finishes a long restore first is waited for, and both its
// streams are read for as long as it runs.
func TestTheBootstrapWaitCoversALongRestoreAndTheDrainGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := awaitChild(t.Context(), t)
		for range 24 {
			synctest.Sleep(5 * time.Second)
			c.write(c.stderr, "restoring\n")
		}
		c.write(c.stdout, "\n"+testBootstrap)
		<-c.returned
		if c.err != nil || c.bs.Port != 54321 {
			t.Fatalf("bootstrap = %+v, %v", c.bs, c.err)
		}
		// Past every bound of the wait.
		synctest.Sleep(time.Hour)
		c.write(c.stdout, "later\n")
		c.write(c.stderr, "later\n")
		closeForTest(t, c.stdout)
		closeForTest(t, c.stderr)
		synctest.Wait()
		if !slices.Contains(c.lines, "stdout: later") || !slices.Contains(c.lines, "stderr: later") {
			t.Fatalf("lines = %q", c.lines)
		}
	})
}

func TestTheBootstrapWaitEndsAtItsCeilingWhateverIsWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := awaitChild(t.Context(), t)
		chatter := make(chan struct{})
		go func() {
			defer close(chatter)
			for {
				synctest.Sleep(7 * time.Second)
				if _, err := io.WriteString(c.stderr, "still here\n"); err != nil {
					return
				}
			}
		}()
		c.wantEnd(10*time.Minute, "the backend was still starting after 10m0s")
		c.close()
		<-chatter
	})
}

func TestTheBootstrapWaitEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := awaitChild(ctx, t)
		synctest.Sleep(3 * time.Second)
		cancel()
		c.wantEnd(3*time.Second, "waiting for bootstrap")
		if !errors.Is(c.err, context.Canceled) {
			t.Fatalf("err = %v", c.err)
		}
		c.close()
	})
}

// A child that exits is not waited for, but why it exited is logged first:
// its stderr is read to its end before the caller reaps it, for a moment.
func TestAChildThatExitsHasItsReasonLoggedBeforeTheWaitReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := awaitChild(t.Context(), t)
		closeForTest(t, c.stdout)
		synctest.Sleep(time.Second)
		c.write(c.stderr, utf16LE("Wsl/Service/0x8007274c\r\n"))
		closeForTest(t, c.stderr)
		c.wantEnd(time.Second, "child closed stdout before printing bootstrap")
		if !slices.Equal(c.lines, []string{"stderr: Wsl/Service/0x8007274c"}) {
			t.Fatalf("lines = %q", c.lines)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		c := awaitChild(t.Context(), t)
		closeForTest(t, c.stdout)
		c.wantEnd(childExitConfirmWindow, "its stderr is still open")
		c.close()
	})
}
