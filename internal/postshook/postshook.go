// Package postshook is the turn-end check of a posts session: the hook a
// provider runs when the model ends a turn (Claude's and Codex's Stop,
// agy's Stop), and the grant file that tells the hook where the app is.
//
// The hook is this executable run again with Subcommand and the path of a
// grant file. It sends the provider's hook input to the app's loopback
// endpoint with the grant's secret and prints what the app answers, which
// is the provider's own block output or nothing. It fails open: any
// failure prints nothing and exits 0, which every provider reads as
// letting the turn end. The app sees a check that did not reach it as a
// turn end with no call.
//
// The secret travels in the grant file, never on a command line, which
// other users of the machine can read, or in an environment.
package postshook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/stringsx"
)

// Subcommand is the argv[1] that routes this executable to Run.
const Subcommand = "__posts-turn-end"

// SecretHeader carries a grant's secret on the hook's request.
const SecretHeader = "X-AO-Turn-End-Secret"

// grantsFolder holds the grant files under the app's config directory.
const grantsFolder = "posts-hooks"

// maxHookInput bounds the hook input read from stdin and sent to the app.
// Every provider's Stop input carries the model's last message, so the
// bound is generous; draining stdin keeps the provider's write from
// failing on a closed pipe.
const maxHookInput = 8 << 20

// maxAnswer bounds the app's answer the hook prints.
const maxAnswer = 64 << 10

// maxGrant bounds the grant file the hook reads.
const maxGrant = 4 << 10

// Grant is a grant file's content: where the hook sends the input, and the
// registration and secret the app checks it by.
type Grant struct {
	URL    string `json:"url"`
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

// GrantsRoot is the folder under configDir that holds the grant files.
func GrantsRoot(configDir string) string {
	return filepath.Join(configDir, grantsFolder)
}

// WriteGrant writes grant to path atomically, a 0600 file in a 0700
// folder. The hook reads it at every turn end of the sessions it serves.
func WriteGrant(path string, grant Grant) error {
	data, err := json.Marshal(grant)
	if err != nil {
		return fmt.Errorf("encode the turn-end grant: %w", err)
	}
	if err := appdirs.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("create the turn-end grant folder: %w", err)
	}
	if err := atomicfile.Write(path, data); err != nil {
		return fmt.Errorf("write the turn-end grant: %w", err)
	}
	return nil
}

// RemoveGrant deletes a grant file; one that is not there is gone.
func RemoveGrant(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete the turn-end grant: %w", err)
	}
	return nil
}

// EmptyGrants deletes every grant file under root. No registration
// outlives the app, so the boot empties the folder once.
func EmptyGrants(root string) error {
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("empty the turn-end grant folder: %w", err)
	}
	return nil
}

// Command is the shell command line that runs the hook from exe with the
// grant file grantPath. Every provider runs it through a shell, so both
// words are quoted. Both paths must be absolute, since the hook runs in
// the session's workspace, and valid UTF-8, since every provider reads the
// command from JSON.
func Command(exe, grantPath string) (string, error) {
	for _, path := range []string{exe, grantPath} {
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("%q is not an absolute path", path)
		}
		if !utf8.ValidString(path) {
			return "", fmt.Errorf("%q is not valid UTF-8, which the provider's hook settings cannot carry", path)
		}
	}
	return stringsx.ShellQuote(exe) + " " + Subcommand + " " + stringsx.ShellQuote(grantPath), nil
}

// TimeoutSeconds is the time limit every provider is given for one run of
// the hook. The app answers once it has handled the thread's provider
// events that came before the check, so a backlog of them is normal slow
// operation the limit must not cut off: the event queue is sized for
// bursts that take several seconds to handle, and 60 s covers that range
// many times over. One slow event is waited for too: the app's wait ends
// with the hook's request (RequestTimeout), not at the stall bound a session
// stop's drain has. Claude, Codex and agy each
// already run the app's memory hook with a 60 s limit, and all let the
// turn end when a Stop hook runs past its limit.
const TimeoutSeconds = 60

// hookRunMargin is the part of the provider's limit the hook keeps for its
// work around the request: its process start, reading the provider's
// input and the grant, and printing the answer.
const hookRunMargin = time.Second

// RequestTimeout bounds the hook's one request by the provider's limit
// less hookRunMargin, so the hook ends itself rather than leave the
// provider to kill it. The app gives its answer the same bound. A refused
// connection returns at once.
const RequestTimeout = TimeoutSeconds*time.Second - hookRunMargin

// Run is the hook: args is the grant file's path. It always exits 0.
func Run(args []string, stdin io.Reader, stdout io.Writer) int {
	input, readErr := io.ReadAll(io.LimitReader(stdin, maxHookInput))
	if len(args) != 1 || readErr != nil {
		return 0
	}
	grant, err := readGrant(args[0])
	if err != nil {
		return 0
	}
	answer, err := ask(grant, input, &http.Client{Timeout: RequestTimeout})
	if err != nil {
		return 0
	}
	// Nothing to undo when stdout fails: the provider reads it as no
	// output, which lets the turn end.
	_, _ = stdout.Write(answer)
	return 0
}

func readGrant(path string) (Grant, error) {
	file, err := os.Open(path)
	if err != nil {
		return Grant{}, err
	}
	defer func() { _ = file.Close() }()
	var grant Grant
	if err := json.NewDecoder(io.LimitReader(file, maxGrant)).Decode(&grant); err != nil {
		return Grant{}, err
	}
	return grant, nil
}

// ask sends input to the grant's endpoint and returns the app's answer.
func ask(grant Grant, input []byte, client *http.Client) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(grant.URL, "/")+"/"+grant.ID, bytes.NewReader(input))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SecretHeader, grant.Secret)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
}
