// Package codexapp owns application-facing Codex controls and cached global
// reads. Thread send/rollback transactions, account switching, and session
// lifecycle remain with their existing owners.
package codexapp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/codexskills"
	"agent-overflow/internal/codexusage"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/slicesx"
)

const backgroundTerminalStopTimeout = 10 * time.Second

// skillsReadTimeout bounds one shared skills read: a live session's
// request, then the fallback process's own bound.
const skillsReadTimeout = 2 * codex.DefaultSkillsListTimeout

type AccountSelection struct {
	ID    string
	Email string
}

// SessionLookup returns the Codex session for a thread and whether any live
// provider session exists. A nil session with active=true is a provider
// mismatch, distinct from a thread with no live session.
type SessionLookup func(threadID string) (session *codex.Session, active bool)

type Deps struct {
	// Reaper ends the provider processes this service starts if the
	// backend dies first.
	Reaper           procutil.Reaper
	Session          SessionLookup
	ConnForBinary    func(binary string) (*codex.Conn, func())
	AnyConn          func(accountID string) (*codex.Conn, func())
	SessionForBinary func(binary string) *codex.Session
	AnySession       func() (session *codex.Session, accountID string)
	Binary           func() string
	CustomEnv        func() map[string]string
	ProbeEnv         func() provider.EnvInput
	ProbeWorkDir     func() string
	LifeContext      func() context.Context
	ActiveAccount    func() AccountSelection
	SkillsCache      *codexskills.Cache
	UsageCache       *codexusage.Cache
}

type Service struct {
	deps        Deps
	skillsCache *codexskills.Cache
	usageCache  *codexusage.Cache
}

func New(deps Deps) *Service {
	skillsCache := deps.SkillsCache
	if skillsCache == nil {
		skillsCache = codexskills.New()
	}
	usageCache := deps.UsageCache
	if usageCache == nil {
		usageCache = codexusage.New()
	}
	return &Service{deps: deps, skillsCache: skillsCache, usageCache: usageCache}
}

// CleanBackgroundTerminals terminates every background terminal one Codex
// thread of threadID's session holds: the agent thread agentThreadID, or the
// root's for "".
func (s *Service) CleanBackgroundTerminals(threadID, agentThreadID string) error {
	session, active := s.session(threadID)
	if !active {
		return fmt.Errorf("app: clean codex background terminals: no active session for thread %s", threadID)
	}
	if session == nil {
		return fmt.Errorf("app: clean codex background terminals: thread %s is not a Codex thread", threadID)
	}
	ctx, cancel := context.WithTimeout(s.lifeContext(), backgroundTerminalStopTimeout)
	defer cancel()
	return session.CleanBackgroundTerminals(ctx, agentThreadID)
}

// TerminateBackgroundTerminal terminates one background terminal by its
// process id in the table of agentThreadID, or the root's for "".
func (s *Service) TerminateBackgroundTerminal(threadID, agentThreadID, processID string) (bool, error) {
	session, active := s.session(threadID)
	if !active {
		return false, fmt.Errorf("app: terminate codex background terminal: no active session for thread %s", threadID)
	}
	if session == nil {
		return false, fmt.Errorf("app: terminate codex background terminal: thread %s is not a Codex thread", threadID)
	}
	ctx, cancel := context.WithTimeout(s.lifeContext(), backgroundTerminalStopTimeout)
	defer cancel()
	return session.TerminateBackgroundTerminal(ctx, agentThreadID, processID)
}

// StopSubagent interrupts the live child turn owned by launchID. Codex's
// typed ownership map prevents a caller-supplied id from targeting the root or
// an unrelated child. false, nil means the child was already terminal.
func (s *Service) StopSubagent(threadID, launchID string) (bool, error) {
	session, active := s.session(threadID)
	if !active {
		return false, fmt.Errorf("app: stop Codex subagent: no active session for thread %s", threadID)
	}
	if session == nil {
		return false, fmt.Errorf("app: stop Codex subagent: thread %s is not a Codex thread", threadID)
	}
	ctx, cancel := context.WithTimeout(s.lifeContext(), backgroundTerminalStopTimeout)
	defer cancel()
	return session.InterruptSubagent(ctx, launchID)
}

func (s *Service) Skills(ctx context.Context, workspacePath string, forceReload bool) (codexskills.CwdSkills, error) {
	workspacePath = strings.TrimSpace(workspacePath)
	if workspacePath == "" {
		return codexskills.CwdSkills{}, errors.New("codex skills: workspace path required")
	}
	if !filepath.IsAbs(workspacePath) {
		return codexskills.CwdSkills{}, fmt.Errorf("codex skills: workspace path %q must be absolute", workspacePath)
	}
	binary := s.binary()
	key := codexskills.Key(binary, workspacePath)
	fetch := func() (codexskills.CwdSkills, error) {
		ctx, cancel := context.WithTimeout(s.lifeContext(), skillsReadTimeout)
		defer cancel()
		return s.readSkills(ctx, binary, workspacePath, forceReload)
	}
	var (
		skills codexskills.CwdSkills
		err    error
	)
	if forceReload {
		skills, err = s.skillsCache.Refresh(ctx, key, fetch)
	} else {
		skills, err = s.skillsCache.Get(ctx, key, fetch)
	}
	if err != nil {
		return codexskills.CwdSkills{}, err
	}
	skills.Skills = slicesx.OrEmpty(skills.Skills)
	skills.Errors = slicesx.OrEmpty(skills.Errors)
	return skills, nil
}

func (s *Service) readSkills(ctx context.Context, binary, cwd string, forceReload bool) (codexskills.CwdSkills, error) {
	cwds := []string{cwd}
	if s.deps.ConnForBinary != nil {
		if conn, release := s.deps.ConnForBinary(binary); conn != nil {
			entries, err := conn.ListSkills(ctx, cwds, forceReload)
			if release != nil {
				release()
			}
			if err == nil {
				return skillsEntryForCwd(entries, cwd)
			}
			log.Printf("codex skills: live connection read failed, falling back to a fresh process: %v", err)
		}
	} else if s.deps.SessionForBinary != nil {
		if session := s.deps.SessionForBinary(binary); session != nil {
			entries, err := session.ListSkills(ctx, cwds, forceReload)
			if err == nil {
				return skillsEntryForCwd(entries, cwd)
			}
			log.Printf("codex skills: live session read failed, falling back to a fresh process: %v", err)
		}
	}
	if strings.TrimSpace(binary) == "" {
		return codexskills.CwdSkills{}, errors.New("codex skills: codex binary not configured")
	}
	env := map[string]string(nil)
	if s.deps.CustomEnv != nil {
		env = s.deps.CustomEnv()
	}
	fetcher := &codex.SkillsFetcher{Binary: binary, WorkDir: cwd, Env: provider.EnvInput{Custom: env}, Reaper: s.deps.Reaper}
	entries, err := fetcher.Fetch(ctx, cwds, forceReload)
	if err != nil {
		return codexskills.CwdSkills{}, err
	}
	return skillsEntryForCwd(entries, cwd)
}

func skillsEntryForCwd(entries []codexskills.CwdSkills, cwd string) (codexskills.CwdSkills, error) {
	for _, entry := range entries {
		if entry.Cwd == cwd {
			return entry, nil
		}
	}
	if len(entries) == 1 {
		return entries[0], nil
	}
	return codexskills.CwdSkills{}, fmt.Errorf(
		"codex skills: response carried %d entries, none matching %q", len(entries), cwd,
	)
}

// ResetSkills invalidates every cached cwd after Codex's payload-free
// skills/changed notification.
func (s *Service) ResetSkills() { s.skillsCache.Reset() }

type AccountUsageResult struct {
	Usage        codex.AccountUsage
	AccountEmail string
}

// lifeContext is the backend's lifetime. A Service built without one, as
// internal/app's binding tests build it, has no shutdown to end its reads.
func (s *Service) lifeContext() context.Context {
	if s.deps.LifeContext != nil {
		return s.deps.LifeContext()
	}
	return context.Background()
}

func (s *Service) AccountUsage() (*AccountUsageResult, error) {
	selection := AccountSelection{}
	if s.deps.ActiveAccount != nil {
		selection = s.deps.ActiveAccount()
	}
	binary := s.binary()
	key := codexusage.Key(binary, selection.ID)
	usage, err := s.usageCache.Get(s.lifeContext(), key, func(context.Context) (codex.AccountUsage, error) {
		return s.readAccountUsage(s.lifeContext(), binary, selection.ID)
	})
	if err != nil {
		if errors.Is(err, codex.ErrAccountUsageUnavailable) {
			log.Printf("codex account usage unavailable: %v", err)
			return nil, nil
		}
		return nil, err
	}
	if usage.Empty() {
		return nil, nil
	}
	return &AccountUsageResult{Usage: usage, AccountEmail: strings.TrimSpace(selection.Email)}, nil
}

func (s *Service) readAccountUsage(ctx context.Context, binary, accountID string) (codex.AccountUsage, error) {
	if s.deps.AnyConn != nil {
		if conn, release := s.deps.AnyConn(accountID); conn != nil {
			usage, err := conn.ReadAccountUsage(ctx)
			if release != nil {
				release()
			}
			if err == nil || errors.Is(err, codex.ErrAccountUsageUnavailable) {
				return usage, err
			}
			log.Printf("codex account usage: live connection read failed, falling back to a fresh process: %v", err)
		}
	} else if s.deps.AnySession != nil {
		if session, sessionAccountID := s.deps.AnySession(); session != nil && sessionAccountID == accountID {
			usage, err := session.ReadAccountUsage(ctx)
			if err == nil || errors.Is(err, codex.ErrAccountUsageUnavailable) {
				return usage, err
			}
			log.Printf("codex account usage: live session read failed, falling back to a fresh process: %v", err)
		}
	}
	if strings.TrimSpace(binary) == "" {
		return codex.AccountUsage{}, errors.New("codex account usage: codex binary not configured")
	}
	workDir := ""
	if s.deps.ProbeWorkDir != nil {
		workDir = s.deps.ProbeWorkDir()
	}
	var env provider.EnvInput
	if s.deps.ProbeEnv != nil {
		env = s.deps.ProbeEnv()
	}
	fetcher := &codex.AccountUsageFetcher{Binary: binary, WorkDir: workDir, Env: env, Reaper: s.deps.Reaper}
	return fetcher.Fetch(ctx)
}

func (s *Service) session(threadID string) (*codex.Session, bool) {
	if s == nil || s.deps.Session == nil {
		return nil, false
	}
	return s.deps.Session(threadID)
}

func (s *Service) binary() string {
	if s == nil || s.deps.Binary == nil {
		return ""
	}
	return s.deps.Binary()
}
