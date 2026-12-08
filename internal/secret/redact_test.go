package secret

import (
	"errors"
	"strings"
	"testing"
)

// A token is redacted from an error's message raw and as a URL query
// carries it.
func TestRedactErrorRemovesTheTokenInEveryForm(t *testing.T) {
	token := "secret+/token"
	got := RedactError(errors.New("GET ws://127.0.0.1/ws?token=secret%2B%2Ftoken: refused, secret+/token"), token)
	if strings.Contains(got, token) || strings.Contains(got, "secret%2B%2Ftoken") {
		t.Fatalf("redacted error leaked the token: %q", got)
	}
	if want := "GET ws://127.0.0.1/ws?token=" + Redacted + ": refused, " + Redacted; got != want {
		t.Fatalf("RedactError = %q, want %q", got, want)
	}
	if got := RedactError(nil, token); got != "unknown error" {
		t.Fatalf("RedactError(nil) = %q", got)
	}
	if got := RedactError(errors.New("refused"), ""); got != "refused" {
		t.Fatalf("RedactError with no token = %q", got)
	}
}

// Remote text keeps its words: hosts and prose stay, and every URL's
// userinfo, path, query and fragment, credential assignments, authorization
// headers and long opaque tokens go.
func TestScrubTextKeepsWordsAndDropsSecrets(t *testing.T) {
	link := "http://192.0.2.4:8123/#pair=eyJ2IjoxLCJiYWNrZW5kSWQiOiJyZW1vdGUiLCJ0b2tlbiI6Im9uZS10aW1lIn0"
	got := ScrubText("open " + link + " Bearer abc.def token=xyz https://user:hunter2@login.tailscale.com/a/abcdef " +
		"ssh://ignored wss://op:pw@relay.example/ws?ticket=t1 " + strings.Repeat("Q", 40) + " ok: Permission denied (publickey)")
	for _, secret := range []string{"#pair", "eyJ2", "abc.def", "xyz", "/a/abcdef", "hunter2", "user:", "op:pw", "t1", strings.Repeat("Q", 40)} {
		if strings.Contains(got, secret) {
			t.Fatalf("kept %q: %s", secret, got)
		}
	}
	for _, word := range []string{"http://192.0.2.4:8123/", "login.tailscale.com", "relay.example", "Permission denied (publickey)"} {
		if !strings.Contains(got, word) {
			t.Fatalf("lost %q: %s", word, got)
		}
	}
}
