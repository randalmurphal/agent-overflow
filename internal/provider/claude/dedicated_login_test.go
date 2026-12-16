package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// The predicate takes a first-party login with no other token or API key,
// and the account's email when the CLI reports one.
func TestCheckDedicatedLogin(t *testing.T) {
	t.Parallel()
	own := provider.AccountInfo{APIProvider: "firstParty", SubscriptionType: "Claude Max"}
	with := func(edit func(*provider.AccountInfo)) provider.AccountInfo {
		info := own
		edit(&info)
		return info
	}
	for name, tc := range map[string]struct {
		info  provider.AccountInfo
		email string
		pass  bool
	}{
		"subscription login, no email reported": {own, "a@example.com", true},
		"subscription login of the account":     {with(func(i *provider.AccountInfo) { i.Email = "A@example.com" }), "a@example.com", true},
		"sign-in, no account email yet":         {with(func(i *provider.AccountInfo) { i.Email = "b@example.com" }), "", true},
		"another account's login":               {with(func(i *provider.AccountInfo) { i.Email = "b@example.com" }), "a@example.com", false},
		"another provider":                      {with(func(i *provider.AccountInfo) { i.APIProvider = "bedrock" }), "", false},
		"no provider reported":                  {with(func(i *provider.AccountInfo) { i.APIProvider = "" }), "", false},
		"a token from elsewhere":                {with(func(i *provider.AccountInfo) { i.TokenSource = "ANTHROPIC_AUTH_TOKEN" }), "", false},
		"the no-token marker":                   {with(func(i *provider.AccountInfo) { i.TokenSource = "none" }), "", false},
		"an API key":                            {with(func(i *provider.AccountInfo) { i.APIKeySource = "ANTHROPIC_API_KEY" }), "", false},
		"the no-key marker":                     {with(func(i *provider.AccountInfo) { i.APIKeySource = "none" }), "", true},
		"no subscription reported":              {with(func(i *provider.AccountInfo) { i.SubscriptionType = "" }), "", true},
	} {
		err := CheckDedicatedLogin(tc.info, tc.email)
		if tc.pass {
			if err != nil {
				t.Errorf("%s: refused: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrDedicatedLogin) || err.Error() != dedicatedLoginText[loginRefused] {
			t.Errorf("%s: error = %v, want the refusal", name, err)
		}
	}
}

// The initialize answer's apiKeySource reaches AccountInfo, and an answer
// with no account is told apart from an empty one.
func TestDecodeInitAccount(t *testing.T) {
	t.Parallel()
	info, reported, err := decodeInitAccount([]byte(`{"account":{"apiProvider":"firstParty","apiKeySource":"k"}}`))
	if err != nil || !reported || info.APIKeySource != "k" || info.APIProvider != "firstParty" {
		t.Errorf("decode = %+v, %v, %v; want the account with its API key source", info, reported, err)
	}
	for _, payload := range []string{`{}`, `{"account":null}`, ``} {
		if _, reported, err := decodeInitAccount([]byte(payload)); reported || err != nil {
			t.Errorf("decode %q = reported %v, %v; want no account", payload, reported, err)
		}
	}
	if _, _, err := decodeInitAccount([]byte(`{"account":"text"}`)); err == nil {
		t.Error("an unreadable account decoded")
	}
}

// A dedicated session names its account's email, and only a dedicated
// session does, before anything is spawned.
func TestNewSessionRefusesAMisplacedAccountEmail(t *testing.T) {
	t.Parallel()
	home, mirror, workspace := dedicatedMirror(t)
	for name, cfg := range map[string]Config{
		"a dedicated home without the email": {Home: home, MainHomeMirror: mirror},
		"the canonical home with an email":   {Home: providertest.Home(), DedicatedEmail: "a@example.com"},
	} {
		cfg.Binary = filepath.Join(t.TempDir(), "must-not-spawn")
		cfg.WorkDir = workspace
		cfg.Reaper = procutiltest.Reaper()
		cfg.Cleanup = CleanupDays(0)
		if _, err := startSession(t, t.Context(), cfg, func(provider.ProviderEvent) {}); err == nil || !strings.Contains(err.Error(), "email") {
			t.Errorf("%s: start error = %v, want the email refused before spawn", name, err)
		}
	}
}

// A pooled session sends nothing before the first prompt: its first line is
// the prompt, byte for byte as before the dedicated-login check.
func TestPooledSessionFirstLineIsThePrompt(t *testing.T) {
	t.Parallel()
	capture := filepath.Join(t.TempDir(), "first-line")
	s, err := NewSession(t.Context(), testThread, Config{
		Home:    providertest.Home(),
		Binary:  mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), firstLineScript),
		WorkDir: t.TempDir(),
		Reaper:  procutiltest.Reaper(),
		Cleanup: CleanupDays(0),
		Env:     provider.EnvInput{Custom: map[string]string{"CAPTURE_FILE": capture}},
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { closeSession(t, s) })
	if err := s.Send(t.Context(), "hello", provider.SendOptions{UserMessageUUID: "11111111-1111-4111-8111-111111111111"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	var got []byte
	waitfor.Until(t, "the first line", func() bool {
		got, err = os.ReadFile(capture)
		return err == nil
	})
	const want = `{"message":{"content":[{"text":"hello","type":"text"}],"role":"user"},"type":"user","uuid":"11111111-1111-4111-8111-111111111111"}` + "\n"
	if string(got) != want {
		t.Fatalf("first line = %s\nwant %s", got, want)
	}
}

// firstLineScript records the first line it reads, then waits for its input
// to close.
const firstLineScript = `#!/bin/sh
IFS= read -r line
printf '%s\n' "$line" > "$CAPTURE_FILE.tmp" && mv "$CAPTURE_FILE.tmp" "$CAPTURE_FILE"
cat >/dev/null
`

// startSession starts cfg's session with the constructor its home takes:
// NewDedicatedSession, whose login wait start bounds, or NewSession.
func startSession(t *testing.T, start context.Context, cfg Config, onEvent func(provider.ProviderEvent)) (*Session, error) {
	t.Helper()
	if cfg.Home.Dedicated() {
		return NewDedicatedSession(t.Context(), start, testThread, cfg, onEvent)
	}
	return NewSession(t.Context(), testThread, cfg, onEvent)
}

// Each constructor refuses the other's home before anything is spawned.
func TestEachConstructorTakesOnlyItsHome(t *testing.T) {
	t.Parallel()
	home, mirror, workspace := dedicatedMirror(t)
	dedicated := Config{Home: home, MainHomeMirror: mirror, DedicatedEmail: "a@example.com", WorkDir: workspace,
		Binary: filepath.Join(t.TempDir(), "must-not-spawn"), Reaper: procutiltest.Reaper(), Cleanup: CleanupDays(0)}
	if _, err := NewSession(t.Context(), testThread, dedicated, func(provider.ProviderEvent) {}); err == nil || !strings.Contains(err.Error(), "NewDedicatedSession") {
		t.Errorf("NewSession of a dedicated home = %v, want it refused", err)
	}
	pooled := Config{Home: providertest.Home(), WorkDir: workspace,
		Binary: filepath.Join(t.TempDir(), "must-not-spawn"), Reaper: procutiltest.Reaper(), Cleanup: CleanupDays(0)}
	if _, err := NewDedicatedSession(t.Context(), t.Context(), testThread, pooled, func(provider.ProviderEvent) {}); err == nil || !strings.Contains(err.Error(), "only a session in a dedicated home") {
		t.Errorf("NewDedicatedSession of the canonical home = %v, want it refused", err)
	}
}

// Held events wait for publish and keep their order, including one emitted
// while publish delivers; a second publish delivers nothing again.
func TestAdmissionHoldsEventsUntilPublished(t *testing.T) {
	t.Parallel()
	var got []string
	var gate *admission
	gate = newAdmission(func(evt provider.ProviderEvent) {
		got = append(got, evt.Content)
		if evt.Content == "a" {
			gate.emit(provider.ProviderEvent{Content: "c"})
		}
	})
	gate.emit(provider.ProviderEvent{Content: "a"})
	gate.emit(provider.ProviderEvent{Content: "b"})
	if len(got) != 0 {
		t.Fatalf("delivered before publication: %v", got)
	}
	gate.publish()
	gate.publish()
	gate.emit(provider.ProviderEvent{Content: "d"})
	if want := []string{"a", "b", "c", "d"}; !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
}

// An admission closed before publication delivers nothing it held and
// nothing after, even when published later.
func TestAnAdmissionClosedBeforePublicationDeliversNothing(t *testing.T) {
	t.Parallel()
	var got []string
	gate := newAdmission(func(evt provider.ProviderEvent) { got = append(got, evt.Content) })
	gate.emit(provider.ProviderEvent{Content: "held"})
	gate.close()
	gate.emit(provider.ProviderEvent{Content: "after close"})
	gate.publish()
	gate.emit(provider.ProviderEvent{Content: "after publish"})
	if len(got) != 0 {
		t.Fatalf("delivered %v, want nothing", got)
	}
}

// A close during a publication returns only once the publication has
// delivered everything, and a second publication meanwhile delivers
// nothing and does not wait.
func TestAnAdmissionClosedDuringPublicationWaitsForIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var got []string
		gate := newAdmission(func(evt provider.ProviderEvent) {
			if evt.Content == "a" {
				<-release
			}
			got = append(got, evt.Content)
		})
		gate.emit(provider.ProviderEvent{Content: "a"})
		gate.emit(provider.ProviderEvent{Content: "b"})
		go gate.publish()
		synctest.Wait()
		second := make(chan struct{})
		go func() { gate.publish(); close(second) }()
		closed := make(chan struct{})
		go func() { gate.close(); close(closed) }()
		synctest.Wait()
		select {
		case <-second:
		default:
			t.Fatal("a second publication waited for the first")
		}
		select {
		case <-closed:
			t.Fatal("close returned during the publication")
		default:
		}
		close(release)
		<-closed
		if want := []string{"a", "b"}; !slices.Equal(got, want) {
			t.Fatalf("delivered %v by close, want %v", got, want)
		}
	})
}

// A dedicated sign-in's probe reads every field its check reads, so an
// apiKeySource it cannot read refuses the login as unreadable.
func TestADedicatedProbeRefusesAnUnreadableAPIKeySource(t *testing.T) {
	t.Parallel()
	_, err := ProbeDedicatedLogin(t.Context(), ProbeConfig{
		Reaper:    procutiltest.Reaper(),
		Retention: HomeRetention(providertest.Home(), 0),
		WorkDir:   probeWorkDir,
		Binary:    writeMockClaudeInitScript(t, t.TempDir(), `{"apiProvider":"firstParty","apiKeySource":5}`, "success", ""),
	})
	if !errors.Is(err, ErrDedicatedLogin) || !strings.HasPrefix(err.Error(), dedicatedLoginText[loginUnreadable]) {
		t.Fatalf("ProbeDedicatedLogin = %v, want the login refused as unreadable", err)
	}
}
