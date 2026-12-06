// Package serialqueue runs submitted jobs one at a time, in submission order,
// on a goroutine that exists only while work is pending.
package serialqueue

import (
	"context"
	"sync"
)

// Queue runs jobs one at a time, in submission order, on a goroutine that
// exists only while work is pending.
//
// It is the shape every app-side reaction to a workflow engine event needs: the
// engine emits from its command-loop goroutine, so the reaction cannot run
// inline (it reads SQLite, touches git, and can re-enter the engine — the last
// of which would deadlock), and it cannot be a bare `go` either, because two
// transitions of the same run would then race each other's follow-up work.
//
// Wait blocks until the queue drains, which is what lets shutdown finish a
// receipt or a delivery before SQLite closes.
type Queue struct {
	mu   sync.Mutex
	done chan struct{}
	jobs []func()
}

// Go appends a job and starts the worker if it is not already running.
func (q *Queue) Go(job func()) {
	q.mu.Lock()
	q.jobs = append(q.jobs, job)
	if q.done != nil {
		q.mu.Unlock()
		return
	}
	done := make(chan struct{})
	q.done = done
	q.mu.Unlock()
	go q.run(done)
}

func (q *Queue) run(done chan struct{}) {
	closed := false
	defer func() {
		if closed {
			return
		}
		q.mu.Lock()
		if q.done == done {
			q.done = nil
		}
		close(done)
		q.mu.Unlock()
	}()
	for {
		q.mu.Lock()
		if len(q.jobs) == 0 {
			q.done = nil
			close(done)
			closed = true
			q.mu.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs[0] = nil // Drop the closure's captures with the slot.
		q.jobs = q.jobs[1:]
		q.mu.Unlock()
		job()
	}
}

// Wait blocks until the worker has drained everything submitted before the
// call. Jobs submitted while Wait is blocked are covered too, since the worker
// only reports done with an empty queue.
func (q *Queue) Wait() {
	for {
		q.mu.Lock()
		done := q.done
		q.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// WaitContext blocks until the queue drains or ctx is canceled.
func (q *Queue) WaitContext(ctx context.Context) error {
	for {
		q.mu.Lock()
		done := q.done
		q.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
