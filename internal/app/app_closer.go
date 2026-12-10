package app

import (
	"errors"
	"fmt"
	"time"

	"agent-overflow/internal/errorsx"
)

// cleanupStack records successful setup steps and runs their cleanup
// callbacks in reverse order on failure. Add ignores nil callbacks so it can
// sit next to fallible operations unconditionally. It provides no one-time
// close semantics; callers own idempotence and decide when to discard it.
type cleanupStack []func() error

// Add appends cleanup to the stack when non-nil.
func (s *cleanupStack) Add(cleanup func() error) {
	if cleanup != nil {
		*s = append(*s, cleanup)
	}
}

// Run invokes every cleanup, last added first, and joins their errors.
func (s cleanupStack) Run() error {
	var errs []error
	for i := len(s) - 1; i >= 0; i-- {
		if err := s[i](); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// closeTask is one labelled Close operation for runCloseTasks. Label names
// the task in its close or timeout error.
type closeTask struct {
	Label string
	Close func() error
}

// runCloseTasks invokes every task concurrently and collects their errors
// under one wall-clock timeout for the whole set. A task that does not
// finish in time is reported as a timeout error and left running, because
// an arbitrary Close cannot be cancelled. Successful tasks contribute
// nothing to the result.
func runCloseTasks(tasks []closeTask, timeout time.Duration) []error {
	if len(tasks) == 0 {
		return nil
	}
	type result struct {
		label string
		err   error
	}
	results := make(chan result, len(tasks))
	// Unjoined by design: a Close takes no context, so one past the timeout
	// is abandoned, and the buffered results channel lets it finish later.
	for _, t := range tasks {
		go func(t closeTask) {
			results <- result{t.Label, t.Close()}
		}(t)
	}

	var errs []error
	remaining := len(tasks)
	deadline := time.After(timeout)
	pending := make(map[string]struct{}, len(tasks))
	for _, t := range tasks {
		pending[t.Label] = struct{}{}
	}
	for remaining > 0 {
		select {
		case r := <-results:
			remaining--
			delete(pending, r.label)
			if r.err != nil {
				errs = errorsx.Append(errs, errorsx.WrapLifecycle("close "+r.label, r.err))
			}
		case <-deadline:
			for label := range pending {
				errs = errorsx.Append(errs, fmt.Errorf("close %s: did not finish within %s", label, timeout))
			}
			return errs
		}
	}
	return errs
}
