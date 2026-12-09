package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/sessionruntime"
	"agent-overflow/internal/transport"
)

// fakeMemoryIdle drives a memoryIdleRelease from a fake clock and fake
// activity stamps, and records the steps each release ran.
type fakeMemoryIdle struct {
	now      time.Time
	turnOpen bool
	activity int64 // latest activity, Unix nanoseconds
	ran      []string
}

func (f *fakeMemoryIdle) release(started time.Time) *memoryIdleRelease {
	step := func(name string) memoryReleaseStep {
		return memoryReleaseStep{name: name, run: func() { f.ran = append(f.ran, name) }}
	}
	return &memoryIdleRelease{
		quiet:         memoryIdleQuiet,
		now:           func() time.Time { return f.now },
		turnOpen:      func() bool { return f.turnOpen },
		activitySince: func(cutoff int64) bool { return f.activity > cutoff },
		steps:         []memoryReleaseStep{step("owners"), step("go heap"), step("c heap")},
		started:       started.UnixNano(),
	}
}

func (f *fakeMemoryIdle) act() { f.activity = f.now.UnixNano() }

func TestMemoryIdleReleaseGates(t *testing.T) {
	t.Parallel()
	boot := time.Unix(1_800_000_000, 0)
	f := &fakeMemoryIdle{now: boot}
	r := f.release(boot)
	expect := func(want string, runs int) {
		t.Helper()
		if got := r.tick(); got != want {
			t.Fatalf("tick at +%v = %q, want %q", f.now.Sub(boot), got, want)
		}
		if got := len(f.ran) / 3; got != runs {
			t.Fatalf("after tick at +%v, %d releases ran, want %d", f.now.Sub(boot), got, runs)
		}
	}

	// The boot is activity: the first release waits out a quiet period.
	f.now = boot.Add(memoryIdleQuiet - time.Second)
	expect(memoryIdleSkippedRecent, 0)
	f.now = boot.Add(memoryIdleQuiet)
	expect(memoryIdleReleased, 1)
	if want := []string{"owners", "go heap", "c heap"}; !slices.Equal(f.ran, want) {
		t.Fatalf("a release ran %v, want %v in that order", f.ran, want)
	}

	// Idle with nothing new: never again, however long it stays idle.
	for range 24 * 60 {
		f.now = f.now.Add(time.Minute)
		expect(memoryIdleSkippedNoActivity, 1)
	}

	// Activity, then an open turn: nothing runs during the turn.
	f.act()
	f.turnOpen = true
	f.now = f.now.Add(2 * memoryIdleQuiet)
	expect(memoryIdleSkippedActiveTurn, 1)
	f.turnOpen = false
	// Activity within the quiet period holds the release off.
	f.act()
	f.now = f.now.Add(memoryIdleQuiet - time.Nanosecond)
	expect(memoryIdleSkippedRecent, 1)
	// Quiet for the whole period after new activity: one more release.
	f.now = f.now.Add(time.Nanosecond)
	expect(memoryIdleReleased, 2)
	f.now = f.now.Add(time.Hour)
	expect(memoryIdleSkippedNoActivity, 2)
}

// The loop checks on its interval and returns once its context ends.
func TestMemoryIdleReleaseLoopStopsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fakeMemoryIdle{}
		r := f.release(time.Now())
		r.now = time.Now
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			r.run(ctx, memoryIdleCheckInterval)
			close(done)
		}()
		<-time.After(memoryIdleQuiet + memoryIdleCheckInterval) // the bubble's clock
		synctest.Wait()
		if len(f.ran) != 3 {
			t.Fatalf("ran %v after a quiet period, want one release", f.ran)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the loop did not return after its context ended")
		}
	})
}

// The App's release trims the owners first, then the Go heap, then the C
// heap; a Go GC after the trims is what frees what they dropped.
func TestAppMemoryIdleReleaseOrder(t *testing.T) {
	t.Parallel()
	a := &App{}
	r := a.newMemoryIdleRelease()
	names := make([]string, len(r.steps))
	for i, step := range r.steps {
		names[i] = step.name
	}
	if want := []string{"owners", "go heap", "c heap"}; !slices.Equal(names, want) {
		t.Fatalf("release steps %v, want %v", names, want)
	}
	// An App with no git core (a boot that has not built one) still
	// trims its owners.
	a.releaseOwnersIdleMemory()
}

// An open turn holds the release, as does shutdown.
func TestAppMemoryIdleReleaseWaitsForTurnsAndShutdown(t *testing.T) {
	t.Parallel()
	a := &App{}
	r := a.newMemoryIdleRelease()
	if r.turnOpen() {
		t.Fatal("an App with no triage reports an open turn")
	}
	a.shuttingDown.Store(true)
	if !r.turnOpen() {
		t.Fatal("a release can run during shutdown")
	}
}

// The release reaches the owners the App runs: the highlight result cache
// and the git Core's forge transport both drop to their idle floors.
func TestAppMemoryIdleReleaseTrimsTheOwners(t *testing.T) {
	t.Parallel()
	const floor = 4 << 20 // highlight's idleCacheBytes and forgeapi's etagIdleBytes

	// A forge that answers every GET with a 512 KiB body under an ETag,
	// and records whether each request revalidated a stored one.
	var mu sync.Mutex
	revalidated := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := `"` + r.URL.Path + `"`
		mu.Lock()
		revalidated[r.URL.Path] = r.Header.Get("If-None-Match") == tag
		mu.Unlock()
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", tag)
		_, _ = w.Write([]byte(strings.Repeat("x", 512<<10)))
	}))
	t.Cleanup(srv.Close)
	forge, err := forgeapi.New(forgeapi.Options{Version: "test", Isolated: &forgeapi.Isolated{BaseURL: srv.URL, Token: "t"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(forge.Close)
	a := &App{git: gitops.NewCore(gitops.WithForgeAPI(forge))}
	client := forge.GitHub("forge.example")
	get := func(i int) (revalidates bool) {
		t.Helper()
		path := fmt.Sprintf("r/%d", i)
		if _, err := client.Do(t.Context(), forgeapi.Request{Path: path}); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		mu.Lock()
		defer mu.Unlock()
		for p, ok := range revalidated {
			if strings.HasSuffix(p, "/"+path) {
				return ok
			}
		}
		t.Fatalf("the forge saw no request for %s", path)
		return false
	}
	const reads = 16 // 8 MiB of bodies, twice the floor
	for i := range reads {
		get(i)
	}

	// Distinct Go sources whose results together pass the floor.
	highlight := a.highlightService()
	// Small sources, so each parse completes within the parse timeout on
	// a loaded host: an incomplete result is never cached.
	for i := 0; highlight.CacheStats().Bytes <= 2*floor; i++ {
		if i == 1000 {
			t.Fatalf("1000 sources filled the highlight cache to only %d bytes", highlight.CacheStats().Bytes)
		}
		var b strings.Builder
		for line := 0; b.Len() < 32<<10; line++ {
			fmt.Fprintf(&b, "var v%d_%d = %d\n", i, line, line)
		}
		if _, err := highlight.Code("go", b.String()); err != nil {
			t.Fatal(err)
		}
	}

	a.releaseOwnersIdleMemory()

	if got := highlight.CacheStats().Bytes; got > floor {
		t.Fatalf("the highlight cache holds %d bytes after the release, want at most %d", got, floor)
	}
	if !get(reads - 1) {
		t.Fatal("the release dropped the most recently used forge body")
	}
	if get(0) {
		t.Fatal("the release kept a cold forge body past the idle floor")
	}
}

// Each kind of activity holds the release off: a method call through the
// transport, provider wire activity on a live session, and a turn
// lifecycle change.
func TestAppMemoryActivitySinceEachArm(t *testing.T) {
	t.Parallel()
	t.Run("method call", func(t *testing.T) {
		t.Parallel()
		d := transport.NewDispatcher()
		if _, err := d.Register(&activityProbe{}, transport.RegisterOptions{Package: "main", TypeName: "App"}); err != nil {
			t.Fatal(err)
		}
		srv, err := transport.New(transport.Config{Dispatcher: d, EventBus: transport.NewEventBus(8), Token: "t"})
		if err != nil {
			t.Fatal(err)
		}
		a := &App{}
		a.SetTransportServer(srv)
		before := time.Now().UnixNano()
		if a.memoryActivitySince(before) {
			t.Fatal("activity before any call")
		}
		m, _ := d.LookupName("Ping")
		if _, fe := d.Invoke(t.Context(), m, []json.RawMessage{}); fe != nil {
			t.Fatalf("Invoke: %v", fe)
		}
		if !a.memoryActivitySince(before) {
			t.Fatal("a method call is not activity")
		}
	})
	t.Run("provider wire", func(t *testing.T) {
		t.Parallel()
		a := &App{}
		before := time.Now()
		a.sessionManager().runtime.Put("t1", sessionruntime.Entry{Token: "s1", Liveness: sessionruntime.NewLiveness(before)})
		if a.memoryActivitySince(before.UnixNano()) {
			t.Fatal("a session quiet since the cutoff is activity")
		}
		a.sessionManager().runtime.Put("t2", sessionruntime.Entry{Token: "s2", Liveness: sessionruntime.NewLiveness(before.Add(time.Second))})
		if !a.memoryActivitySince(before.UnixNano()) {
			t.Fatal("wire activity after the cutoff is not activity")
		}
	})
	t.Run("turn lifecycle", func(t *testing.T) {
		t.Parallel()
		a := &App{}
		now := time.Now().UnixNano()
		if a.memoryActivitySince(0) {
			t.Fatal("an App that has done nothing reports activity")
		}
		a.turnActivityUnixNano.Store(now)
		if !a.memoryActivitySince(now - 1) {
			t.Fatal("a turn lifecycle change is not activity")
		}
		if a.memoryActivitySince(now) {
			t.Fatal("activity at the cutoff counts as after it")
		}
	})
}

type activityProbe struct{}

func (activityProbe) Ping() {}

// Start runs the idle release on bgLoops, and Shutdown joins it.
//
// Serial: the boot fixture sets HOME.
func TestStartRunsTheMemoryIdleRelease(t *testing.T) {
	a := newBootTestApp(t)
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if a.memoryIdle == nil {
		t.Fatal("Start did not start the idle memory release")
	}
	if err := a.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}
