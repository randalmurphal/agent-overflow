package app

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCleanupStackAddIgnoresNil(t *testing.T) {
	t.Parallel()
	var s cleanupStack
	s.Add(nil)
	if len(s) != 0 {
		t.Fatalf("len(s) = %d, want 0: nil cleanup must be dropped", len(s))
	}
}

func TestCleanupStackRunReverseOrder(t *testing.T) {
	t.Parallel()
	order := []string{}
	var s cleanupStack
	s.Add(func() error { order = append(order, "first"); return nil })
	s.Add(func() error { order = append(order, "second"); return nil })
	s.Add(func() error { order = append(order, "third"); return nil })

	if err := s.Run(); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	want := []string{"third", "second", "first"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestCleanupStackRunJoinsErrors(t *testing.T) {
	t.Parallel()
	first := errors.New("first cleanup err")
	third := errors.New("third cleanup err")
	var s cleanupStack
	s.Add(func() error { return first })
	s.Add(func() error { return nil })
	s.Add(func() error { return third })

	err := s.Run()
	if !errors.Is(err, first) || !errors.Is(err, third) {
		t.Fatalf("Run() = %v, want both causes joined", err)
	}
}

func TestCleanupStackRunEmpty(t *testing.T) {
	t.Parallel()
	var s cleanupStack
	if err := s.Run(); err != nil {
		t.Fatalf("empty cleanupStack.Run() = %v, want nil", err)
	}
}

func TestRunCloseTasksNoTasks(t *testing.T) {
	t.Parallel()
	if errs := runCloseTasks(nil, time.Second); errs != nil {
		t.Fatalf("runCloseTasks(nil) = %v, want nil", errs)
	}
}

func TestRunCloseTasksAllSucceed(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	tasks := []closeTask{
		{Label: "a", Close: func() error { calls.Add(1); return nil }},
		{Label: "b", Close: func() error { calls.Add(1); return nil }},
	}
	if errs := runCloseTasks(tasks, time.Second); errs != nil {
		t.Fatalf("runCloseTasks = %v, want nil", errs)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestRunCloseTasksCollectsErrors(t *testing.T) {
	t.Parallel()
	tasks := []closeTask{
		{Label: "ok", Close: func() error { return nil }},
		{Label: "alpha", Close: func() error { return errors.New("first cause") }},
		{Label: "beta", Close: func() error { return errors.New("second cause") }},
	}
	errs := runCloseTasks(tasks, time.Second)
	if len(errs) != 2 {
		t.Fatalf("len(errs) = %d, want 2; got %v", len(errs), errs)
	}
	joined := errors.Join(errs...).Error()
	if !strings.Contains(joined, "close alpha:") || !strings.Contains(joined, "close beta:") {
		t.Fatalf("errors = %q, want labels propagated", joined)
	}
}

func TestRunCloseTasksTimesOutAbandoningPending(t *testing.T) {
	t.Parallel()
	never := make(chan struct{})
	tasks := []closeTask{
		{Label: "fast", Close: func() error { return nil }},
		{Label: "slow", Close: func() error {
			<-never
			return nil
		}},
	}
	errs := runCloseTasks(tasks, 50*time.Millisecond)
	close(never)
	if len(errs) != 1 {
		t.Fatalf("len(errs) = %d, want 1 (timeout for slow); got %v", len(errs), errs)
	}
	if !strings.Contains(errs[0].Error(), "slow") || !strings.Contains(errs[0].Error(), "did not finish") {
		t.Fatalf("timeout error = %q, want mention of slow and did not finish", errs[0].Error())
	}
}

// TestRunCloseTasksRunsEveryTaskConcurrently pins that shutdown
// closers run at once rather than one after another: each closer finishes
// only after every closer has started, which a serial loop never reaches.
func TestRunCloseTasksRunsEveryTaskConcurrently(t *testing.T) {
	t.Parallel()
	const count = 10
	var started sync.WaitGroup
	started.Add(count)
	allStarted := make(chan struct{})
	go func() {
		started.Wait()
		close(allStarted)
	}()
	closers := make([]closeTask, 0, count)
	for i := 0; i < count; i++ {
		closers = append(closers, closeTask{
			Label: fmt.Sprintf("slow-%d", i),
			Close: func() error {
				started.Done()
				select {
				case <-allStarted:
					return nil
				case <-time.After(2 * time.Second):
					return errors.New("closer ran before the others started")
				}
			},
		})
	}
	if errs := runCloseTasks(closers, 5*time.Second); len(errs) != 0 {
		t.Fatalf("closers did not run concurrently: %v", errs)
	}
}
