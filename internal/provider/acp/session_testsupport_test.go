package acp

import (
	"context"
	"sync"
	"testing"

	"agent-overflow/internal/provider"
)

type testChildAndCompactionFlavor struct {
	DefaultFlavor
	mu          sync.Mutex
	launchByCID map[string]string
	compactions map[int]*CompactionEvent
}

func (f *testChildAndCompactionFlavor) ResolveSubagentLaunch(_ context.Context, _, childID string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.launchByCID[childID]
	return id, ok
}

func (f *testChildAndCompactionFlavor) DetectCompaction(_ context.Context, _ string, afterIdx int) (int, *CompactionEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bestIdx := afterIdx
	var best *CompactionEvent
	for idx, ev := range f.compactions {
		if idx > bestIdx {
			bestIdx = idx
			best = ev
		}
	}
	return bestIdx, best
}

// newUnitSession builds a Session on a Conn without a subprocess, for tests
// that drive its handlers directly. Its workers are joined when the test
// ends.
func newUnitSession(t *testing.T, flavor Flavor, collect *[]provider.ProviderEvent, mu *sync.Mutex) *Session {
	t.Helper()
	if flavor == nil {
		flavor = DefaultFlavor{Kind: provider.Agy}
	}
	s := newTestConn(t, nil).newSession("t-unit", flavor, func(ev provider.ProviderEvent) {
		mu.Lock()
		*collect = append(*collect, ev)
		mu.Unlock()
	}, nil)
	s.sessionID = "11111111-1111-4111-8111-111111111111"
	// Tear down as a lost connection does, which writes nothing to the
	// absent subprocess.
	t.Cleanup(func() {
		s.stopOnConnLost()
		s.waitWorkers()
	})
	return s
}
