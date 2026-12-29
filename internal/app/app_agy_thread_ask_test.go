package app

import (
	"database/sql"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
)

// TestReadOnlySessionsAdmitEveryThreadToolOnEveryProvider: a read-only
// session admits exactly threadtools.ToolNames on every provider. Claude
// admits the server through its allowlist, Codex through the server entry,
// and agy per tool through its permission classifier.
func TestReadOnlySessionsAdmitEveryThreadToolOnEveryProvider(t *testing.T) {
	t.Parallel()
	codex, _ := threadMCPServerConfig(string(provider.Codex), map[string]any{}).(map[string]any)
	if codex["default_tools_approval_mode"] != "approve" {
		t.Errorf("Codex thread tools entry = %v, want every tool approved", codex)
	}
	flavor := agy.NewFlavor("")
	server := agy.NewMCPServerName(threadMCPName, threadtools.ToolList{Assistants: true}.Variant(), true)
	flavor.ReadOnlyGate, flavor.MCPServers = true, []agy.MCPServerName{server}
	flavor.BuildSessionMeta(acp.SessionConfig{MCPServers: []acp.MCPServerConfig{{Name: server.String()}}})
	for _, name := range threadtools.ToolNames {
		if ok, err := path.Match(ThreadToolsAllowedTool, "mcp__"+threadMCPName+"__"+name); err != nil || !ok {
			t.Errorf("Claude allowlist %q does not admit %s", ThreadToolsAllowedTool, name)
		}
		cls := flavor.ClassifyPermission("t", "turn", "req", acp.RequestPermissionParams{
			ToolCall: acp.ToolCallUpdate{ToolCallID: "c", Name: "mcp_" + server.String() + "_" + name},
			Options:  []acp.PermissionOption{{OptionID: "once", Kind: "allow_once"}, {OptionID: "deny", Kind: "reject_once"}},
		}, acp.PolicyDenyMutating)
		if cls.Action != acp.PermissionAutoAllow {
			t.Errorf("agy read-only session: %s got %v, want AutoAllow", name, cls.Action)
		}
	}
}

// TestAgyThreadAskIsAnsweredThroughThreadReply: an agy thread answers a
// thread_ask from its read-only fork. The mock agy asks permission for
// thread_reply as agy does, reads root_conversation_id from the forked DB's
// trajectory_metadata_blob (matching real agy 1.6.2), and calls thread_reply on
// the fork's ao-thread-tools endpoint only if AO allows it.
func TestAgyThreadAskIsAnsweredThroughThreadReply(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	attachFileAccountStoresForTest(t, f.app)
	t.Cleanup(func() { _ = f.app.threadMCPServer().Close() })
	wireLog := filepath.Join(t.TempDir(), "wire.log")
	if _, err := f.app.settings.Update(map[string]any{"agyBinaryPath": writeAskReplyAgyBinary(t, wireLog, f.app.agyAppDataDir())}); err != nil {
		t.Fatal(err)
	}
	source := agyThreadWithConversation(t, f.app)

	ack, err := f.adapter().Ask(t.Context(), f.callerIdentity(), threadtools.AskCall{
		ThreadID: source.ID, Question: "what is the retry budget?", WaitSeconds: 20,
	})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	wire, _ := os.ReadFile(wireLog)
	if !strings.Contains(string(wire), `"outcome":"selected","optionId":"once"`) {
		t.Errorf("AO did not allow thread_reply once; wire:\n%s", wire)
	}
	if ack.Outcome != threadtools.OutcomeSettled || ack.AnswerKind != "reply" || ack.Answer != "three attempts" {
		t.Fatalf("ack = %+v, want the thread_reply answer", ack)
	}
}

// TestAgyResumeRefusesLaunchWhenRootRepairFails verifies that a failed
// pre-resume root_conversation_id repair stops session launch before ACP sees
// session/resume, while genuinely absent legacy metadata still resumes cleanly.
func TestAgyResumeRefusesLaunchWhenRootRepairFails(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	attachFileAccountStoresForTest(t, f.app)
	wireLog := filepath.Join(t.TempDir(), "wire.log")
	if _, err := f.app.settings.Update(map[string]any{"agyBinaryPath": writeAskReplyAgyBinary(t, wireLog, f.app.agyAppDataDir())}); err != nil {
		t.Fatal(err)
	}
	source := agyThreadWithConversation(t, f.app)

	// Corrupt trajectory_metadata_blob so RepairClonedRootConversationID fails.
	dbPath := filepath.Join(f.app.agyAppDataDir(), "conversations", source.SessionRef+".db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE trajectory_metadata_blob SET data = ? WHERE id = 'main'`, []byte{0x32, 0x7f, 'a', 'b'}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	err = f.app.startSessionTakingLock(t.Context(), source.ID)
	if err == nil || !strings.Contains(err.Error(), "corrupt protobuf") {
		t.Fatalf("startSessionTakingLock(corrupt metadata) = %v, want corrupt protobuf error", err)
	}
	wire, _ := os.ReadFile(wireLog)
	if strings.Contains(string(wire), `"method":"session/resume"`) {
		t.Fatalf("ACP received session/resume despite failed repair; wire:\n%s", wire)
	}

	// Dropping trajectory_metadata_blob models a legacy pre-1.6 conversation DB;
	// absent metadata remains a successful no-op and resumes normally.
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE trajectory_metadata_blob`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.app.startSessionTakingLock(t.Context(), source.ID); err != nil {
		t.Fatalf("startSessionTakingLock(legacy without metadata table) = %v, want nil", err)
	}
	wire, _ = os.ReadFile(wireLog)
	if !strings.Contains(string(wire), `"method":"session/resume"`) {
		t.Fatalf("ACP did not receive session/resume for legacy DB; wire:\n%s", wire)
	}
}

// agyThreadWithConversation is an agy thread with a native conversation an
// ask can fork.
func agyThreadWithConversation(t *testing.T, app *App) store.Thread {
	t.Helper()
	thread, err := createTestThread(t, app, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	ref := "11111111-2222-3333-4444-555555555555"
	thread.SessionRef = ref
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(app.agyAppDataDir(), "conversations", ref+".db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	metaBlob := append([]byte{(6 << 3) | 2, byte(len(ref))}, []byte(ref)...)
	_, err = db.Exec(`
		CREATE TABLE trajectory_meta (trajectory_id TEXT, cascade_id TEXT);
		INSERT INTO trajectory_meta VALUES ('traj', '`+ref+`');
		CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY DEFAULT "main", data BLOB);
		INSERT INTO trajectory_metadata_blob (id, data) VALUES ('main', ?);
		CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, error_details BLOB, step_payload BLOB);
		INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, X'01'), (1, 15, X'02');
	`, metaBlob)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	insertUserItemWithMeta(t, app.store, thread.ID, thread.ID+":u0", 0, "what is the retry policy", `{}`)
	insertAssistantTextItem(t, app.store, thread.ID, thread.ID+":a0", 0, "three attempts")
	updated, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

// writeAskReplyAgyBinary is an agy whose turn asks permission for
// mcp_ao-thread-tools-ro_thread_reply, in the single-underscore form agy uses,
// and calls the tool over the session's ao-thread-tools-ro server with the
// token the prompt names when the answer is allow_once. It reads field 6
// (root_conversation_id) from trajectory_metadata_blob on disk just as real agy
// does so a stale root_conversation_id in a cloned DB fails MCP caller routing.
func writeAskReplyAgyBinary(t *testing.T, logPath, appDataDir string) string {
	t.Helper()
	options := `{"configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"gemini-3.1-pro-high","options":[{"value":"gemini-3.1-pro-high","name":"Gemini 3.1 Pro (High)"}]}],"modes":{"currentModeId":"auto","availableModes":[{"id":"ask","name":"Ask"},{"id":"auto","name":"Auto"}]}}`
	script := `#!/bin/bash
LOG_FILE='` + logPath + `'
APP_DATA_DIR='` + appDataDir + `'
url=""
reply() { printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$1" "$2"; }
read_root_id() {
  /usr/bin/env python3 -c '
import sqlite3, sys
con = sqlite3.connect(sys.argv[1])
row = con.execute("SELECT data FROM trajectory_metadata_blob WHERE id = \"main\"").fetchone()
con.close()
if not row or not row[0]:
    sys.exit(0)
buf = bytes(row[0])
i = 0
root = ""
while i < len(buf):
    tag = 0; shift = 0
    while True:
        b = buf[i]; i += 1
        tag |= (b & 0x7f) << shift
        if not (b & 0x80): break
        shift += 7
    fnum, wtype = tag >> 3, tag & 7
    if wtype == 0:
        while buf[i] & 0x80: i += 1
        i += 1
    elif wtype == 1:
        i += 8
    elif wtype == 2:
        ln = 0; shift = 0
        while True:
            b = buf[i]; i += 1
            ln |= (b & 0x7f) << shift
            if not (b & 0x80): break
            shift += 7
        val = buf[i:i+ln]; i += ln
        if fnum == 6:
            root = val.decode("utf-8")
    elif wtype == 5:
        i += 4
print(root, end="")
' "$1"
}
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$LOG_FILE"
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  found=$(/bin/echo "$line" | /usr/bin/grep -o '"name":"ao-thread-tools-ro","url":"[^"]*","headers":\[{"name":"Authorization","value":"[^"]*"' | /usr/bin/head -1)
  if [ -n "$found" ]; then
    url=$(/bin/echo "$found" | /usr/bin/cut -d'"' -f8)
    auth=$(/bin/echo "$found" | /usr/bin/cut -d'"' -f18)
  fi
  if [ -z "$id" ]; then continue; fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    reply "$id" '{"protocolVersion":1,"agentInfo":{"name":"antigravity-mock","version":"1.5.28"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{},"resume":{},"close":{}}}}'
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then
    reply "$id" '{"sessionId":"agy-ask-new",` + options[1:] + `'
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/resume"'; then
    reply "$id" '` + options + `'
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"'; then
    sid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    tok=$(/bin/echo "$line" | /usr/bin/grep -o 'thread_reply with token [0-9a-f-]*' | /usr/bin/head -1 | /usr/bin/awk '{print $4}')
    if ! root_sid=$(read_root_id "$APP_DATA_DIR/conversations/$sid.db") || [ -z "$root_sid" ]; then
      printf 'read_root_id failed for %s\n' "$sid" >> "$LOG_FILE"
      root_sid="missing-root-id"
    fi
    printf '{"jsonrpc":"2.0","id":9000,"method":"session/request_permission","params":{"sessionId":"%s","toolCall":{"toolCallId":"call-reply","name":"mcp_ao-thread-tools-ro_thread_reply","title":"thread_reply","kind":"other","status":"pending"},"options":[{"optionId":"always","name":"Always allow","kind":"allow_always"},{"optionId":"once","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]}}\n' "$sid"
    answer=""
    while IFS= read -r resp; do
      printf '%s\n' "$resp" >> "$LOG_FILE"
      if /bin/echo "$resp" | /usr/bin/grep -q '"id":9000'; then answer="$resp"; break; fi
      rid=$(/bin/echo "$resp" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
      if [ -n "$rid" ]; then reply "$rid" '{}'; fi
    done
    text="the call was denied"
    if /bin/echo "$answer" | /usr/bin/grep -q '"optionId":"once"' && [ -n "$url" ] && [ -n "$tok" ]; then
      # A streamable HTTP MCP client: the call's result is the stream's
      # message event, and the client goes on without waiting for the
      # stream to close.
      exec 3< <(/usr/bin/curl -sN -X POST -H 'Content-Type: application/json' -H "Authorization: $auth" -H 'Accept: application/json, text/event-stream' \
        --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"antigravity.google/conversation_id":"'"$sid"'","antigravity.google/root_conversation_id":"'"$root_sid"'"},"name":"thread_reply","arguments":{"token":"'"$tok"'","text":"three attempts"}}}' "$url")
      while IFS= read -r -u 3 event; do
        printf 'mcp: %s\n' "$event" >> "$LOG_FILE"
        case "$event" in data:*) break ;; esac
      done
      exec 3<&-
      text="replied"
    fi
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" "$text"
    reply "$id" '{"stopReason":"end_turn"}'
  else
    reply "$id" '{}'
  fi
done
`
	binary := filepath.Join(t.TempDir(), "agy-ask-reply.sh")
	mockexec.Write(t, binary, script)
	return binary
}
