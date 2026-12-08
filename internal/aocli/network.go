package aocli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/untrustedtext"
)

// hostNetworkStatus mirrors app.HostNetworkStatus, the backend's purpose-built
// console answer. It never carries the launch credential.
type hostNetworkStatus struct {
	Route        string `json:"route"`
	URL          string `json:"url,omitempty"`
	HTTPS        bool   `json:"https"`
	LAN          bool   `json:"lan"`
	LANURL       string `json:"lanUrl,omitempty"`
	LANError     string `json:"lanError,omitempty"`
	Tailnet      bool   `json:"tailnet"`
	TailnetState string `json:"tailnetState,omitempty"`
	TailnetURL   string `json:"tailnetUrl,omitempty"`
	SignInURL    string `json:"signInUrl,omitempty"`
	TailnetError string `json:"tailnetError,omitempty"`
}

// networkSettle bounds how long `network tailnet enable` waits for the node
// to come up or ask for a sign-in, so one invocation can print the link.
const networkSettle = 20 * time.Second

func networkCommand(args []string, root string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_ = writeOutput(stderr, networkUsage)
		return exitError
	}
	var access string
	enable := false
	rest := args[1:]
	switch args[0] {
	case "help", "--help", "-h":
		if err := writeOutput(stdout, networkUsage); err != nil {
			return operationalError(stderr, err)
		}
		return exitOK
	case "status":
	case "lan", "tailnet":
		if len(rest) == 0 || (rest[0] != "enable" && rest[0] != "disable") {
			_ = writeOutput(stderr, fmt.Sprintf("agent-overflow network %s: want enable or disable\n", args[0])+networkUsage)
			return exitError
		}
		access, enable, rest = args[0], rest[0] == "enable", rest[1:]
	default:
		_ = writeOutput(stderr, fmt.Sprintf("agent-overflow network: unknown command %q\n", args[0])+networkUsage)
		return exitError
	}
	flags := flag.NewFlagSet("agent-overflow network", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	machine := flags.Bool("json", false, "emit one JSON status record")
	configRoot := flags.String("config-root", root, "override the app data root")
	wait := flags.Duration("wait", 0, "wait for backend startup (e.g. 30s)")
	if code, done := parseServiceFlags(flags, rest, networkUsage, stdout, stderr); done {
		return code
	}
	if *wait < 0 || *wait > 2*time.Minute {
		return operationalError(stderr, errors.New("wait must be between 0s and 2m"))
	}
	if testing.Testing() && *configRoot == "" {
		return operationalError(stderr, errors.New("tests must supply an isolated config root for local control"))
	}
	resolvedRoot, err := resolveConfigRoot(*configRoot)
	if err != nil {
		return operationalError(stderr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute+*wait)
	defer cancel()
	client, err := connectLocalControl(ctx, resolvedRoot, *wait)
	if err != nil {
		return operationalError(stderr, err)
	}
	defer client.Close()
	status, err := runNetworkConsole(ctx, client, access, enable, 500*time.Millisecond)
	if err != nil {
		return operationalError(stderr, err)
	}
	if *machine {
		if err := json.NewEncoder(stdout).Encode(status); err != nil {
			return operationalError(stderr, err)
		}
		return exitOK
	}
	if err := writeOutput(stdout, describeHostNetwork(status)); err != nil {
		return operationalError(stderr, err)
	}
	return exitOK
}

// runNetworkConsole reads the status, or changes one access toggle and reads
// the result. Enabling the tailnet waits, within networkSettle, until the node
// runs, asks for a sign-in or reports an error: its sign-in link is the next
// thing the operator needs.
func runNetworkConsole(ctx context.Context, client pairingCaller, access string, enable bool, poll time.Duration) (hostNetworkStatus, error) {
	var status hostNetworkStatus
	call := func(method string, params ...any) error {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return olderBackend(client.Call(callCtx, method, &status, params...))
	}
	if access == "" {
		return status, call("GetHostNetworkStatus")
	}
	if err := call("SetHostNetworkAccess", access, enable); err != nil {
		return status, err
	}
	if access != "tailnet" || !enable {
		return status, nil
	}
	deadline := time.NewTimer(networkSettle)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for status.TailnetURL == "" && status.SignInURL == "" && status.TailnetError == "" {
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-deadline.C:
			return status, nil
		case <-ticker.C:
		}
		if err := call("GetHostNetworkStatus"); err != nil {
			return status, err
		}
	}
	return status, nil
}

// describeHostNetwork renders the status for a person. Every value came from
// the backend and is quoted as data.
func describeHostNetwork(status hostNetworkStatus) string {
	var b strings.Builder
	switch {
	case !status.LAN:
		b.WriteString("LAN:      off\n")
	case status.LANError != "":
		fmt.Fprintf(&b, "LAN:      on, %s\n", untrustedtext.Field(status.LANError))
	default:
		fmt.Fprintf(&b, "LAN:      on %s\n", untrustedtext.Field(status.LANURL))
	}
	switch {
	case !status.Tailnet:
		b.WriteString("Tailnet:  off\n")
	case status.TailnetURL != "":
		fmt.Fprintf(&b, "Tailnet:  on %s\n", untrustedtext.Field(status.TailnetURL))
	case status.SignInURL != "":
		fmt.Fprintf(&b, "Tailnet:  waiting for sign-in. Open this link to add the computer to your tailnet:\n          %s\n", untrustedtext.Field(status.SignInURL))
	case status.TailnetError != "":
		fmt.Fprintf(&b, "Tailnet:  on, %s\n", untrustedtext.Field(status.TailnetError))
	default:
		fmt.Fprintf(&b, "Tailnet:  starting (%s)\n", untrustedtext.Field(status.TailnetState))
	}
	if status.URL == "" {
		b.WriteString("Address:  this computer only. Run agent-overflow network tailnet enable or agent-overflow network lan enable.\n")
	} else {
		fmt.Fprintf(&b, "Address:  %s\n", untrustedtext.Field(status.URL))
	}
	fmt.Fprintf(&b, "HTTPS:    %s\n", yesNo(status.HTTPS))
	return b.String()
}
