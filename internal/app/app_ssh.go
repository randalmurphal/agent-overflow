package app

import (
	"context"
	"errors"
	"sync"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/sshsetup"
)

type appSSHSetup struct {
	mu      sync.Mutex
	manager *sshsetup.Manager
	closed  bool
	// deps replaces the system ssh client and the release feed in tests.
	deps *sshsetup.Deps
	// configIsolated pins the home whose SSH configuration
	// ListSSHConfigHosts reads to configHome, empty for none, in place of
	// this user's (ConfigureIsolation).
	configIsolated bool
	configHome     string
}

func (a *App) sshSetupManager() (*sshsetup.Manager, error) {
	s := &a.sshSetup
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrShuttingDown
	}
	if s.manager == nil {
		deps := sshsetup.Deps{Runner: sshsetup.OSRunner{}, Attacher: sshAttacher{app: a}, Release: sshsetup.NewRelease(a.version, a.gitlabReleaseClient)}
		if s.deps != nil {
			deps = *s.deps
		}
		s.manager = sshsetup.New(a.lifeCtx(), deps)
	}
	return s.manager, nil
}

func (s *appSSHSetup) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.manager != nil {
		s.manager.Close()
	}
}

// sshAttacher is the SSH setup's pairing owner: the same attached-computer
// profiles, confirmation wait and events AddBackend uses.
type sshAttacher struct{ app *App }

func (s sshAttacher) Attach(ctx context.Context, invitation string) (sshsetup.Attachment, error) {
	if s.app.backends == nil {
		return sshsetup.Attachment{}, errNoBackendProfiles
	}
	attachment, err := s.app.backends.AddUnpaired(ctx, invitation)
	if errors.Is(err, attachedbackends.ErrAlreadyConnected) {
		return sshsetup.Attachment{}, sshsetup.ErrAlreadyConnected
	}
	if err != nil {
		return sshsetup.Attachment{}, err
	}
	return sshsetup.Attachment{ID: attachment.ID, Name: attachment.Name, VerificationNumber: attachment.VerificationNumber, SessionID: attachment.SessionID}, nil
}

func (s sshAttacher) Await(ctx context.Context, attachment sshsetup.Attachment) error {
	return s.app.settleAttachment(ctx, BackendAttachment{ID: attachment.ID, Name: attachment.Name, SessionID: attachment.SessionID})
}

func (s sshAttacher) Abandon(ctx context.Context, attachment sshsetup.Attachment) (sshsetup.Abandoned, error) {
	outcome, err := s.app.backends.Abandon(ctx, attachment.ID, attachment.SessionID)
	return abandoned(outcome), err
}

// abandoned names an attached-computer abandon outcome in setup's terms.
func abandoned(outcome attachedbackends.AbandonOutcome) sshsetup.Abandoned {
	switch outcome {
	case attachedbackends.AbandonRemoved:
		return sshsetup.AbandonRemoved
	case attachedbackends.AbandonReplaced:
		return sshsetup.AbandonReplaced
	case attachedbackends.AbandonKept:
	}
	return sshsetup.AbandonKept
}

// ProbeSSHHost checks a host through this computer's SSH configuration
// without changing it: its platform, its Agent Overflow executable and
// service, how it can be reached, and whether setup can install it.
//
//ao:scope host
//ao:route home
//ao:remote
//ao:budget 80s
func (a *App) ProbeSSHHost(ctx context.Context, request sshsetup.Request) (sshsetup.Probe, error) {
	m, err := a.sshSetupManager()
	if err != nil {
		return sshsetup.Probe{}, err
	}
	return m.Probe(ctx, request)
}

// ListSSHConfigHosts lists the Host aliases in this computer's
// ~/.ssh/config that Connect over SSH accepts, as suggestions. It reads
// aliases only; see sshsetup.ConfigHosts.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) ListSSHConfigHosts(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	home := a.sshSetup.configHome
	if !a.sshSetup.configIsolated {
		var err error
		if home, err = sshsetup.UserHome(); err != nil {
			return nil, err
		}
	} else if home == "" {
		return []string{}, nil
	}
	return sshsetup.ConfigHosts(ctx, home)
}

// StartSSHConnection sets up and connects a host over SSH with full
// own-device access, which calling it is the person's consent to. It
// returns at once; GetSSHConnection reports the setup. Closing the frontend
// does not stop the independently installed remote service.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) StartSSHConnection(ctx context.Context, request sshsetup.Request) (sshsetup.Status, error) {
	if err := ctx.Err(); err != nil {
		return sshsetup.Status{}, err
	}
	m, err := a.sshSetupManager()
	if err != nil {
		return sshsetup.Status{}, err
	}
	return m.Begin(request)
}

// GetSSHConnection reads only the selected setup's bounded status.
//
//ao:scope host
//ao:route home
func (a *App) GetSSHConnection(ctx context.Context, id string) (sshsetup.Status, error) {
	if err := ctx.Err(); err != nil {
		return sshsetup.Status{}, err
	}
	m, err := a.sshSetupManager()
	if err != nil {
		return sshsetup.Status{}, err
	}
	return m.Get(id)
}

// ConfirmSSHConnection sends the number this computer already compared to
// the remote console, after the person compared it on both screens. Only a
// setup whose redemption endpoint was not authenticated waits for it.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) ConfirmSSHConnection(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m, err := a.sshSetupManager()
	if err != nil {
		return err
	}
	return m.Confirm(id)
}

// CancelSSHConnection ends a setup that has not sent its confirmation and
// retires the pairing it redeemed. It never stops the remote backend.
//
//ao:scope host
//ao:route home
func (a *App) CancelSSHConnection(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m, err := a.sshSetupManager()
	if err != nil {
		return err
	}
	m.Cancel(id)
	return nil
}

// StartSSHComputer starts a previously installed background service through
// this desktop's SSH configuration. Existing device pairing is preserved.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) StartSSHComputer(ctx context.Context, request sshsetup.Request) error {
	m, err := a.sshSetupManager()
	if err != nil {
		return err
	}
	return m.Start(ctx, request)
}
