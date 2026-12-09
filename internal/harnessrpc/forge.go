// forge.go is the fake forge's harness surface: seeding the forge state
// ao-mockforge and the HTTP listener answer from, and reading back what
// the app asked it.
// Each invocation also fans out as a harness:forge event so a spec can
// await the call a UI action causes instead of polling.
package harnessrpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"agent-overflow/internal/harness/forgefake"
	"agent-overflow/internal/loopback"
	"agent-overflow/internal/workgroup"
)

func (h *Harness) onForgeInvocation(inv forgefake.Invocation) {
	if h.config.Host == nil {
		return
	}
	h.config.Host.Emit(harnessForgeChannel.With(inv))
}

// HarnessForgeSeed adds repositories, pull or merge requests, comments,
// review threads, CI and attachments to the fake forge (the fixture
// format is forgefake.Fixture). A repository already seeded under the
// same forge and project is replaced. Returns the fixture with every
// generated id filled in. HarnessReset clears it.
func (h *Harness) HarnessForgeSeed(raw json.RawMessage) (forgefake.Fixture, error) {
	var fixture forgefake.Fixture
	if err := decodeStrictJSON("forge fixture", raw, &fixture); err != nil {
		return forgefake.Fixture{}, err
	}
	seeded, err := h.forge.Seed(fixture)
	if err != nil {
		return forgefake.Fixture{}, fmt.Errorf("seed forge: %w", err)
	}
	if len(seeded.Hosts) > 0 && h.config.Host != nil {
		h.config.Host.AddForgeHosts(seeded.Hosts)
	}
	return seeded, nil
}

// HarnessForgeOrigin creates the bare origin repository of a forge
// project ("acme/widgets", "grp/sub/tool") and answers {root, path}: the
// origin root, a directory this harness process created under the data
// root (forge-origin-*), and the repository's path under it, the one a
// spec pushes a pull's head to. A commit the fake forge makes on a pull
// is written only to an origin created here (forge_origin.go). The app's
// clones of the project by verified identity (CloneProjects) are served
// from it. Creating one again answers the same origin.
func (h *Harness) HarnessForgeOrigin(project string) (ForgeOrigin, error) {
	if h.origins == nil {
		return ForgeOrigin{}, errors.New("this harness has no data root for forge origins")
	}
	origin, err := h.origins.create(project)
	if err != nil {
		return ForgeOrigin{}, err
	}
	if h.config.Host != nil {
		h.config.Host.AddForgeCloneOrigin(project, origin.Path)
	}
	return origin, nil
}

// HarnessForgeInvocations returns every recorded gh or glab invocation
// with a sequence number above since: argv, cwd, stdin, the route that
// answered (or unhandled) and the exit status.
func (h *Harness) HarnessForgeInvocations(since int) forgefake.InvocationLog {
	return h.forge.Invocations(since)
}

// MergedPRPollResult is the merged pull request poll's progress.
type MergedPRPollResult struct {
	// LastPassStartedAt is when the last poll pass that ran to its end
	// began, in Unix milliseconds; 0 before one has. A repository whose
	// read was due by then has been read, or is no longer tracked.
	LastPassStartedAt int64 `json:"lastPassStartedAt"`
}

// HarnessMergedPRPoll reports the merged pull request poll's progress, so a
// spec can wait for a pass that would have read a repository rather than
// for a forge request that marks one.
func (h *Harness) HarnessMergedPRPoll() (MergedPRPollResult, error) {
	if h.config.Host == nil {
		return MergedPRPollResult{}, errors.New("harness has no app host")
	}
	at := h.config.Host.MergedPRPolled()
	if at.IsZero() {
		return MergedPRPollResult{}, nil
	}
	return MergedPRPollResult{LastPassStartedAt: at.UnixMilli()}, nil
}

// HarnessForgeOffline makes the fake forge unreachable (true) or reachable
// again (false): while offline every gh and glab call fails the way the
// real CLI does when the forge host does not resolve, every HTTP request
// is recorded as route "offline" and dropped without a reply, and the
// seeded state waits for the forge to come back. HarnessReset brings it
// back.
func (h *Harness) HarnessForgeOffline(offline bool) error {
	if offline {
		h.forge.SetOffline(true)
		h.forgeAPIServer().setOffline(true)
		return nil
	}
	h.forgeAPIServer().setOffline(false)
	h.forge.SetOffline(false)
	return nil
}

// HarnessForgeRateLimit puts one quota pool of the fake forge under a
// rate limit until its reset (unix seconds): with remaining 0 the pool
// refuses every request as the forge does, otherwise it answers and
// reports the remaining quota (forgefake.RateLimit). The limit lifts at
// the reset; HarnessReset clears it.
func (h *Harness) HarnessForgeRateLimit(limit forgefake.RateLimit) error {
	return h.forge.SetRateLimit(limit)
}

// HarnessForgeRefuse makes one fake forge route answer a refusal in
// place of its handler (forgefake.Refusal): {route, status, header,
// body, times, hold}, route a REST route name or "gh graphql <operation>",
// times 0 until cleared, hold to answer only on HarnessForgeRelease. Status 0 clears the route's refusal; HarnessReset
// clears every one.
func (h *Harness) HarnessForgeRefuse(refusal forgefake.Refusal) error {
	return h.forge.SetRefusal(refusal)
}

// HarnessForgeRelease ends the refusal armed with hold on its route
// (forgefake.Release: {route, drop}): the requests it holds are answered
// with the refusal, or with drop closed with no reply, their answer lost.
func (h *Harness) HarnessForgeRelease(release forgefake.Release) error {
	return h.forge.ReleaseRefusal(release)
}

// HarnessForgeAdvanceJob moves one current CI job of a seeded repository
// to a later state, as its runner would (forgefake.JobAdvance: {forge,
// project, job (name) or id, status, log?, artifacts?}): a job a retry
// left pending can be run and finished without re-seeding, since its id
// is the fake's. Returns the job as it is now.
func (h *Harness) HarnessForgeAdvanceJob(advance forgefake.JobAdvance) (forgefake.Job, error) {
	return h.forge.AdvanceJob(advance)
}

// ForgeAPIEndpoint is where an isolated boot's forge API transport sends
// its requests (forgeapi.Options.Isolated): the fake's base URL and the
// fixed token it accepts.
type ForgeAPIEndpoint struct {
	BaseURL string
	Token   string
}

// ForgeAPIServer is the fake forge's own loopback HTTP listener, apart
// from the control server. Going offline turns its keep-alives off, which
// closes every idle pooled connection and lets a response already being
// written finish before its connection closes. Each request the app sends
// while offline then arrives on a fresh connection, is recorded, and gets
// no reply: the same *TransientError a dead network gives, not a 5xx or a
// reply on a stale connection. The listener itself stays up throughout.
type ForgeAPIServer struct {
	mu     sync.Mutex
	server *http.Server
	done   bool
	// serving joins the serve goroutine; Shutdown waits for it.
	serving workgroup.Group
}

// StartForgeAPI starts the fake forge's HTTP listener for h and returns
// the endpoint the app's isolated forge API transport uses. Must run
// before App.Start, like StartControl.
func StartForgeAPI(h *Harness) (*ForgeAPIServer, ForgeAPIEndpoint, error) {
	if h == nil {
		return nil, ForgeAPIEndpoint{}, fmt.Errorf("harness receiver unavailable")
	}
	ln, err := loopback.ListenEphemeral()
	if err != nil {
		return nil, ForgeAPIEndpoint{}, fmt.Errorf("forge API: listen on loopback: %w", err)
	}
	server := &http.Server{Handler: h.forge, ReadHeaderTimeout: 10 * time.Second}
	s := &ForgeAPIServer{server: server}
	s.serving.Go(func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("harness forge API: serve: %v", err)
		}
	})
	h.mu.Lock()
	h.forgeAPI = s
	h.mu.Unlock()
	return s, ForgeAPIEndpoint{BaseURL: "http://" + ln.Addr().String(), Token: h.forgeToken}, nil
}

// setOffline turns keep-alives off (true) or back on (false); the engine,
// already offline, records and drops each request that arrives.
// Repeating either state is a no-op.
func (s *ForgeAPIServer) setOffline(offline bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.server.SetKeepAlivesEnabled(!offline)
}

// Shutdown closes the listener and every connection for good.
func (s *ForgeAPIServer) Shutdown() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.done {
		s.done = true
		if err := s.server.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "harness: forge API shutdown: %v\n", err)
		}
	}
	s.mu.Unlock()
	// Close closed the listener, so Serve has returned or is returning.
	s.serving.Close()
}

// forgeAPIServer returns the started listener, nil before StartForgeAPI.
func (h *Harness) forgeAPIServer() *ForgeAPIServer {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.forgeAPI
}
