package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/forgeapi"
	"agent-overflow/internal/forgeattach"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/sessionimport"
	"agent-overflow/internal/sessionruntime"
	"agent-overflow/internal/store"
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
	t.Run("passive visibility and idle probes do not block release", func(t *testing.T) {
		t.Parallel()
		a := &App{}
		d := transport.NewDispatcher()
		if _, err := d.Register(&activityProbe{}, transport.RegisterOptions{
			Package:     "main",
			TypeName:    "App",
			NonActivity: map[string]bool{"HarnessInfo": true},
		}); err != nil {
			t.Fatal(err)
		}
		srv, err := transport.New(transport.Config{Dispatcher: d, EventBus: transport.NewEventBus(8), Token: "t"})
		if err != nil {
			t.Fatal(err)
		}
		a.SetTransportServer(srv)
		before := time.Now().UnixNano() - int64(time.Second)
		for _, name := range []string{"DictationSources", "ReadAloudSource", "GetNativeMemoryStatus", "HarnessInfo"} {
			m, ok := d.LookupName(name)
			if !ok {
				t.Fatalf("%s is not registered", name)
			}
			if _, fe := d.Invoke(t.Context(), m, []json.RawMessage{}); fe != nil {
				t.Fatalf("Invoke(%s): %v", name, fe)
			}
		}
		if a.memoryActivitySince(before) {
			t.Fatal("passive visibility or harness info probe counted as activity")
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

func (activityProbe) Ping()                  {}
func (activityProbe) DictationSources()      {}
func (activityProbe) ReadAloudSource()       {}
func (activityProbe) GetNativeMemoryStatus() {}
func (activityProbe) HarnessInfo()           {}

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

// A single idle release cycle through memoryIdleRelease.tick trims the store
// and finalizes every cached statement in one pass (matching tick's once-per-
// idle-period gate).
func TestAppMemoryIdleReleaseTrimsTheStore(t *testing.T) {
	t.Parallel()
	a := newTestAppWithStore(t)
	now := time.Now()
	if _, err := a.store.CreateProject(store.Project{ID: "p1", Path: t.TempDir(), Name: "Repo", CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.ListProjects(); err != nil {
		t.Fatal(err)
	}
	if got := a.store.PoolStats().Writer.CachedStatements; got == 0 {
		t.Fatal("the store work cached no writer statement")
	}
	r := a.newMemoryIdleRelease()
	r.started = now.Add(-memoryIdleQuiet - time.Second).UnixNano()
	r.now = func() time.Time { return now }
	if outcome := r.tick(); outcome != memoryIdleReleased {
		t.Fatalf("tick = %q, want %q", outcome, memoryIdleReleased)
	}
	// Check the deterministic writer pool here: the store's background WAL
	// checkpointer can briefly borrow a reader connection after CreateProject,
	// so reader-pool trimming is verified on an isolated store in
	// internal/store (TestReleaseIdleMemoryTrimsEveryConnectionInPlace).
	if got := a.store.PoolStats(); got.Writer.CachedStatements != 0 {
		t.Fatalf("a single idle release kept writer statements: %+v, want 0", got)
	}
	// A subsequent tick without new activity does not re-run.
	r.now = func() time.Time { return now.Add(time.Minute) }
	if outcome := r.tick(); outcome != memoryIdleSkippedNoActivity {
		t.Fatalf("second tick = %q, want %q", outcome, memoryIdleSkippedNoActivity)
	}
}

// The release sweeps the event rings, so a frame that has aged out but
// that the bus's own sweep has not reached yet is not live through the
// release's GC.
func TestAppMemoryIdleReleaseSweepsAgedFrames(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		bus := transport.NewEventBus(0)
		defer bus.Close()
		srv, err := transport.New(transport.Config{Dispatcher: transport.NewDispatcher(), EventBus: bus, Token: "t"})
		if err != nil {
			t.Fatal(err)
		}
		a := &App{}
		a.SetTransportServer(srv)
		channel := eventchan.ProviderItemEvent
		if _, err := bus.EmitEntity(channel, "thread-A", "frame"); err != nil {
			t.Fatal(err)
		}
		retained := func() bool {
			for _, evt := range bus.Replay(map[string]uint64{string(channel): 0}) {
				if !evt.Gap && evt.Seq == 1 {
					return true
				}
			}
			return false
		}
		// Aged, and between two of the bus's own sweeps.
		<-time.After(transport.RingRetainFor + transport.RingSweepEvery/2) // the bubble's clock
		synctest.Wait()
		if !retained() {
			t.Fatal("the bus's own sweep already released the frame; the test cannot tell the release's sweep from it")
		}
		a.releaseOwnersIdleMemory()
		if retained() {
			t.Fatal("the release kept a frame older than RingRetainFor")
		}
	})
}

// The release trims the attachment and image owners to their idle floors
// and drops an expired import listing.
func TestAppMemoryIdleReleaseTrimsTheImageAndImportOwners(t *testing.T) {
	t.Parallel()
	a := newTestAppWithStore(t)
	a.credentialHomeOverride = t.TempDir()
	const body = 3 << 20 // three bodies pass each 4 MiB floor

	attachments := a.forgeAttachments()
	for i := range 3 {
		if _, err := attachments.Put(fmt.Sprint("a", i), forgeattach.Attachment{Data: make([]byte, body), Kind: forgeattach.KindImage}); err != nil {
			t.Fatal(err)
		}
	}
	images := a.reviewDiffImages()
	for i := range 3 {
		if _, err := images.Load(t.Context(), fmt.Sprint("r", i), body, func([]byte) (string, error) { return "image/png", nil }); err != nil {
			t.Fatal(err)
		}
	}

	// An import listing scanned once, then left past its TTL.
	now := time.Now()
	var scanned weak.Pointer[sessionimport.Row]
	a.sessionImport.manager = a.newSessionImportManager(sessionimport.ManagerConfig{
		Now: func() time.Time { return now },
		Scan: func(context.Context, sessionimport.Deps, sessionimport.Filter) (sessionimport.ScanResult, error) {
			rows := []sessionimport.Row{{ID: "row"}}
			scanned = weak.Make(&rows[0])
			return sessionimport.ScanResult{Rows: rows}, nil
		},
	})
	if _, err := a.sessionImporter().List(false); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	if scanned.Value() == nil {
		t.Fatal("the import listing is not held; the test cannot tell a release from it")
	}
	now = now.Add(sessionimport.ScanTTL + time.Second)

	a.releaseOwnersIdleMemory()

	if got := attachments.Bytes(); got > forgeattach.IdleCacheBytes {
		t.Fatalf("the forge attachment cache holds %d bytes after the release, want at most %d", got, forgeattach.IdleCacheBytes)
	}
	if got := images.Held(); got > 4<<20 {
		t.Fatalf("the review image store holds %d bytes after the release, want at most %d", got, 4<<20)
	}
	runtime.GC()
	if scanned.Value() != nil {
		t.Fatal("the release kept an expired import listing")
	}
}

// The release trims the local image service's memory cache: with no cache
// directory, derivatives are held in memory, and the coldest go first.
func TestAppMemoryIdleReleaseTrimsLocalImages(t *testing.T) {
	t.Parallel()
	a := &App{} // no configDir: derivatives stay in memory
	t.Cleanup(a.localImages().Close)
	workspace := t.TempDir()
	rng := rand.New(rand.NewPCG(1, 2))
	ids := make([]string, 4)
	var held int64
	for i := range ids {
		// Noise, so each derivative stays near its raw size.
		img := image.NewNRGBA(image.Rect(0, 0, 1200, 1200))
		for p := range img.Pix {
			img.Pix[p] = byte(rng.Uint32())
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(workspace, fmt.Sprintf("noise-%d.png", i))
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		resolved, err := a.localImages().Resolve(path, workspace, 720)
		if err != nil {
			t.Fatal(err)
		}
		if !resolved.Derived {
			t.Fatalf("image %d served undecorated; the test needs derivatives held in memory", i)
		}
		ids[i] = resolved.ContentID
		held += localImageBytes(t, a, resolved.ContentID)
	}
	// Read last to first: the last image is the coldest, the first the hottest.
	for i := len(ids) - 1; i >= 0; i-- {
		localImageBytes(t, a, ids[i])
	}
	if held <= 4<<20+localImageBytes(t, a, ids[0]) {
		t.Fatalf("the derivatives hold %d bytes; the test needs more than the floor plus one", held)
	}

	a.releaseOwnersIdleMemory()

	if _, err := a.localImages().Open(ids[len(ids)-1]); err == nil {
		t.Fatal("the release kept the coldest derivative past the idle floor")
	}
	localImageBytes(t, a, ids[0]) // the hottest stays servable
}

// localImageBytes reads a served local image's content, which also marks
// it most recently used.
func localImageBytes(t *testing.T, a *App, contentID string) int64 {
	t.Helper()
	content, err := a.localImages().Open(contentID)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, content.Content)
	if closeErr := content.Content.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return n
}
