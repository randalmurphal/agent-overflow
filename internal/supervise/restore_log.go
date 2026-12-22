package supervise

import (
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/workgroup"
)

// restoreLogInterval paces the lines LogRestoreProgress writes, well inside
// the silence the Windows launcher allows a backend before its bootstrap line
// (wsllauncher.DefaultBootstrapIdleTimeout).
const restoreLogInterval = 5 * time.Second

// LogRestoreProgress returns the progress sink of a restore a boot finishes
// before it binds, and the func that ends its lines once the restore
// returned. It logs how much is copied when the first bytes are, and then
// every restoreLogInterval: a large file's fsync follows its last byte and
// reports nothing itself. A boot with no restore to finish logs nothing.
func LogRestoreProgress(logf func(string, ...any)) (progress CopyProgress, stop func()) {
	var (
		copied, total atomic.Int64
		first         sync.Once
		lines         workgroup.Group
		ended         = make(chan struct{})
	)
	report := func() {
		logf("supervise: finishing an interrupted restore of the database: %s of %s copied",
			FormatBytes(uint64(copied.Load())), FormatBytes(uint64(total.Load())))
	}
	progress = func(done, of int64) {
		copied.Store(done)
		total.Store(of)
		first.Do(func() {
			report()
			lines.Go(func() {
				ticker := time.NewTicker(restoreLogInterval)
				defer ticker.Stop()
				for {
					select {
					case <-ended:
						return
					case <-ticker.C:
						report()
					}
				}
			})
		})
	}
	return progress, func() {
		close(ended)
		lines.Wait()
	}
}
