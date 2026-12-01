package agy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/testutil/mockexec"
)

func TestParseCredentialAndPolicyHelpers(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"id_token_email":"dev@example.com","token":{"access_token":"ya29.abc","refresh_token":"1//ref-xyz","expiry":"2026-12-01T10:00:00Z"}}`)
	cred, err := ParseCredential(raw)
	if err != nil {
		t.Fatalf("ParseCredential: %v", err)
	}
	if cred.Email != "dev@example.com" || cred.AccessToken != "ya29.abc" || cred.RefreshToken != "1//ref-xyz" || !cred.HasExpiry {
		t.Fatalf("unexpected cred: %+v", cred)
	}
	expMs, ok := CredentialExpiresAt(raw)
	if !ok || expMs != time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("CredentialExpiresAt = (%d, %v)", expMs, ok)
	}
	fp, ok := CredentialRefreshTokenFingerprint(raw)
	if !ok || len(fp) != 64 {
		t.Fatalf("CredentialRefreshTokenFingerprint = (%q, %v)", fp, ok)
	}
	if _, err := ParseCredential([]byte(`{}`)); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("empty token err = %v, want ErrNoCredentials", err)
	}
}

func TestAgyLoginFlowAndValidation(t *testing.T) {
	t.Parallel()
	geminiDir := t.TempDir()
	script := `#!/bin/bash
printf 'Open this URL to sign in:\n'
printf 'https://accounts.google.com/o/oauth2/auth?client_id=test&redirect_uri=https%%3A%%2F%%2Fantigravity.google%%2Foauth-callback&response_type=code&state=state-xyz-123\n'
IFS= read -r code
if [ "$code" != "4/0A-valid-code" ]; then
  printf 'invalid code\n' >&2
  exit 1
fi
mkdir -p "` + filepath.Join(geminiDir, "antigravity-cli") + `"
printf '{"token":{"access_token":"ya29.fresh","refresh_token":"1//fresh-ref"}}\n' > "` + filepath.Join(geminiDir, "antigravity-cli", "antigravity-oauth-token") + `"
`
	bin := filepath.Join(t.TempDir(), "fake-agy-login.sh")
	mockexec.Write(t, bin, script)

	home, err := IsolatedHome(filepath.Join(geminiDir, "antigravity-cli"))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := StartLogin(context.Background(), LoginConfig{
		Binary:  bin,
		WorkDir: t.TempDir(),
		Home:    home,
		Reaper:  procutiltest.Reaper(),
	})
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if !strings.Contains(sess.AuthorizeURL(), "state=state-xyz-123") {
		t.Fatalf("unexpected AuthorizeURL: %q", sess.AuthorizeURL())
	}
	if _, err := sess.ValidatePaste("https://evil.example.com/?code=123&state=state-xyz-123"); !errors.Is(err, ErrInvalidLoginCode) {
		t.Fatalf("expected ErrInvalidLoginCode for wrong redirect host, got %v", err)
	}
	if err := sess.SubmitCode(context.Background(), "4/0A-valid-code"); err != nil {
		t.Fatalf("SubmitCode: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(geminiDir, "antigravity-cli", "antigravity-oauth-token"))
	if err != nil {
		t.Fatalf("read written credential: %v", err)
	}
	cred, err := ParseCredential(raw)
	if err != nil || cred.AccessToken != "ya29.fresh" {
		t.Fatalf("unexpected stored credential: %+v err=%v", cred, err)
	}
}

func TestAgyLoginSanitizesSubprocessErrors(t *testing.T) {
	t.Parallel()
	geminiDir := t.TempDir()
	home, err := IsolatedHome(filepath.Join(geminiDir, "antigravity-cli"))
	if err != nil {
		t.Fatal(err)
	}
	longDump := strings.Repeat("x", 300)

	// StartLogin exiting early with multiline/oversized stderr must collapse newlines and cap at 256B.
	earlyBin := filepath.Join(t.TempDir(), "fake-agy-early-fail.sh")
	mockexec.Write(t, earlyBin, "#!/bin/bash\nprintf 'line1\\nline2 "+longDump+"\\n' >&2\nexit 1\n")
	_, err = StartLogin(context.Background(), LoginConfig{
		Binary:  earlyBin,
		WorkDir: t.TempDir(),
		Home:    home,
		Reaper:  procutiltest.Reaper(),
	})
	if err == nil {
		t.Fatal("StartLogin succeeded on failing binary, want error")
	}
	if strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "…(truncated)") {
		t.Fatalf("StartLogin error = %q, want single-line truncated error from SanitizeChildStderr", err)
	}

	// SubmitCode failing with multiline/oversized stderr must also sanitize before returning.
	submitBin := filepath.Join(t.TempDir(), "fake-agy-submit-fail.sh")
	mockexec.Write(t, submitBin, `#!/bin/bash
printf 'https://accounts.google.com/o/oauth2/auth?client_id=test&redirect_uri=https%%3A%%2F%%2Fantigravity.google%%2Foauth-callback&response_type=code&state=state-xyz\n'
IFS= read -r _
printf 'rejected\n`+longDump+`\n' >&2
exit 1
`)
	sess, err := StartLogin(context.Background(), LoginConfig{
		Binary:  submitBin,
		WorkDir: t.TempDir(),
		Home:    home,
		Reaper:  procutiltest.Reaper(),
	})
	if err != nil {
		t.Fatalf("StartLogin(submit): %v", err)
	}
	defer func() { _ = sess.Close() }()
	err = sess.SubmitCode(context.Background(), "4/0A-bad")
	if err == nil {
		t.Fatal("SubmitCode succeeded on failing binary, want error")
	}
	if strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "…(truncated)") {
		t.Fatalf("SubmitCode error = %q, want single-line truncated error from SanitizeChildStderr", err)
	}
}
