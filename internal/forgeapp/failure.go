package forgeapp

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
)

// The kinds of forge failure the PR pump reports (ErrorKind on the wire),
// so a pane chooses its surface without reading the text. See
// docs/architecture/forge-transport.md#failure-presentation.
const (
	// FailureTransient is a forge the next attempt may reach: dial,
	// DNS, TLS, a timeout.
	FailureTransient = "transient"
	// FailureRateLimited is a pool the forge (or the transport's
	// reserve) refuses until ResumeAt.
	FailureRateLimited = "rate_limited"
	// FailureSetup is a login the user fixes outside the app: the CLI
	// is missing or has no token for the host.
	FailureSetup = "setup"
	// FailureForbidden is a forge that refused the login: a token
	// without the scope, not authorized for single sign-on or refused by
	// an organization's policy, a GitHub GraphQL FORBIDDEN or
	// INSUFFICIENT_SCOPES answer, or no access to the project. The wire
	// carries the sentence naming which (git.ExplainForgeError).
	FailureForbidden = "forbidden"
	// FailureForge is every other forge answer: a status, a GraphQL
	// error, a body the app could not read.
	FailureForge = "forge"
)

// prUpdateStaggerMax bounds the random delay a pump adds to a rate limit's
// resume time, so the panes of one host do not all fire the moment the
// pool reopens.
const prUpdateStaggerMax = 2 * time.Second

// classifyForgeFailure sorts a forge error by kind. Until is when a
// rate-limited pool may be asked again; reserve marks a background request
// the transport refused to keep the pool's last tenth for the user's own
// actions.
func classifyForgeFailure(err error) (kind string, reserve bool, until time.Time) {
	var limited *forgeapi.RateLimitedError
	var transient *forgeapi.TransientError
	var setup *forgeapi.SetupError
	var forbidden *forgeapi.ForbiddenError
	var graphQL *forgeapi.GraphQLError
	switch {
	case errors.As(err, &limited):
		return FailureRateLimited, limited.Reserve, limited.Until
	case errors.As(err, &setup):
		return FailureSetup, false, time.Time{}
	case errors.As(err, &forbidden), errors.As(err, &graphQL) && graphQL.Forbidden():
		return FailureForbidden, false, time.Time{}
	case errors.As(err, &transient), errors.Is(err, context.DeadlineExceeded):
		return FailureTransient, false, time.Time{}
	}
	return FailureForge, false, time.Time{}
}

// prForgeFailure is one failed forge read as the PR pump holds it. The
// zero value is no failure.
type prForgeFailure struct {
	// key decides whether a failure repeats the one before it: the raw
	// error text, or for a rate limit its kind, reserve and resume time,
	// so a frame goes out when the resume time moves and not every tick.
	// It never reaches the wire.
	key string
	// wire is the caller-safe Error: a summary and the correlation id the
	// server log carries the raw text under, or a setup error's own
	// message, which names the login to fix and nothing else.
	wire     string
	kind     string
	reserve  bool
	resumeAt string // RFC 3339; set only for a rate limit
	// release is when a poller resumes after a rate limit: the pool's
	// resume time plus the stagger. Zero for every other kind.
	release time.Time
	// correlationID ties wire to the server log line.
	correlationID string
	// detail is the failure behind wire for "Details": the correlation id
	// and the raw error's layers, fixed when the failure is first seen so
	// a repeat of it leaves the snapshot unchanged.
	detail *ForgeErrorDetail
}

// ForgeErrorDetail is a pump failure's diagnostic record, in the shape of
// the transport's ErrorDetail (internal/transport/frame.go) so a client
// reads it as it reads a failed call's: Ref is the correlation id of the
// server log line `(id: <ref>)` holding the full error, Method names the
// read that failed, At (Unix milliseconds) is when the failure was first
// seen, and Chain is the raw error's wrap layers, outermost first
// (errorsx.Chain), which carry the forge's own text.
type ForgeErrorDetail struct {
	Ref    string   `json:"ref"`
	Method string   `json:"method"`
	At     int64    `json:"at"`
	Chain  []string `json:"chain,omitempty"`
}

func (f prForgeFailure) failing() bool { return f.key != "" }

// rateLimited reports whether the failure holds its poller until release.
func (f prForgeFailure) rateLimited() bool { return f.kind == FailureRateLimited }

// newPRForgeFailure classifies err, from a read of pr, and mints its wire
// summary: the correlation summary, or for a setup or forbidden failure
// the sentence naming the login to fix (git.ExplainForgeError), which
// carries no forge text.
func (s *Service) newPRForgeFailure(pr gitops.PRReference, err error) prForgeFailure {
	return s.newForgeFailure(err, "pull request read", prUpdateErrorMessage, func(err error) error {
		return gitops.ExplainForgeError(pr, gitops.ActionRead, err)
	})
}

// newRepoForgeFailure is newPRForgeFailure for a read of a whole
// repository (its PR list, a pipeline of it): the setup and forbidden
// sentences name the project, and every other kind reads as a failed
// refresh of the repository.
func (s *Service) newRepoForgeFailure(repo gitops.RepoReference, err error) prForgeFailure {
	return s.newForgeFailure(err, "repository read", repoRefreshErrorMessage, func(err error) error {
		return gitops.ExplainRepoForgeError(repo, gitops.ActionRead, err)
	})
}

// Failure is a failed forge read of a whole repository as a caller outside
// the pumps reports it (RepoFailure): Wire is the caller-safe sentence,
// Kind its kind, Reserve and ResumeAt a rate limit's fields, Detail the
// record behind it for "Details", and CorrelationID the id the server log
// line carries.
type Failure struct {
	Wire          string
	Kind          string
	Reserve       bool
	ResumeAt      string
	CorrelationID string
	Detail        *ForgeErrorDetail
}

// RepoFailure classifies a failed read of repo as the PR list words it
// (newRepoForgeFailure).
func (s *Service) RepoFailure(repo gitops.RepoReference, err error) Failure {
	f := s.newRepoForgeFailure(repo, err)
	return Failure{Wire: f.wire, Kind: f.kind, Reserve: f.reserve, ResumeAt: f.resumeAt, CorrelationID: f.correlationID, Detail: f.detail}
}

// repoRefreshErrorMessage is the repository read's counterpart of
// prUpdateErrorMessage.
func repoRefreshErrorMessage(correlationID string) string {
	return fmt.Sprintf("failed to refresh from the forge (id: %s)", correlationID)
}

// newForgeFailure classifies err with summary as the correlation sentence
// and explain as the sentence of a setup or forbidden failure; read names
// the read in the failure's detail. A list read whose detail errors are
// all notices (git.PRListNotices) carries their sentences, which name
// what the rows leave out.
func (s *Service) newForgeFailure(err error, read string, summary func(correlationID string) string, explain func(error) error) prForgeFailure {
	kind, reserve, until := classifyForgeFailure(err)
	f := prForgeFailure{key: err.Error(), kind: kind, correlationID: uuid.NewString()}
	f.wire = summary(f.correlationID)
	f.detail = &ForgeErrorDetail{Ref: f.correlationID, Method: read, At: time.Now().UnixMilli(), Chain: errorsx.Chain(err)}
	if notices, ok := gitops.PRListNotices(err); ok {
		f.wire = notices
		return f
	}
	switch kind {
	case FailureSetup, FailureForbidden:
		f.wire = explain(err).Error()
	case FailureRateLimited:
		f.reserve = reserve
		f.resumeAt = until.UTC().Format(time.RFC3339)
		f.key = fmt.Sprintf("%s\x00%t\x00%s", kind, reserve, f.resumeAt)
		f.release = until.Add(s.prUpdateStagger())
	default:
		// A read the forge adapter refused in its own words (a GitLab below
		// the supported floor) says that sentence.
		if refused, ok := errors.AsType[*gitops.ForgeActionError](err); ok && refused.Kind == gitops.ForgeErrorRefused {
			f.wire = refused.Message
		} else if gitops.RepositoryNotVisible(err) {
			// The forge says the repository is not there for this login:
			// the sentence names it and the login to check.
			f.wire = explain(err).Error()
		}
	}
	return f
}

// prUpdateStagger is the random 0 to prUpdateStaggerMax a poller adds to a
// rate limit's resume time.
func (s *Service) prUpdateStagger() time.Duration {
	if s.staggerFn != nil {
		return s.staggerFn()
	}
	return rand.N(prUpdateStaggerMax)
}

// prUpdateErrorMessage is the PR-poll failure text that reaches the wire
// for every kind but setup: what went wrong, and the id to grep the
// server log for.
func prUpdateErrorMessage(correlationID string) string {
	return fmt.Sprintf("failed to refresh pull request (id: %s)", correlationID)
}
