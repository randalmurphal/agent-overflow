//go:build unix

package claude

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// dedicatedLoginConfig is a session of the account a@example.com in a new
// dedicated home, on binary.
func dedicatedLoginConfig(t *testing.T, binary string) Config {
	t.Helper()
	workspace := t.TempDir()
	home, mirror := dedicatedMirrorFor(t, workspace)
	return Config{
		Home:            home,
		MainHomeMirror:  mirror,
		DedicatedEmail:  "a@example.com",
		Binary:          binary,
		WorkDir:         workspace,
		Reaper:          procutiltest.Reaper(),
		Cleanup:         CleanupDays(0),
		SystemPromptDir: t.TempDir(),
	}
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// setLoginEmail makes the home's config name email as its login's account,
// the record the CLI reports the email from.
func setLoginEmail(t *testing.T, home provider.Home, email string) {
	t.Helper()
	dir, err := home.ClaudeConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".claude.json")
	config := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
	}
	config["oauthAccount"] = map[string]any{"emailAddress": email}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(data))
}

// A dedicated session starts when the CLI reports the account's own
// subscription login, with or without its email.
func TestDedicatedSessionStartsOnTheAccountsLogin(t *testing.T) {
	t.Parallel()
	for name, email := range map[string]string{"no email reported": "", "the account's email": "a@example.com"} {
		cfg := dedicatedLoginConfig(t, testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil))
		if email != "" {
			setLoginEmail(t, cfg.Home, email)
		}
		s, err := startSession(t, t.Context(), cfg, func(provider.ProviderEvent) {})
		if err != nil {
			t.Errorf("%s: NewSession: %v", name, err)
			continue
		}
		closeSession(t, s)
	}
}

// A setting that points the CLI at another login, or a login of another
// account, refuses the session.
func TestDedicatedSessionRefusesAnotherLogin(t *testing.T) {
	t.Parallel()
	for name, settings := range map[string]string{
		"a project token":    `{"env": {"ANTHROPIC_AUTH_TOKEN": "t"}}`,
		"a project provider": `{"env": {"CLAUDE_CODE_USE_BEDROCK": "1"}}`,
		"a project API key":  `{"env": {"ANTHROPIC_API_KEY": "k"}}`,
		"another account":    "",
	} {
		cfg := dedicatedLoginConfig(t, testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil))
		if settings != "" {
			writeTestFile(t, filepath.Join(cfg.WorkDir, ".claude", "settings.json"), settings)
		} else {
			setLoginEmail(t, cfg.Home, "b@example.com")
		}
		_, err := startSession(t, t.Context(), cfg, func(provider.ProviderEvent) {})
		if !errors.Is(err, ErrDedicatedLogin) || err.Error() != dedicatedLoginText[loginRefused] {
			t.Errorf("%s: NewSession error = %v, want the refusal", name, err)
		}
	}
}

// A dedicated session that does not prove its login fails closed, each way
// with its own text, and leaves no process and no temporary file behind.
func TestDedicatedSessionFailsClosed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer  string
		failure dedicatedLoginFailure
		wait    time.Duration
	}{
		"another login":       {answer: "bedrock", failure: loginRefused},
		"exit before answer":  {answer: "exit", failure: loginExited},
		"error answer":        {answer: "error", failure: loginUnreported},
		"answer, no account":  {answer: "none", failure: loginUnreported},
		"unreadable account":  {answer: "unreadable", failure: loginUnreadable},
		"no answer, no exit":  {answer: "silent", failure: loginNoAnswer, wait: 300 * time.Millisecond},
		"conversation absent": {answer: "gone", failure: loginExited},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, pidFile := loginAnswerConfig(t, tc.answer)
			cfg.loginWait = tc.wait
			var delivered []provider.ProviderEvent
			_, err := startSession(t, t.Context(), cfg, func(evt provider.ProviderEvent) { delivered = append(delivered, evt) })
			want := dedicatedLoginText[tc.failure]
			if !errors.Is(err, ErrDedicatedLogin) || !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("NewSession error = %v, want %q", err, want)
			}
			if tc.answer == "gone" && !errors.Is(err, ErrSessionNotFound) {
				t.Errorf("NewSession error = %v, want the absent conversation kept", err)
			}
			if len(delivered) != 0 {
				t.Errorf("a refused session delivered %d events, want none", len(delivered))
			}
			assertNothingLeft(t, cfg, pidFile)
		})
	}
}

// loginAnswerConfig is a dedicated session on loginAnswerScript answering
// answer, with a system prompt file, and the file its pid is written to.
func loginAnswerConfig(t *testing.T, answer string) (Config, string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	cfg := dedicatedLoginConfig(t, mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), loginAnswerScript))
	cfg.SystemPrompt = "prompt"
	cfg.Env = provider.EnvInput{Custom: map[string]string{"LOGIN_ANSWER": answer, "PID_FILE": pidFile}}
	return cfg, pidFile
}

// assertNothingLeft checks that a refused session left no temporary file and
// no process.
func assertNothingLeft(t *testing.T, cfg Config, pidFile string) {
	t.Helper()
	left, err := os.ReadDir(cfg.SystemPromptDir)
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left = %v, %v; want none", left, err)
	}
	pid := readPID(t, pidFile)
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("process %d after the refusal: signal 0 = %v, want it gone", pid, err)
	}
}

func readPID(t *testing.T, pidFile string) int {
	t.Helper()
	var data []byte
	waitfor.Until(t, "the child's pid", func() bool {
		var err error
		data, err = os.ReadFile(pidFile)
		return err == nil && len(data) > 0
	})
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("pid %q: %v", data, err)
	}
	return pid
}

// The login wait ends with the caller's start, which is the cause, and the
// refused session leaves nothing.
func TestTheDedicatedLoginWaitEndsWithItsStart(t *testing.T) {
	t.Parallel()
	cfg, pidFile := loginAnswerConfig(t, "silent")
	cfg.loginWait = 30 * time.Second
	ctx, cancel := context.WithCancelCause(t.Context())
	stop := errors.New("the start was canceled")
	go func() {
		readPID(t, pidFile)
		cancel(stop)
	}()
	_, err := startSession(t, ctx, cfg, func(provider.ProviderEvent) {})
	if !errors.Is(err, stop) || errors.Is(err, ErrDedicatedLogin) {
		t.Fatalf("NewSession error = %v, want the start's cancellation", err)
	}
	assertNothingLeft(t, cfg, pidFile)
}

// An admitted session's process outlives the start's context.
func TestAnAdmittedSessionOutlivesItsStart(t *testing.T) {
	t.Parallel()
	start, cancel := context.WithCancel(t.Context())
	cfg, _ := loginAnswerConfig(t, "question-then-own")
	s, err := startSession(t, start, cfg, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewDedicatedSession: %v", err)
	}
	t.Cleanup(func() { closeSession(t, s) })
	cancel()
	// A question's answer is written on the process's own context, which a
	// cancellation reaches before cancel returns.
	if err := s.RespondToUserInput(t.Context(), provider.UserInputResponse{RequestID: "early-question", Decision: "accept"}); err != nil {
		t.Fatalf("answering on the process after the start's context ended: %v", err)
	}
}

// What a dedicated session's CLI writes before it is published reaches the
// caller only when it is: in order, after PublishEvents, and never when the
// session is refused.
func TestADedicatedSessionsEarlyEventsWaitForItsPublication(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer string
		admit  bool
	}{"admitted": {"init-then-own", true}, "refused": {"init-then-bedrock", false}} {
		cfg, _ := loginAnswerConfig(t, tc.answer)
		var mu sync.Mutex
		var kinds []provider.EventKind
		got := func() []provider.EventKind {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(kinds)
		}
		s, err := startSession(t, t.Context(), cfg, func(evt provider.ProviderEvent) {
			mu.Lock()
			kinds = append(kinds, evt.Kind)
			mu.Unlock()
		})
		if (err == nil) != tc.admit {
			t.Fatalf("%s: NewDedicatedSession error = %v", name, err)
		}
		if !tc.admit {
			if len(got()) != 0 {
				t.Errorf("%s: events = %v, want none", name, got())
			}
			continue
		}
		if len(got()) != 0 {
			t.Errorf("%s: events before PublishEvents = %v, want none", name, got())
		}
		s.PublishEvents()
		if events := got(); len(events) == 0 || events[0] != provider.EventInit {
			t.Errorf("%s: events = %v, want the early init first", name, events)
		}
		closeSession(t, s)
	}
}

// A process that ends before initialize is written keeps its start outcome
// as the cause, as one that ends after the write does.
func TestALoginWriteToAnEndedProcessKeepsItsStartOutcome(t *testing.T) {
	t.Parallel()
	cfg, _ := loginAnswerConfig(t, "gone-unread")
	cfg.Home, cfg.MainHomeMirror, cfg.DedicatedEmail = providertest.Home(), claudeconfig.Mirror{}, ""
	s, err := NewSession(t.Context(), testThread, cfg, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	<-s.readDone
	err = s.checkDedicatedLogin(t.Context(), "", time.Minute)
	if !errors.Is(err, ErrDedicatedLogin) || !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("login check after the process ended = %v, want the absent conversation kept", err)
	}
}

// loginAnswerScript answers the initialize it reads first as LOGIN_ANSWER
// says. It writes its pid to PID_FILE once it has read initialize;
// gone-unread ends without reading it.
const loginAnswerScript = `#!/bin/sh
answer() { printf '{"type":"control_response","response":{"subtype":"%s","request_id":"%s",%s}}\n' "$1" "$reqid" "$2"; }
case "$LOGIN_ANSWER" in
  gone-unread) ;;
  *) IFS= read -r line ;;
esac
printf '%s' "$$" > "$PID_FILE.tmp" && mv "$PID_FILE.tmp" "$PID_FILE"
reqid=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
init='{"type":"system","subtype":"init","session_id":"s-early","model":"claude-opus-4-7","cwd":"/tmp","tools":[]}'
case "$LOGIN_ANSWER" in
  exit) exit 3 ;;
  gone-unread)
    printf '%s\n' '{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"errors":["No conversation found with session ID: x"]}'
    exec 0<&-
    exit 1 ;;
  init-then-own) printf '%s\n' "$init"; answer success '"response":{"account":{"apiProvider":"firstParty"}}' ;;
  init-then-bedrock) printf '%s\n' "$init"; answer success '"response":{"account":{"apiProvider":"bedrock"}}' ;;
  question-then-own)
    printf '%s\n' '{"type":"control_request","request_id":"early-question","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","options":[{"label":"A","description":""}]}]}}}'
    answer success '"response":{"account":{"apiProvider":"firstParty"}}' ;;
  gone)
    printf '%s\n' '{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"errors":["No conversation found with session ID: x"]}'
    exit 1 ;;
  bedrock) answer success '"response":{"account":{"apiProvider":"bedrock"}}' ;;
  error) answer error '"error":"refused"' ;;
  none) answer success '"response":{}' ;;
  unreadable) answer success '"response":{"account":"text"}' ;;
esac
cat >/dev/null
`
