package nativenetwork

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
)

type fakeBridge struct {
	mu      sync.Mutex
	configs []Config
	getErr  error
	gets    int
	reports []State
	repErr  error
	onGet   func(n int)
}

func (b *fakeBridge) GetNativeNetworkConfig(context.Context) (Config, error) {
	b.mu.Lock()
	b.gets++
	n := b.gets
	hook := b.onGet
	b.mu.Unlock()
	// Run hook BEFORE reading getErr / configs so tick N's fault injection
	// applies to tick N itself rather than tick N+1.
	if hook != nil {
		hook(n)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.getErr != nil {
		return Config{}, b.getErr
	}
	if len(b.configs) == 0 {
		return Config{}, nil
	}
	return b.configs[min(n-1, len(b.configs)-1)], nil
}

func (b *fakeBridge) ReportNativeNetworkState(_ context.Context, state State) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.repErr != nil {
		return b.repErr
	}
	b.reports = append(b.reports, cloneState(state))
	return nil
}

func TestRunSuppressesUnchangedReportsAndHandlesChangesErrorsAndTeardown(t *testing.T) {
	remotetest.Require(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var lanCalls atomic.Int32
	var lanMu sync.Mutex
	currentLAN := []string{"192.168.1.10"}

	var b *fakeBridge
	b = &fakeBridge{
		configs: []Config{
			{Enabled: false, Generation: 1},                                     // tick 1: initial disabled report (report #1)
			{Enabled: false, Generation: 1},                                     // tick 2: unchanged, suppressed
			{Enabled: false, Generation: 2},                                     // tick 3: generation changed (report #2)
			{Enabled: false, Generation: 2},                                     // tick 4: getErr injected -> resets suppression
			{Enabled: false, Generation: 2},                                     // tick 5: recovered -> re-reports Gen 2 (report #3)
			{Enabled: false, Generation: 3},                                     // tick 6: repErr injected -> report fails
			{Enabled: false, Generation: 3},                                     // tick 7: repErr cleared -> retries Gen 3 (report #4)
			{Enabled: true, Generation: 4, Target: "https://192.168.1.10:8080"}, // tick 8: enabled mirrored mode (report #5: .10)
			{Enabled: true, Generation: 4, Target: "https://192.168.1.10:8080"}, // tick 9: unchanged enabled, suppressed
			{Enabled: true, Generation: 4, Target: "https://192.168.1.20:8080"}, // tick 10: address changed to .20 + repErr -> resets reported=false
			{Enabled: true, Generation: 4, Target: "https://192.168.1.10:8080"}, // tick 11: address returns to .10 (same gen 4) -> MUST re-report .10 (report #6; fails if reported=false on repErr is removed)
			{Enabled: true, Generation: 4, Target: "https://192.168.1.20:8080"}, // tick 12: address/target changed (report #7: .20)
			{Enabled: false, Generation: 4},                                     // tick 13: enabled -> disabled teardown, same gen (report #8)
			{Enabled: false, Generation: 4},                                     // tick 14: unchanged disabled, suppressed
		},
		onGet: func(n int) {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.getErr = nil
			b.repErr = nil
			switch n {
			case 4:
				b.getErr = errors.New("bridge dropped")
			case 6:
				b.repErr = errors.New("report failed")
			case 10:
				b.repErr = errors.New("report failed on address change")
				lanMu.Lock()
				currentLAN = []string{"192.168.1.20"}
				lanMu.Unlock()
			case 11:
				lanMu.Lock()
				currentLAN = []string{"192.168.1.10"}
				lanMu.Unlock()
			case 12:
				lanMu.Lock()
				currentLAN = []string{"192.168.1.20"}
				lanMu.Unlock()
			case 15:
				cancel()
			}
		},
	}

	done := make(chan struct{})
	go func() {
		runWithDeps(ctx, b, time.Millisecond, func() ([]string, error) {
			lanCalls.Add(1)
			lanMu.Lock()
			defer lanMu.Unlock()
			return slices.Clone(currentLAN), nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runWithDeps did not exit on cancel")
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.reports) != 8 {
		t.Fatalf("reports = %+v (len %d), want 8", b.reports, len(b.reports))
	}
	wantGens := []uint64{1, 2, 2, 3, 4, 4, 4, 4}
	for i, want := range wantGens {
		if b.reports[i].Generation != want {
			t.Fatalf("report[%d].Generation = %d, want %d (all=%+v)", i, b.reports[i].Generation, want, b.reports)
		}
	}
	if !slices.Equal(b.reports[4].Addresses, []string{"https://192.168.1.10:8080"}) {
		t.Fatalf("report[4].Addresses = %v, want [https://192.168.1.10:8080]", b.reports[4].Addresses)
	}
	if !slices.Equal(b.reports[5].Addresses, []string{"https://192.168.1.10:8080"}) {
		t.Fatalf("report[5].Addresses = %v, want [https://192.168.1.10:8080] (re-report after failed .20 report)", b.reports[5].Addresses)
	}
	if !slices.Equal(b.reports[6].Addresses, []string{"https://192.168.1.20:8080"}) {
		t.Fatalf("report[6].Addresses = %v, want [https://192.168.1.20:8080]", b.reports[6].Addresses)
	}
	if len(b.reports[7].Addresses) != 0 {
		t.Fatalf("report[7].Addresses = %v, want empty after enabled->disabled teardown", b.reports[7].Addresses)
	}
	// Ticks 8, 9, 10, 11, 12 are the only ticks with Enabled=true; disabled ticks
	// must never scan LAN interfaces.
	if got := lanCalls.Load(); got != 5 {
		t.Fatalf("lanAddresses called %d times, want 5 (only enabled ticks)", got)
	}
}
