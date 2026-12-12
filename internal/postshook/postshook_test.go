package postshook

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeTestGrant(t *testing.T, url string) (path string, grant Grant) {
	t.Helper()
	grant = Grant{URL: url, ID: "grant-1", Secret: "secret-1"}
	path = filepath.Join(GrantsRoot(t.TempDir()), "thread.json")
	if err := WriteGrant(path, grant); err != nil {
		t.Fatal(err)
	}
	return path, grant
}

// The hook sends its input to the grant's endpoint under the grant's id,
// with the secret in its header, and prints what the app answers.
func TestRunPrintsTheAppsAnswer(t *testing.T) {
	t.Parallel()
	var got struct {
		path, secret, contentType, body string
	}
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.path, got.secret, got.contentType, got.body = r.URL.Path, r.Header.Get(SecretHeader), r.Header.Get("Content-Type"), string(body)
		_, _ = w.Write([]byte(`{"decision":"block","reason":"post it"}`))
	}))
	t.Cleanup(app.Close)
	path, grant := writeTestGrant(t, app.URL+"/hooks/")
	var out bytes.Buffer
	if code := Run([]string{path}, strings.NewReader(`{"hook_event_name":"Stop"}`), &out); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out.String() != `{"decision":"block","reason":"post it"}` {
		t.Fatalf("printed %q", out.String())
	}
	if got.path != "/hooks/"+grant.ID || got.secret != grant.Secret || got.contentType != "application/json" || got.body != `{"hook_event_name":"Stop"}` {
		t.Fatalf("the app received %+v", got)
	}
}

// Every failure lets the turn end: the hook prints nothing and exits 0
// when its grant cannot be read, the app refuses it, or the app is not
// there. A refused connection returns at once, well inside the time
// limit.
func TestRunFailsOpen(t *testing.T) {
	t.Parallel()
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"decision":"block","reason":"x"}`, http.StatusForbidden)
	}))
	t.Cleanup(refusing.Close)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := "http://" + listener.Addr().String() + "/hooks/"
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing.json")
	incomplete := filepath.Join(t.TempDir(), "incomplete.json")
	if err := os.WriteFile(incomplete, []byte(`{"url":"http://127.0.0.1:1/hooks/","id":"a/b","secret":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	refused, _ := writeTestGrant(t, refusing.URL+"/hooks/")
	absent, _ := writeTestGrant(t, gone)
	for name, args := range map[string][]string{
		"no grant argument":    nil,
		"missing grant":        {missing},
		"incomplete grant":     {incomplete},
		"the app refuses":      {refused},
		"the app is not there": {absent},
	} {
		var out bytes.Buffer
		start := time.Now()
		if code := Run(args, strings.NewReader(`{}`), &out); code != 0 || out.Len() != 0 {
			t.Errorf("%s: exit %d, printed %q", name, code, out.String())
		}
		if elapsed := time.Since(start); elapsed > requestTimeout/2 {
			t.Errorf("%s: took %v", name, elapsed)
		}
	}
}

// A grant is a 0600 file in a 0700 folder holding only the URL, the id
// and the secret; the boot's emptying removes every grant.
func TestGrantsArePrivate(t *testing.T) {
	t.Parallel()
	path, _ := writeTestGrant(t, "http://127.0.0.1:1/hooks/")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"url":"http://127.0.0.1:1/hooks/","id":"grant-1","secret":"secret-1"}`; string(data) != want {
		t.Fatalf("grant = %s, want %s", data, want)
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != want {
				t.Errorf("%s mode %v, want %v", p, got, want)
			}
		}
	}
	if err := EmptyGrants(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("the grant folder survived emptying: %v", err)
	}
	if err := RemoveGrant(path); err != nil {
		t.Fatalf("removing a removed grant: %v", err)
	}
}

// The command runs the hook from exe on the grant, both quoted, and takes
// only absolute paths.
func TestCommand(t *testing.T) {
	t.Parallel()
	got, err := Command("/opt/a o/ao", "/c/posts-hooks/t.json")
	if err != nil {
		t.Fatal(err)
	}
	if want := "'/opt/a o/ao' __posts-turn-end '/c/posts-hooks/t.json'"; got != want {
		t.Fatalf("command = %s, want %s", got, want)
	}
	for _, pair := range [][2]string{{"ao", "/c/t.json"}, {"/opt/ao", "t.json"}, {"/opt/ao", "/c/\xff.json"}} {
		if _, err := Command(pair[0], pair[1]); err == nil {
			t.Errorf("Command(%q, %q) accepted", pair[0], pair[1])
		}
	}
}
