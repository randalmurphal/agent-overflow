package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
)

// A `turn/steer` frame the app-server read before it went away may have been
// taken: the close that answers it is an ambiguous ACK, never the definite
// "session stopped" a request refused before its write gets.
func TestSteerAnsweredByAPostWriteCloseIsAmbiguous(t *testing.T) {
	t.Parallel()
	capture := filepath.Join(t.TempDir(), "codex-stdin.log")
	script := fmt.Sprintf(`#!/bin/bash
while IFS= read -r line; do
    printf '%%s\n' "$line" >> %q
    id=$(echo "$line" | grep -o '"id":[0-9]*' | head -1 | grep -o '[0-9]*')
    if [ -z "$id" ]; then
        continue
    fi
    if echo "$line" | grep -q '"method":"turn/start"'; then
        echo "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{\"turn\":{\"id\":\"turn-active\"}}}"
    elif echo "$line" | grep -q '"method":"turn/steer"'; then
        exit 0
    else
        echo "{\"jsonrpc\":\"2.0\",\"id\":$id,\"result\":{\"thread\":{\"id\":\"codex-thread-eof\"}}}"
    fi
done
`, capture)
	binary := filepath.Join(t.TempDir(), "codex")
	mockexec.Write(t, binary, script)
	s, err := NewSession(context.Background(), testThread, Config{
		Home:   providertest.Home(),
		Reaper: procutiltest.Reaper(), Binary: binary, Model: "test-model", WorkDir: "/tmp",
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send(context.Background(), "work", provider.SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	steerErr := s.Steer(context.Background(), "narrower", provider.SendOptions{})
	if steerErr == nil {
		t.Fatal("a steer whose connection closed reported success")
	}
	raw, err := os.ReadFile(capture)
	if err != nil || !strings.Contains(string(raw), `"method":"turn/steer"`) {
		t.Fatalf("the steer frame was not written before the close: %v\n%s", err, raw)
	}
	if !IsAmbiguousSteer(steerErr) || !IsRequestConnClosedAfterWrite(steerErr, "turn/steer") {
		t.Fatalf("Steer err = %v, want an ambiguous post-write close", steerErr)
	}
	if !errors.Is(steerErr, errConnClosed) {
		t.Fatalf("Steer err = %v no longer reads as a stopped session", steerErr)
	}
	if IsNoActiveTurnRace(steerErr) || IsTurnNotSteerable(steerErr) {
		t.Fatalf("Steer err = %v read as a definite refusal", steerErr)
	}
}

// A request refused before its write is not ambiguous.
func TestPreWriteConnCloseIsNotAnAmbiguousSteer(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("codex: turn/steer: %w", errConnClosed)
	if IsAmbiguousSteer(err) || IsRequestConnClosedAfterWrite(err, "") {
		t.Fatalf("a pre-write close read as ambiguous: %v", err)
	}
	if IsAmbiguousSteer(&RequestConnClosedError{Method: "turn/start"}) {
		t.Fatal("a turn/start close read as an ambiguous steer")
	}
}
