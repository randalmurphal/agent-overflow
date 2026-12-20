package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/accountswitch"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/threadmode"

	"github.com/google/uuid"
)

// switchWatch is the coordinator of an App whose clock a test moves, and the
// switches it attempts and reports.
type switchWatch struct {
	offset   atomic.Int64 // added to the wall clock, in nanoseconds
	switches atomic.Int32 // Deps.Switch calls
	mu       sync.Mutex
	reports  []accountswitch.Report
}

func (w *switchWatch) now() time.Time { return time.Now().Add(time.Duration(w.offset.Load())) }

// watchAccountSwitch builds app's coordinator on a clock the test moves and
// records every switch it attempts or reports.
func watchAccountSwitch(app *App) *switchWatch {
	w := &switchWatch{}
	app.accountSwitchCheckInterval = 10 * time.Millisecond
	app.accountSwitcherOnce.Do(func() {
		deps := app.accountSwitchDeps()
		deps.Now = w.now
		switchFn := deps.Switch
		deps.Switch = func(providerName, fromID, accountID string) (accountswitch.SwitchOutcome, error) {
			w.switches.Add(1)
			return switchFn(providerName, fromID, accountID)
		}
		app.accountSwitcher = accountswitch.New(deps, accountswitch.WithCheckInterval(app.accountSwitchCheckInterval))
	})
	app.setTestEmitHook(func(name string, data any) {
		if name != string(eventchan.ProviderAccountAutoSwitch) {
			return
		}
		w.mu.Lock()
		w.reports = append(w.reports, data.(accountswitch.Report))
		w.mu.Unlock()
	})
	return w
}

func (w *switchWatch) noSwitch(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := w.switches.Load(); n != 0 || len(w.reports) != 0 {
		t.Fatalf("switches attempted = %d, reports = %+v; want none", n, w.reports)
	}
}

func startWatchedAccountSwitch(t *testing.T, app *App) {
	t.Helper()
	app.startAccountSwitch()
	t.Cleanup(app.accountSwitch().Stop)
}

func emitReading(app *App, providerName, accountID string, at time.Time, limits ...provider.RateLimitEntry) {
	app.emit(provider.UsageChannel.With(provider.UsageEvent{
		Action: "rate_limits",
		RateLimits: &provider.RateLimitsSnapshot{
			Provider: providerName, AccountID: accountID, Limits: limits,
			UpdatedAt: at.UnixMilli(), Complete: true,
		},
	}))
}

func usageNotices(t *testing.T, app *App, threadID string) []string {
	t.Helper()
	return timelineRows(t, app.store, threadID, "notification", noticeKindAccountAutoSwitch)
}

// agyUsageLimitSession is the conversation id the mock agy gives its session.
const agyUsageLimitSession = "agy-usage-limit"

// installUsageLimitAgy gives the app a mock `agy acp` whose first prompt ends
// with end_turn after writing a quota error step (step_type 17) into the
// session's conversation database, as agy does when it runs out of quota,
// and whose later prompts answer "resumed". `agy -p /usage` fails, so the
// only readings are the ones the test publishes. It returns the file every
// prompt is logged to.
func installUsageLimitAgy(t *testing.T, app *App) string {
	t.Helper()
	dir := t.TempDir()
	template := filepath.Join(dir, "quota-error.db")
	db, err := sql.Open("sqlite", template)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, error_details BLOB, step_payload BLOB);
		INSERT INTO steps (idx, step_type, error_details, step_payload) VALUES (0, 17, CAST('RESOURCE_EXHAUSTED: QUOTA_EXHAUSTED for gemini-3.1-pro-high' AS BLOB), X'');`)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	conversations := filepath.Join(app.agyAppDataDir(), "conversations")
	prompts := filepath.Join(dir, "prompts.log")
	script := `#!/bin/bash
case "$1" in
mcp) echo 'No MCP servers configured.'; exit 0 ;;
-p|--print*) echo 'usage unavailable' >&2; exit 1 ;;
esac
sid=` + agyUsageLimitSession + `
n=0
while IFS= read -r line; do
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  if [ -z "$id" ]; then continue; fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"antigravity-mock","version":"1.5.13"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{},"resume":{},"close":{}}}}}\n' "$id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"%s","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"gemini-3.1-pro-high","options":[{"value":"gemini-3.1-pro-high","name":"Gemini 3.1 Pro (High)"}]}],"modes":{"currentModeId":"auto","availableModes":[{"id":"ask","name":"Ask"},{"id":"auto","name":"Auto"},{"id":"plan","name":"Plan"}]}}}\n' "$id" "$sid"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"'; then
    printf '%s\n' "$line" >> ` + stringsx.ShellQuote(prompts) + `
    n=$((n + 1))
    if [ "$n" -eq 1 ]; then
      /bin/mkdir -p ` + stringsx.ShellQuote(conversations) + `
      /bin/cp ` + stringsx.ShellQuote(template) + ` ` + stringsx.ShellQuote(conversations) + `/"$sid".db
    else
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"resumed"}}}}\n' "$sid"
    fi
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
  else
    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
  fi
done
`
	binary := filepath.Join(dir, "mock-agy-usage-limit.sh")
	mockexec.Write(t, binary, script)
	if _, err := app.settings.Update(map[string]any{"agyBinaryPath": binary, "accountAutoContinue": true}); err != nil {
		t.Fatal(err)
	}
	return prompts
}

// installSingleAgyAccount saves and selects the one Antigravity account.
func installSingleAgyAccount(t *testing.T, app *App, id string) {
	t.Helper()
	accounts, err := provideraccounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.UpsertAndActivate(provideraccounts.Account{
		ID: id, Provider: string(provider.Agy), Email: id + "@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	attachProviderAccountStoresForTest(t, app, accounts, newTestProviderCredentials(t, t.TempDir()))
}

// singleClaudeAccountNotice is the notice a Claude thread on its only
// account gets when a usage limit refuses it with auto-continue on and the
// account's limit resets at resetAt.
func singleClaudeAccountNotice(t *testing.T, resetAt time.Time) string {
	t.Helper()
	app := newTestAppWithStore(t)
	app.ensureTriageRouter()
	watch := watchAccountSwitch(app)
	rig := newAutoSwitchRig(t, app, string(provider.Claude), "only")
	rig.settings(t, map[string]any{"accountAutoContinue": true})
	emitReading(app, string(provider.Claude), "only", time.Now(),
		provider.RateLimitEntry{LimitID: "session", UsedPercent: 100, WindowMins: 300, ResetsAt: resetAt.Unix()})
	thread := autoSwitchThread("claude-single", string(provider.Claude), "claude-opus-5")
	putAccountSession(t, app, thread, "only")
	startWatchedAccountSwitch(t, app)

	app.dispatchTurnObservers(thread.ID, usageLimitRefusal(thread.ID))
	rig.settle(t)
	notices := usageNotices(t, app, thread.ID)
	if len(notices) != 1 {
		t.Fatalf("Claude single-account notices = %q, want one", notices)
	}
	watch.noSwitch(t)
	return notices[0]
}

// An Antigravity thread that a quota error step stops waits for the reset
// and then continues, exactly as a Claude thread on its only account does:
// the same notice, the continue message once, and no switch. The reset is
// confirmed by a reading taken after it, or by the grace after it when no
// reading comes.
func TestAgyUsageLimitWaitsAndContinuesLikeASingleClaudeAccount(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(time.Hour).Truncate(time.Second)
	want := "This account is out of usage for this model until " +
		resetAt.Local().Format("Mon 3:04 PM") + ". This thread continues then."
	if got := singleClaudeAccountNotice(t, resetAt); got != want {
		t.Fatalf("Claude single-account notice = %q, want %q", got, want)
	}

	for _, confirm := range []string{"reading", "grace"} {
		t.Run(confirm, func(t *testing.T) {
			t.Parallel()
			app, bus := setupE2EApp(t)
			resumeFlushDispatch(app)
			t.Cleanup(func() { app.flushDispatch.wg.Wait() })
			watch := watchAccountSwitch(app)
			installSingleAgyAccount(t, app, "agy-one")
			prompts := installUsageLimitAgy(t, app)
			gemini := provider.RateLimitEntry{LimitID: "gemini-5h", UsedPercent: 100, WindowMins: 300, ResetsAt: resetAt.Unix()}
			emitReading(app, string(provider.Agy), "agy-one", time.Now(), gemini)
			thread, err := createTestThread(t, app, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", threadmode.ModeChat)
			if err != nil {
				t.Fatal(err)
			}
			startWatchedAccountSwitch(t, app)
			t.Cleanup(func() { stopSessionChecked(t, app, thread.ID) })

			if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, "go", pageSendOptions(uuid.NewString())); err != nil {
				t.Fatalf("SendMessage: %v", err)
			}
			bus.nextProviderEventOfKind(t, provider.EventTurnComplete, 10*time.Second)
			waitForCondition(t, "the usage-limit notice", func() bool { return len(usageNotices(t, app, thread.ID)) > 0 })
			if got := usageNotices(t, app, thread.ID); len(got) != 1 || got[0] != want {
				t.Fatalf("Antigravity notices = %q, want the Claude single-account notice %q", got, want)
			}
			continues := func() int {
				text, err := os.ReadFile(prompts)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Count(string(text), accountswitch.ContinueMessage)
			}
			// A reading before the reset runs the continue check, which keeps
			// the thread waiting.
			emitReading(app, string(provider.Agy), "agy-one", time.Now(), gemini)
			(&autoSwitchRig{app: app}).settle(t)
			if n := continues(); n != 0 || len(queuedMessages(app, thread.ID)) != 0 {
				t.Fatalf("continued before the reset: %d continues sent", n)
			}

			switch confirm {
			case "reading":
				watch.offset.Store(int64(time.Until(resetAt) + time.Minute))
				emitReading(app, string(provider.Agy), "agy-one", watch.now(),
					provider.RateLimitEntry{LimitID: "gemini-5h", UsedPercent: 0, WindowMins: 300, ResetsAt: resetAt.Add(5 * time.Hour).Unix()})
			case "grace":
				watch.offset.Store(int64(time.Until(resetAt) + 6*time.Minute))
			}
			waitForCondition(t, "the resumed turn's answer", func() bool { return hasAssistantText(t, app, thread.ID, "resumed") })
			if n := continues(); n != 1 {
				t.Fatalf("continue messages sent to agy = %d, want 1", n)
			}
			if rows := appOriginRows(t, app, thread.ID); len(rows) != 1 || rows[0] != accountswitch.ContinueMessage {
				t.Fatalf("app-origin rows = %q, want the continue message once", rows)
			}
			watch.noSwitch(t)
		})
	}
}
