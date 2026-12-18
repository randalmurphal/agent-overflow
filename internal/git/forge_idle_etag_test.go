package git

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"agent-overflow/internal/forgeapi"
)

// forgeETagFake answers every REST GET with a 512 KiB body under an ETag,
// and a 304 to a request that revalidates it.
func forgeETagFake(call forgeAPICall) forgeAPIAnswer {
	tag := `"` + call.Path + `"`
	if call.Header.Get("If-None-Match") == tag {
		return forgeAPIAnswer{Status: http.StatusNotModified}
	}
	return forgeAPIAnswer{Header: http.Header{"Etag": {tag}}, Body: strings.Repeat("x", 512<<10)}
}

// readForgeETagBodies GETs n distinct URLs through client so the ETag store
// holds n bodies, the last read the most recently used.
func readForgeETagBodies(t *testing.T, client *forgeapi.Client, n int) {
	t.Helper()
	for i := range n {
		if _, err := client.Do(t.Context(), forgeapi.Request{Path: fmt.Sprintf("r/%d", i)}); err != nil {
			t.Fatalf("GET r/%d: %v", i, err)
		}
	}
}

// revalidated reports whether the read of r/i sent the stored ETag, which it
// does only while the ETag store still holds that body.
func revalidated(t *testing.T, client *forgeapi.Client, calls *forgeAPICalls, i int) bool {
	t.Helper()
	if _, err := client.Do(t.Context(), forgeapi.Request{Path: fmt.Sprintf("r/%d", i)}); err != nil {
		t.Fatalf("GET r/%d: %v", i, err)
	}
	all := calls.all()
	return all[len(all)-1].Header.Get("If-None-Match") != ""
}

// The Core's idle release trims its forge transport's ETag store: the
// least recently used bodies past the idle floor go, the recent ones stay.
func TestCoreReleaseIdleMemoryTrimsForgeETagBodies(t *testing.T) {
	t.Parallel()
	svc, calls := newForgeAPIService(t, forgeETagFake)
	core := NewCore(WithForgeAPI(svc))
	client := svc.GitHub(testForgeHost)
	const reads = 16 // 8 MiB of bodies, twice the idle floor
	readForgeETagBodies(t, client, reads)
	if !revalidated(t, client, calls, 0) {
		t.Fatal("the ETag store did not hold the first body before the release")
	}
	core.ReleaseIdleMemory()
	if !revalidated(t, client, calls, reads-1) {
		t.Fatal("the release dropped the most recently used body")
	}
	if revalidated(t, client, calls, 1) {
		t.Fatal("the release kept a cold body past the idle floor")
	}
	core.ResetForgeCaches()
	if revalidated(t, client, calls, reads-1) {
		t.Fatal("a new fixture revalidated the previous fixture's body")
	}
}
