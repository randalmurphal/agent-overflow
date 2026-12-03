package logging

import (
	"errors"
	"sync"
)

const defaultMaxOnceCauses = 64

// OnceReporter logs each distinct (op, innermost error) failure cause once per
// instance. Using the innermost wrapped error strips per-file *fs.PathError
// paths so one underlying filesystem failure logs one line instead of one per
// file. Seen causes are capped so dynamic error strings cannot grow memory
// without bound.
type OnceReporter struct {
	prefix    string
	logf      func(format string, args ...any)
	maxCauses int
	mu        sync.Mutex
	seen      map[string]struct{}
}

// NewOnceReporter returns a reporter that formats each first-seen failure as
// "<prefix>: <op>: <err>".
func NewOnceReporter(prefix string, logf func(format string, args ...any)) *OnceReporter {
	return &OnceReporter{
		prefix:    prefix,
		logf:      logf,
		maxCauses: defaultMaxOnceCauses,
		seen:      make(map[string]struct{}),
	}
}

// Report logs op and err if this (op, innermost(err)) pair has not been logged
// yet on this reporter.
func (r *OnceReporter) Report(op string, err error) {
	if err == nil {
		return
	}
	cause := op + ": " + innermost(err).Error()
	r.mu.Lock()
	if _, logged := r.seen[cause]; logged {
		r.mu.Unlock()
		return
	}
	if len(r.seen) < r.maxCauses {
		r.seen[cause] = struct{}{}
	}
	r.mu.Unlock()
	r.logf("%s: %s: %v", r.prefix, op, err)
}

// Logf writes a line directly through the underlying log function.
func (r *OnceReporter) Logf(format string, args ...any) {
	r.logf(format, args...)
}

func innermost(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}
