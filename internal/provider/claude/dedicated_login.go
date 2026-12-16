package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/provider"
)

// A session in a dedicated home must run on the subscription login that home
// holds. Settings the CLI reads after it starts (a project's
// `.claude/settings.json` env, managed policy) can point it at another login
// or another service, and nothing in its environment says so. The CLI's
// answer to `initialize` names the login it resolved, so NewDedicatedSession
// asks before it returns and closes a session whose answer fails
// CheckDedicatedLogin. A pooled session never sends `initialize`.

// DedicatedLoginWait bounds the wait for the CLI's answer to `initialize`
// when it neither answers nor exits. The answer follows the session's
// SessionStart hooks, each bounded by its own timeout
// (provider.SessionStartHookTimeoutSeconds for Agent Overflow's).
const DedicatedLoginWait = 3 * time.Minute

// ErrDedicatedLogin matches every DedicatedLoginError.
var ErrDedicatedLogin = errors.New("claude: the dedicated account's login was not proven")

// dedicatedLoginFailure is why a dedicated login was not proven.
type dedicatedLoginFailure int

const (
	// loginRefused: the CLI named a login that is not the account's.
	loginRefused dedicatedLoginFailure = iota
	loginExited
	loginUnreported
	loginUnreadable
	loginNoAnswer
)

// dedicatedLoginText is what a person reads for each failure; the one place
// it is worded.
var dedicatedLoginText = map[dedicatedLoginFailure]string{
	loginRefused:    "Claude Code is not using this account's own sign-in: a setting on this computer or in this project points it at another login",
	loginExited:     "Claude Code stopped before it said which sign-in it is using",
	loginUnreported: "Claude Code did not say which sign-in it is using",
	loginUnreadable: "Claude Code's report of which sign-in it is using could not be read",
	loginNoAnswer:   "Claude Code did not say in time which sign-in it is using",
}

// DedicatedLoginError is a dedicated session or sign-in refused because the
// login the CLI reports is not, or is not shown to be, the account's own.
// Error is the person's text; Detail names the check for the log and carries
// no account values.
type DedicatedLoginError struct {
	failure dedicatedLoginFailure
	Detail  string
	cause   error
}

func (e *DedicatedLoginError) Error() string {
	text := dedicatedLoginText[e.failure]
	if e.cause != nil {
		return text + ": " + e.cause.Error()
	}
	return text
}

func (e *DedicatedLoginError) Is(target error) bool { return target == ErrDedicatedLogin }

func (e *DedicatedLoginError) Unwrap() error { return e.cause }

// CheckDedicatedLogin reports whether info is a first-party login with no
// other token or API key, and, when email is given and info reports one, the
// login of that email. subscriptionType is not read: no real run shows it for
// every subscription plan. An apiKeySource of "none" is the CLI's report of
// no key (claude-wire.md §`initialize` account); a tokenSource of "none" is a
// login whose tokens were blanked, and is refused.
func CheckDedicatedLogin(info provider.AccountInfo, email string) error {
	refuse := func(detail string) error {
		return &DedicatedLoginError{failure: loginRefused, Detail: detail}
	}
	switch {
	case info.APIProvider != "firstParty":
		return refuse("apiProvider is not firstParty")
	case info.TokenSource != "":
		return refuse("tokenSource is reported")
	case info.APIKeySource != "" && info.APIKeySource != "none":
		return refuse("apiKeySource is reported")
	case email != "" && info.Email != "" && !strings.EqualFold(info.Email, email):
		return refuse("email is another account's")
	}
	return nil
}

// errLoginWaitExpired is the cause of a login wait that DedicatedLoginWait
// ended.
var errLoginWaitExpired = errors.New("claude: no answer to initialize in time")

// checkDedicatedLogin sends `initialize` as the process's first input and
// checks its answer's login against email. ctx, the start, and wait bound the
// wait; a cancellation of ctx is returned as the cause.
func (s *Session) checkDedicatedLogin(ctx context.Context, email string, wait time.Duration) error {
	ctx, cancel := context.WithTimeoutCause(ctx, wait, errLoginWaitExpired)
	defer cancel()
	requestID, answer, err := s.writeControlRequest(ctx, "initialize", map[string]any{"subtype": "initialize"})
	if err != nil {
		// stdin is broken because the process is gone or going: its start
		// outcome says how, as when it ends after the write.
		return s.exitedBeforeLogin(ctx, err)
	}
	defer s.releaseControlRequest(requestID)
	var res *controlResponseResult
	select {
	case res = <-answer:
	case <-ctx.Done():
		return loginWaitEnded(ctx)
	}
	if res == nil {
		return s.exitedBeforeLogin(ctx, nil)
	}
	// An error answer carries no payload, so it is an answer without an
	// account.
	_, err = checkInitAnswer(res.payload, res.errMsg, email)
	return err
}

// checkInitAnswer reads the login from an initialize answer's payload, every
// field strictly, and checks it against email (CheckDedicatedLogin). errMsg
// is the answer's error, for the refusal of one without an account.
func checkInitAnswer(payload json.RawMessage, errMsg, email string) (provider.AccountInfo, error) {
	info, reported, err := decodeInitAccount(payload)
	if err != nil {
		return provider.AccountInfo{}, &DedicatedLoginError{failure: loginUnreadable, Detail: err.Error()}
	}
	if !reported {
		return provider.AccountInfo{}, &DedicatedLoginError{failure: loginUnreported, Detail: "initialize answered without an account " + errMsg}
	}
	if err := CheckDedicatedLogin(info, email); err != nil {
		return provider.AccountInfo{}, err
	}
	return info, nil
}

// decodeInitAccount decodes the initialize answer's `account` object, the
// fields ProbeAccount reads and apiKeySource, and reports whether the answer
// carried one.
func decodeInitAccount(payload json.RawMessage) (info provider.AccountInfo, reported bool, err error) {
	if len(payload) == 0 {
		return provider.AccountInfo{}, false, nil
	}
	var inner struct {
		Account *struct {
			Email            string `json:"email"`
			Organization     string `json:"organization"`
			SubscriptionType string `json:"subscriptionType"`
			TokenSource      string `json:"tokenSource"`
			APIKeySource     string `json:"apiKeySource"`
			APIProvider      string `json:"apiProvider"`
		} `json:"account"`
	}
	if err := json.Unmarshal(payload, &inner); err != nil {
		return provider.AccountInfo{}, false, fmt.Errorf("claude: initialize: decode account: %w", err)
	}
	if inner.Account == nil {
		return provider.AccountInfo{}, false, nil
	}
	return provider.AccountInfo{
		Email:            inner.Account.Email,
		SubscriptionType: inner.Account.SubscriptionType,
		TokenSource:      inner.Account.TokenSource,
		APIKeySource:     inner.Account.APIKeySource,
		APIProvider:      inner.Account.APIProvider,
		OrgName:          inner.Account.Organization,
	}, true, nil
}

// exitedBeforeLogin is the refusal of a process whose read loop ends before
// it answers `initialize`. The start outcome the read loop settles is the
// cause, so a failure the CLI wrote (a resume it could not load) stays
// matchable; failed is a write error to report when the outcome is none.
func (s *Session) exitedBeforeLogin(ctx context.Context, failed error) error {
	select {
	case <-s.readDone:
	case <-ctx.Done():
		return loginWaitEnded(ctx)
	}
	cause := s.start.err
	if cause == nil {
		cause = failed
	}
	return &DedicatedLoginError{failure: loginExited, Detail: "the process ended before it answered initialize", cause: cause}
}

// loginWaitEnded is the error of a login wait whose ctx ended: no answer in
// time, or the caller's cancellation as the cause.
func loginWaitEnded(ctx context.Context) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, errLoginWaitExpired) {
		return &DedicatedLoginError{failure: loginNoAnswer, Detail: cause.Error()}
	}
	return fmt.Errorf("claude: the start ended before Claude Code reported its login: %w", cause)
}

// admission holds the events of a dedicated session until its owner
// publishes them (PublishEvents), then passes each event straight on. A
// session closed before publication drops what it held and delivers nothing
// after, so a refused session delivers nothing. A pooled session has no
// admission, and its events go straight to the caller.
type admission struct {
	deliver func(provider.ProviderEvent)
	// published closes when a publication has delivered everything held.
	published chan struct{}

	mu    sync.Mutex
	state admissionState
	held  []provider.ProviderEvent
}

type admissionState uint8

const (
	admissionHolding admissionState = iota
	admissionPublishing
	admissionOpen
	admissionClosed
)

func newAdmission(deliver func(provider.ProviderEvent)) *admission {
	return &admission{deliver: deliver, published: make(chan struct{})}
}

func (a *admission) emit(evt provider.ProviderEvent) {
	a.mu.Lock()
	switch a.state {
	case admissionHolding, admissionPublishing:
		a.held = append(a.held, evt)
		a.mu.Unlock()
	case admissionOpen:
		a.mu.Unlock()
		a.deliver(evt)
	case admissionClosed:
		a.mu.Unlock()
	}
}

// publish delivers the held events in order, outside the lock, including
// those held while it delivers, and then opens the admission. Only the first
// call on a held admission acts.
func (a *admission) publish() {
	a.mu.Lock()
	if a.state != admissionHolding {
		a.mu.Unlock()
		return
	}
	a.state = admissionPublishing
	for len(a.held) > 0 {
		batch := a.held
		a.held = nil
		a.mu.Unlock()
		for _, evt := range batch {
			a.deliver(evt)
		}
		a.mu.Lock()
	}
	a.state = admissionOpen
	a.mu.Unlock()
	close(a.published)
}

// close drops what a held admission holds and everything after, or waits
// for a publication in progress to end, so nothing is delivered after the
// session's Close returns.
func (a *admission) close() {
	a.mu.Lock()
	switch a.state {
	case admissionHolding:
		a.state = admissionClosed
		a.held = nil
		a.mu.Unlock()
	case admissionPublishing:
		a.mu.Unlock()
		<-a.published
	case admissionOpen, admissionClosed:
		a.mu.Unlock()
	}
}
