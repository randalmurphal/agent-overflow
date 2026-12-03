package logging

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"
)

func TestOnceReporterDeduplicatesByOperationAndInnermostError(t *testing.T) {
	var lines []string
	r := NewOnceReporter("cilog", func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})

	r.Report("remove", &fs.PathError{Op: "remove", Path: "/tmp/a", Err: fs.ErrPermission})
	r.Report("remove", &fs.PathError{Op: "remove", Path: "/tmp/b", Err: fs.ErrPermission})
	r.Report("read", &fs.PathError{Op: "open", Path: "/tmp/a", Err: fs.ErrPermission})
	r.Report("remove", &fs.PathError{Op: "remove", Path: "/tmp/c", Err: fs.ErrNotExist})
	r.Report("remove", nil)

	if len(lines) != 3 {
		t.Fatalf("logged %d lines (%v), want 3", len(lines), lines)
	}
	if lines[0] != "cilog: remove: remove /tmp/a: permission denied" {
		t.Errorf("line[0] = %q", lines[0])
	}
}

func TestOnceReporterCapsRetainedCauses(t *testing.T) {
	count := 0
	r := NewOnceReporter("localimage", func(string, ...any) { count++ })
	r.maxCauses = 4

	for i := range 10 {
		r.Report("op", fmt.Errorf("err-%d", i))
	}
	if len(r.seen) != 4 {
		t.Fatalf("len(seen) = %d, want cap 4", len(r.seen))
	}
	if count != 10 {
		t.Fatalf("logged %d times, want 10", count)
	}
	// Earlier causes within the cap stay deduplicated.
	r.Report("op", errors.New("err-0"))
	if count != 10 {
		t.Fatalf("err-0 logged again; count = %d, want 10", count)
	}
}
