// Package testutil provides shared test helpers for Agent Overflow integration
// tests. Mock binary writers here emit NDJSON (Claude) or JSON-RPC (Codex)
// frames from a shell script, letting tests exercise the full provider +
// triage + store pipeline without touching a real CLI.
//
// Helpers that wire up the *App itself live in the test files under
// `internal/app`, where they can reach the shell's private seams.
package testutil

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
)

// WriteMockClaudeInit writes a shell script that mimics `claude --max-turns 0`
// for the zero-token subscription probe. It emits a single system/init line
// with the provided account JSON (or no account field when empty) then waits
// for stdin close before exiting.
//
// Returns the absolute path of the generated script.
func WriteMockClaudeInit(t *testing.T, dir string, accountJSON string) string {
	t.Helper()
	initLine := `{"type":"system","subtype":"init","session_id":"probe-s1","model":"claude-opus-4-7","cwd":"/tmp","tools":[],"claude_code_version":"2.0.0"`
	if strings.TrimSpace(accountJSON) != "" {
		initLine += `,"account":` + accountJSON
	}
	initLine += `}`

	script := "#!/bin/bash\n" +
		"printf '%s\\n' '" + initLine + "'\n" +
		"read -r _ || true\n" +
		"exit 0\n"
	return writeMockShellScript(t, dir, "mock-claude-init.sh", script)
}

// WriteMockClaudeSession writes a shell script that behaves like the Claude
// CLI in a stream-json session: it reads one line from stdin (the user
// message), then emits the provided NDJSON event frames one per line, then
// stays open until stdin is closed so the session readLoop drains cleanly.
//
// Each entry in events should be a complete JSON object (no trailing newline).
// The script single-quotes them via shell-safe escaping.
//
// Returns the absolute path of the generated script.
func WriteMockClaudeSession(t *testing.T, dir string, events []string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	// Consume the initial user message.
	b.WriteString("read -r _ || true\n")
	for _, evt := range events {
		b.WriteString("printf '%s\\n' ")
		b.WriteString(stringsx.ShellQuote(evt))
		b.WriteString("\n")
	}
	// Stay alive until stdin closes so sessions can test reconnect/close.
	b.WriteString("while read -r _; do :; done\n")
	b.WriteString("exit 0\n")

	return writeMockShellScript(t, dir, "mock-claude-session.sh", b.String())
}

// MockClaudeStreamedText returns the NDJSON lines a real Claude CLI
// (running with --include-partial-messages — always our case) emits for
// one assistant text block: the stream_event deltas that carry the
// actual content, plus the coalesced `assistant` envelope that closes
// the block. The parser consumes text only from the stream_event path;
// the assistant envelope's text blocks are intentionally skipped to
// avoid doubling the cumulative summary.
//
// Mock tests should use this helper instead of inlining a single
// `{"type":"assistant"...text}` line — that shape matched the
// pre-partial-messages wire format and no longer produces text
// events end-to-end.
func MockClaudeStreamedText(msgID, text string) []string {
	textJSON, _ := json.Marshal(text)
	return []string{
		`{"type":"stream_event","event":"content_block_start","data":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
		`{"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","delta":{"type":"text_delta","text":` + string(textJSON) + `}}}`,
		`{"type":"stream_event","event":"content_block_stop","data":{"type":"content_block_stop","index":0}}`,
		`{"type":"assistant","message":{"id":"` + msgID + `","role":"assistant","content":[{"type":"text","text":` + string(textJSON) + `}]}}`,
	}
}

// WriteMockClaudeScript writes a Claude-like script that emits a sequence of
// pre-baked NDJSON frames in response to each stdin line. The caller supplies
// a slice-of-slices: responses[i] is the batch of event lines emitted after
// the ith stdin line is read. If the caller sends more lines than len(responses)
// the script stays quiet for the extra lines. The script exits when stdin closes.
//
// This is useful for multi-turn tests where the first Send() arrives (user
// message), the mock emits the first batch, then a second Send() arrives and
// the mock emits the second batch, etc.
//
// A batch line from MockWaitForFile is not printed: the script blocks
// there until the named file exists, so a test can hold a turn open past
// the point it is asserting about and then let it finish.
//
// Interrupt control_requests are handled out-of-band: the script always
// answers them with a synthetic success control_response (echoing the
// request_id) and does NOT advance the index counter. This matches the
// real CLI's wire behaviour and keeps the responses[] slot numbering
// aligned to user-message turns rather than every stdin line.
//
// A can_use_tool request the app has not answered when the interrupt
// arrives is abandoned the way the real CLI abandons it (claude 2.1.261,
// structuredIO.ts): the interrupt ack is followed by a
// control_cancel_request naming that request id, and the script does not
// wait for any answer to it.
func WriteMockClaudeScript(t *testing.T, dir string, responses [][]string) string {
	t.Helper()
	return writeMockClaudeScript(t, dir, responses, false)
}

// WriteMockLoginClaudeScript is WriteMockClaudeScript for a session in a
// dedicated home, which sends initialize first: it answers initialize
// out-of-band with the account mockClaudeAccountShell derives.
func WriteMockLoginClaudeScript(t *testing.T, dir string, responses [][]string) string {
	t.Helper()
	return writeMockClaudeScript(t, dir, responses, true)
}

func writeMockClaudeScript(t *testing.T, dir string, responses [][]string, answerLogin bool) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("idx=0\n")
	b.WriteString("pending=''\n")
	if answerLogin {
		b.WriteString(mockClaudeAccountShell)
	}
	// emit prints one wire line and remembers a can_use_tool request id
	// until the app answers it, so an interrupt can abandon it.
	b.WriteString("emit() {\n")
	b.WriteString("  printf '%s\\n' \"$1\"\n")
	b.WriteString("  case \"$1\" in\n")
	b.WriteString("    *'\"subtype\":\"can_use_tool\"'*)\n")
	b.WriteString("      pending=$(printf '%s' \"$1\" | sed -n 's/.*\"request_id\":\"\\([^\"]*\\)\".*/\\1/p')\n")
	b.WriteString("      ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("}\n")
	b.WriteString("while IFS= read -r line; do\n")
	b.WriteString("  case \"$line\" in\n")
	// Case alternation accepts either field order — json.Marshal on
	// map[string]any sorts keys alphabetically, so "subtype" can land
	// before "type" depending on the surrounding keys.
	b.WriteString("    *'\"type\":\"control_request\"'*'\"subtype\":\"interrupt\"'* | *'\"subtype\":\"interrupt\"'*'\"type\":\"control_request\"'*)\n")
	b.WriteString("      reqid=$(printf '%s' \"$line\" | sed -n 's/.*\"request_id\":\"\\([^\"]*\\)\".*/\\1/p')\n")
	b.WriteString("      printf '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"%s\",\"response\":{}}}\\n' \"$reqid\"\n")
	b.WriteString("      if [ -n \"$pending\" ]; then\n")
	b.WriteString("        printf '{\"type\":\"control_cancel_request\",\"request_id\":\"%s\"}\\n' \"$pending\"\n")
	b.WriteString("        pending=''\n")
	b.WriteString("      fi\n")
	b.WriteString("      continue\n")
	b.WriteString("      ;;\n")
	if answerLogin {
		b.WriteString("    *'\"subtype\":\"initialize\"'*)\n")
		b.WriteString("      reqid=$(printf '%s' \"$line\" | sed -n 's/.*\"request_id\":\"\\([^\"]*\\)\".*/\\1/p')\n")
		b.WriteString("      printf '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"%s\",\"response\":{\"account\":%s}}}\\n' \"$reqid\" \"$(mock_account)\"\n")
		b.WriteString("      continue\n")
		b.WriteString("      ;;\n")
	}
	b.WriteString("    *'\"type\":\"control_response\"'*)\n")
	b.WriteString("      pending=''\n")
	b.WriteString("      ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  case $idx in\n")
	for i, batch := range responses {
		fmt.Fprintf(&b, "    %d)\n", i)
		for _, line := range batch {
			if line == mockReplayUserMessage {
				b.WriteString("      emit \"{\\\"isReplay\\\":true,${line#\\{}\"\n")
				continue
			}
			if gate, ok := strings.CutPrefix(line, mockWaitForFilePrefix); ok {
				b.WriteString("      while [ ! -e ")
				b.WriteString(stringsx.ShellQuote(gate))
				fmt.Fprintf(&b, " ]; do kill -0 %d 2>/dev/null || exit 1; sleep 0.02; done\n", os.Getpid())
				continue
			}
			b.WriteString("      emit ")
			b.WriteString(stringsx.ShellQuote(line))
			b.WriteString("\n")
		}
		b.WriteString("      ;;\n")
	}
	b.WriteString("    *) : ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  idx=$((idx+1))\n")
	b.WriteString("done\n")
	b.WriteString("exit 0\n")

	return writeMockShellScript(t, dir, "mock-claude-script.sh", b.String())
}

// mockClaudeAccountShell defines mock_account, which prints the account a
// Claude CLI reports in its initialize answer for the login it resolved. It
// applies the env the CLI reads before it answers: the process environment,
// the project's .claude/settings.json and the --settings argument, where a
// name anywhere in the text counts as set. It models only what tests use;
// the two token answers are the CLI's own (claude-wire.md §`initialize`
// account):
//
//   - CLAUDE_CODE_USE_BEDROCK: another provider, nothing else reported.
//   - ANTHROPIC_AUTH_TOKEN: a first-party login on that token.
//   - ANTHROPIC_API_KEY: that key, with no login token.
//   - otherwise the subscription login, with the email its config's
//     oauthAccount record names when it has one.
const mockClaudeAccountShell = `settings_text="$*"
if [ -f .claude/settings.json ]; then settings_text="$settings_text $(cat .claude/settings.json)"; fi
mock_uses() {
  [ -n "$(printenv "$1")" ] && return 0
  case "$settings_text" in *"\"$1\""*) return 0 ;; esac
  return 1
}
mock_account() {
  if mock_uses CLAUDE_CODE_USE_BEDROCK; then printf '{"apiProvider":"bedrock"}'; return; fi
  if mock_uses ANTHROPIC_AUTH_TOKEN; then printf '{"tokenSource":"ANTHROPIC_AUTH_TOKEN","apiProvider":"firstParty"}'; return; fi
  if mock_uses ANTHROPIC_API_KEY; then printf '{"tokenSource":"none","apiKeySource":"ANTHROPIC_API_KEY","apiProvider":"firstParty"}'; return; fi
  config="${CLAUDE_CONFIG_DIR:-$HOME}/.claude.json"
  email=$(sed -n 's/.*"emailAddress": *"\([^"]*\)".*/\1/p' "$config" 2>/dev/null | head -n 1)
  key=''
  if [ -n "$email" ]; then key=",\"email\":\"$email\""; fi
  printf '{"apiProvider":"firstParty","subscriptionType":"Claude Max"%s}' "$key"
}
`

const mockWaitForFilePrefix = "\x00wait-for-file:"

const mockReplayUserMessage = "\x00replay-user-message"

// MockReplayUserMessage is a WriteMockClaudeScript batch line that echoes
// the user message the batch answers, as the CLI's --replay-user-messages
// does, so the app confirms the delivery of a message it queued.
func MockReplayUserMessage() string {
	return mockReplayUserMessage
}

// MockWaitForFile is a WriteMockClaudeScript batch line that makes the
// mock block until `path` exists before it prints the lines after it.
// Create the file to release the turn.
func MockWaitForFile(path string) string {
	return mockWaitForFilePrefix + path
}

// WriteMockCodexSession writes a shell script that behaves like `codex
// app-server`: it reads JSON-RPC requests line-by-line and for each
// line matches against the provided key → response map.
//
// The map is keyed by substring probe ("initialize", "thread/start",
// "thread/resume", "turn/start", etc.). The associated value is a single JSON-RPC
// response template with `%d` placeholders where the matching request's
// numeric id should be substituted, or empty for a request the mock reads and
// never answers. The first matching key wins; use an empty key "" for a
// fallback response. Without one, a request no key matches gets the error
// app-server gives a method it does not have (-32601), so its caller fails
// at once rather than waiting out a timeout; a line with no "method", the
// client's answer to a request of the server's, gets nothing.
//
// The script exits when stdin closes.
func WriteMockCodexSession(t *testing.T, dir string, responses map[string]string) string {
	t.Helper()
	// Generate a stable ordering: user-specified "" fallback goes last.
	var keys []string
	var fallback string
	hasFallback := false
	for k, v := range responses {
		if k == "" {
			fallback = v
			hasFallback = true
			continue
		}
		keys = append(keys, k)
	}

	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("while IFS= read -r line; do\n")
	b.WriteString("  id=$(/bin/echo \"$line\" | /usr/bin/grep -o '\"id\":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')\n")
	b.WriteString("  if [ -z \"$id\" ]; then continue; fi\n")
	for _, key := range keys {
		tmpl := responses[key]
		fmt.Fprintf(&b, "  if /bin/echo \"$line\" | /usr/bin/grep -q %s; then\n", stringsx.ShellQuote(key))
		if tmpl != "" {
			fmt.Fprintf(&b, "    printf %s \"$id\"\n", stringsx.ShellQuote(tmpl+"\n"))
		}
		b.WriteString("    continue\n")
		b.WriteString("  fi\n")
	}
	b.WriteString("  if /bin/echo \"$line\" | /usr/bin/grep -q '\"method\":\"thread/backgroundTerminals/clean\"'; then\n")
	b.WriteString("    printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\\n' \"$id\"\n")
	b.WriteString("    continue\n")
	b.WriteString("  fi\n")
	b.WriteString(MockCodexUnsubscribeShell)
	if hasFallback {
		fmt.Fprintf(&b, "  printf %s \"$id\"\n", stringsx.ShellQuote(fallback+"\n"))
	} else {
		b.WriteString("  if /bin/echo \"$line\" | /usr/bin/grep -q '\"method\"'; then\n")
		fmt.Fprintf(&b, "    printf %s \"$id\"\n", stringsx.ShellQuote(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"Method not found"}}`+"\n"))
		b.WriteString("  fi\n")
	}
	b.WriteString("done\n")
	b.WriteString("exit 0\n")

	return writeMockShellScript(t, dir, "mock-codex-session.sh", b.String())
}

// MockCodexUnsubscribeShell is the part of a mock app-server's read loop
// that answers thread/unsubscribe as app-server does: the request's result,
// then the thread/closed notification that closing a session waits ten
// seconds for. It reads $line and $id, the request and its id, and continues
// the loop. Every hand-written mock app-server whose session can still be
// open when its test ends includes it ahead of its own fallback answer.
const MockCodexUnsubscribeShell = `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/unsubscribe"'; then
    tid=$(/bin/echo "$line" | /usr/bin/grep -o '"threadId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    printf '{"jsonrpc":"2.0","id":%s,"result":{"status":"unloaded"}}\n' "$id"
    if [ -n "$tid" ]; then
      printf '{"jsonrpc":"2.0","method":"thread/closed","params":{"threadId":"%s"}}\n' "$tid"
    fi
    continue
  fi
`

// WriteMockGhCLI writes a script that mimics `gh` by matching its arguments
// against the provided responses map. Keys are space-joined argument prefixes
// (e.g. "pr view", "pr diff"). When invoked, the script concatenates its
// positional args, looks up the longest matching prefix, and prints the
// associated value. Unmatched invocations exit 1 with "unsupported" on stderr
// so test failures are loud.
func WriteMockGhCLI(t *testing.T, dir string, responses map[string]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("cmd=\"$*\"\n")
	// Use an if/elif ladder: for each prefix, check "$cmd" starts with it.
	first := true
	for key, body := range responses {
		cond := fmt.Sprintf("[[ \"$cmd\" == %s* ]]", stringsx.ShellQuote(key))
		if first {
			fmt.Fprintf(&b, "if %s; then\n", cond)
			first = false
		} else {
			fmt.Fprintf(&b, "elif %s; then\n", cond)
		}
		// Escape body by rendering via printf %s and passing through single-quoted.
		fmt.Fprintf(&b, "  printf '%%s\\n' %s\n", stringsx.ShellQuote(body))
		b.WriteString("  exit 0\n")
	}
	if !first {
		b.WriteString("fi\n")
	}
	b.WriteString("echo \"mock-gh: unsupported invocation: $cmd\" 1>&2\n")
	b.WriteString("exit 1\n")

	return writeMockShellScript(t, dir, "mock-gh.sh", b.String())
}

func writeMockShellScript(t *testing.T, dir, name, script string) string {
	t.Helper()
	return mockexec.WriteIn(t, dir, name, script)
}

// CommitSpec describes a single commit in InitGitRepoWithCommits.
type CommitSpec struct {
	Msg   string
	Files map[string]string
}

// InitGitRepoWithCommits creates a git repo at a temp path and applies the
// supplied commits in order. Each commit writes its Files map (relative path
// → contents), stages them, and commits with Msg. Returns the repo path.
func InitGitRepoWithCommits(t *testing.T, commits []CommitSpec) string {
	t.Helper()

	repo := t.TempDir()
	if err := RunGitAllowError(repo, "init", "-b", "main"); err != nil {
		RunGit(t, repo, "init")
		RunGit(t, repo, "checkout", "-b", "main")
	}
	RunGit(t, repo, "config", "user.name", "Agent Overflow")
	RunGit(t, repo, "config", "user.email", "agent-overflow@example.com")

	for i, commit := range commits {
		for relPath, contents := range commit.Files {
			full := filepath.Join(repo, relPath)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("InitGitRepoWithCommits[%d]: mkdir %s: %v", i, full, err)
			}
			if err := os.WriteFile(full, []byte(contents), 0o644); err != nil {
				t.Fatalf("InitGitRepoWithCommits[%d]: write %s: %v", i, full, err)
			}
		}
		RunGit(t, repo, "add", "-A")
		msg := commit.Msg
		if msg == "" {
			msg = fmt.Sprintf("commit %d", i)
		}
		RunGit(t, repo, "commit", "-m", msg, "--allow-empty")
	}
	return repo
}
