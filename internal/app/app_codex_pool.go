package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/harness/control"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/provideraccounts"
)

// codexConnIdleGrace keeps an idle shared Codex app-server warm for 5 minutes
// after its last thread detaches so switching between threads does not pay
// another ~190 MiB cold process startup.
const codexConnIdleGrace = 5 * time.Minute

func codexPoolKey(
	binary string,
	identity providerBinaryIdentity,
	accountSelection providerAccountSelection,
	env provider.EnvInput,
	isolateThreadID string,
) string {
	h := sha256.New()
	writePart := func(label, val string) {
		_, _ = fmt.Fprintf(h, "%s=%s\x00", label, val)
	}
	writePart("binary", strings.TrimSpace(binary))
	writePart("resolved", identity.path)
	writePart("size", fmt.Sprintf("%d", identity.size))
	writePart("mtime", fmt.Sprintf("%d", identity.modUnixNano))
	writePart("accountId", accountSelection.AccountID)
	writePart("accountGen", fmt.Sprintf("%d", accountSelection.Generation))
	if isolateThreadID != "" {
		writePart("thread", isolateThreadID)
	}
	writePart("env", env.Fingerprint())
	// Prefix places provider and account id before the hash so DrainPrefix and
	// BorrowMatching never misparse binary paths containing '|'.
	return fmt.Sprintf("codex|%s|%s", accountSelection.AccountID, hex.EncodeToString(h.Sum(nil)[:16]))
}

// acquireCodexConn returns a shared *codex.Conn for this thread's pool key,
// dialing and verifying the account on first acquire. In isolated harness
// boots, each thread gets its own pool key to preserve single-engine mock
// isolation across existing Playwright specs.
func (a *App) acquireCodexConn(
	ctx context.Context,
	threadID string,
	home provider.Home,
	binary string,
	workDir string,
	env provider.EnvInput,
	accountSelection *providerAccountSelection,
	account *provideraccountapp.DedicatedUse,
) (*codex.Conn, func(), string, error) {
	identity, _ := a.resolveProviderBinaryIdentity(string(provider.Codex))
	isolateThreadID := ""
	idleGrace := codexConnIdleGrace
	connWorkDir := providerProbeWorkDir()
	if a.providerExtraEnv[control.EnvAddr] != "" {
		isolateThreadID = threadID
		idleGrace = 0
		connWorkDir = workDir
	}
	selection := *accountSelection
	key := codexPoolKey(binary, identity, selection, env, isolateThreadID)
	if account != nil {
		key = dedicatedCodexPrefix(account.AccountID) + key
	}

	rawConn, release, err := a.sessionManager().runtime.Connections().Acquire(
		ctx,
		key,
		idleGrace,
		func(dialCtx context.Context) (provider.Connection, error) {
			return a.dialCodexSession(dialCtx, codex.ConnConfig{
				Binary:      binary,
				Home:        home,
				WorkDir:     connWorkDir,
				Env:         env,
				EventLogger: a.logger,
				Reaper:      a.groupReaper("codex session"),
				ThreadID:    "codex-conn",
			}, selection, account)
		},
	)
	if err != nil {
		return nil, nil, "", err
	}
	if account == nil && accountSelection.AccountID != "" && a.providerAccounts != nil {
		if account, ok := a.providerAccounts.Get(
			string(provider.Codex),
			accountSelection.AccountID,
			time.Now(),
		); ok {
			accountSelection.Account = providerAccountInfo(account)
		}
	}
	return rawConn.(*codex.Conn), release, key, nil
}

func (a *App) borrowCodexConnForBinary(binary string) (*codex.Conn, func()) {
	if a.sessionRuntime == nil {
		return nil, nil
	}
	want := strings.TrimSpace(binary)
	if want == "" {
		want = "codex"
	}
	conn, release, ok := a.sessionRuntime.Connections().BorrowMatching(func(key string, c provider.Connection) bool {
		cc, isCodex := c.(*codex.Conn)
		if !isCodex || !strings.HasPrefix(key, "codex|") {
			return false
		}
		got := strings.TrimSpace(cc.Binary())
		if got == "" {
			got = "codex"
		}
		return got == want
	})
	if !ok {
		return nil, nil
	}
	return conn.(*codex.Conn), release
}

func (a *App) borrowCodexConnForAccount(accountID string) (*codex.Conn, func()) {
	if a.sessionRuntime == nil {
		return nil, nil
	}
	conn, release, ok := a.sessionRuntime.Connections().BorrowMatching(func(key string, c provider.Connection) bool {
		if _, isCodex := c.(*codex.Conn); !isCodex {
			return false
		}
		parts := strings.SplitN(key, "|", 3)
		return len(parts) == 3 && parts[0] == "codex" && parts[1] == accountID
	})
	if !ok {
		return nil, nil
	}
	return conn.(*codex.Conn), release
}

func (a *App) drainCodexConnections() {
	if a.sessionRuntime == nil {
		return
	}
	a.sessionRuntime.Connections().DrainPrefix("codex|")
}

func dedicatedCodexPrefix(id string) string { return "codex-dedicated|" + id + "|" }

// Both a pooled server and the fallback after an unload failure cache
// their login until process exit.
func (a *App) dialCodexSession(dialCtx context.Context, cfg codex.ConnConfig, accountSelection providerAccountSelection, account *provideraccountapp.DedicatedUse) (*codex.Conn, error) {
	var release func()
	if account != nil {
		release = account.HoldForSession()
		// The last waiter can cancel before the pool starts this dial.
		if err := dialCtx.Err(); err != nil {
			release()
			return nil, err
		}
	}
	conn, err := codex.Dial(dialCtx, cfg)
	if err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	if release != nil {
		a.holdConnectionUntilExit(conn, release)
	}
	if accountSelection.AccountID != "" && (account == nil || accountSelection.Account.Email != "") {
		accountCtx, cancelAccountRead := context.WithTimeout(
			dialCtx,
			codexAccountReadTimeout,
		)
		accountInfo, accountErr := conn.AccountInfo(accountCtx)
		cancelAccountRead()
		if accountErr == nil && account != nil {
			if !provideraccounts.IdentityFromInfo(accountSelection.Account).Confirms(provideraccounts.IdentityFromInfo(accountInfo)) {
				accountErr = errors.New("codex app-server did not confirm its dedicated account")
			}
		} else if accountErr == nil {
			var observedAccountID string
			var updatedAccount *provideraccounts.Account
			observedAccountID, updatedAccount, accountErr = a.accountIDForObservedIdentity(
				string(provider.Codex),
				accountSelection.AccountID,
				accountInfo,
			)
			if accountErr == nil && updatedAccount != nil {
				a.emitProviderAccountIfCurrent(
					string(provider.Codex),
					*updatedAccount,
					providerAccountInfo(*updatedAccount),
				)
			}
			if accountErr == nil && observedAccountID != accountSelection.AccountID {
				accountErr = fmt.Errorf(
					"codex app-server authenticated as account %q instead of selected account %q",
					observedAccountID,
					accountSelection.AccountID,
				)
			}
		}
		if accountErr != nil {
			return nil, errors.Join(accountErr, conn.Close())
		}
	}
	conn.SetSkillsChangedHandler(func() {
		a.handleCodexSkillsChanged()
	})
	conn.SetMCPStartupUpdateHandler(func(u codex.MCPStartupUpdate) {
		a.handleCodexMCPStartupUpdate(u)
	})
	conn.SetMCPOAuthCompletedHandler(func(_ string, serverName string, success bool, errMsg string) {
		a.handleCodexMCPOAuthCompleted("", serverName, success, errMsg)
	})
	return conn, nil
}
