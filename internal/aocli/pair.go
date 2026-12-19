package aocli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/localcontrol"
	"agent-overflow/internal/rpcclient"
)

// pairingAlreadyAllowed reports ConfirmDevicePairing's answer for an
// invitation an earlier approval already allowed, whose device can use its
// access (app's pairing_already_allowed).
func pairingAlreadyAllowed(err error) bool {
	var refused *rpcclient.Error
	return errors.As(err, &refused) && refused.Code == "pairing_already_allowed"
}

// errOlderBackend answers a method the running backend does not have: this
// binary is newer than the app or service it reached.
var errOlderBackend = errors.New("the running Agent Overflow is older than this command. For a service, run agent-overflow service update with the new binary. On a desktop, update and reopen the app. Then try again")

// olderBackend maps the running backend's refusal of a method it lacks to
// errOlderBackend, and leaves every other error as it was.
func olderBackend(err error) error {
	var refused *rpcclient.Error
	if errors.As(err, &refused) && refused.Code == "method_not_found" {
		return errOlderBackend
	}
	return err
}

type pairingCaller interface {
	Call(context.Context, string, any, ...any) error
}
type consoleInvite struct {
	LinkID      string `json:"linkId"`
	URL         string `json:"url"`
	ExpiresAtMs int64  `json:"expiresAtMs"`
}
type consolePairingStatus struct {
	State              string `json:"state"`
	VerificationNumber string `json:"verificationNumber"`
	DeviceLabel        string `json:"deviceLabel"`
}

func pairCommand(args []string, root string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-overflow pair", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	lan := flags.Bool("lan", false, "enable LAN access")
	machine := flags.Bool("json", false, "emit setup records")
	configRoot := flags.String("config-root", root, "override the app data root")
	class := flags.String("class", "browser", "device class")
	wait := flags.Duration("wait", 0, "wait for backend startup (e.g. 30s)")
	pairNetwork := flags.String("network", "", "the network the invitation names: lan or tailnet")
	if code, done := parseServiceFlags(flags, args, pairUsage, stdout, stderr); done {
		return code
	}
	if *pairNetwork != "" && *pairNetwork != "lan" && *pairNetwork != "tailnet" {
		return operationalError(stderr, errors.New("network must be lan or tailnet"))
	}
	if *class != "browser" && *class != "android" && *class != "desktop" {
		return operationalError(stderr, errors.New("class must be browser, android or desktop"))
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	client, err := connectLocalControl(ctx, resolvedRoot, *wait)
	if err != nil {
		return operationalError(stderr, err)
	}
	defer client.Close()
	if err := runPairingConsole(ctx, client, *class, *lan, *pairNetwork, *machine, stdin, stdout, 500*time.Millisecond); err != nil {
		return operationalError(stderr, err)
	}
	return exitOK
}

// Retry discovery only. Once connected, a failed pairing mutation is never
// retried implicitly, so one invocation cannot create multiple invitations.
func connectLocalControl(ctx context.Context, root string, wait time.Duration) (*localcontrol.Client, error) {
	deadline := time.Now().Add(wait)
	for {
		endpoint, err := localcontrol.Read(root)
		if err == nil {
			dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			client, dialErr := localcontrol.Dial(dialCtx, endpoint)
			cancel()
			if dialErr == nil {
				return client, nil
			}
			err = dialErr
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, err
		}
		timer := time.NewTimer(min(remaining, 200*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// runPairingConsole mints one own-device invitation and settles it. network
// names the network the invitation's address is on ("lan" or "tailnet"), so
// a running tailnet cannot take the place of a local network the person
// chose; empty lets the backend choose.
func runPairingConsole(ctx context.Context, client pairingCaller, class string, lan bool, network string, machine bool, stdin io.Reader, stdout io.Writer, poll time.Duration) error {
	call := func(method string, result any, params ...any) error {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return olderBackend(client.Call(callCtx, method, result, params...))
	}
	if lan {
		// The backend patches only the LAN toggle under its own apply lock,
		// so a settings save made meanwhile is not overwritten.
		if err := call("SetHostNetworkAccess", nil, "lan", true); err != nil {
			return err
		}
	}
	var invite consoleInvite
	if network == "" {
		if err := call("MintOwnDevicePairing", &invite, class); err != nil {
			return err
		}
	} else if err := call("MintOwnDevicePairingOnNetwork", &invite, class, network); err != nil {
		return err
	}
	confirmed := false
	defer func() {
		if confirmed {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.Call(cleanup, "CancelDevicePairing", nil, invite.LinkID)
	}()
	output := func(kind, message string, value any) error {
		if machine {
			return json.NewEncoder(stdout).Encode(struct {
				Type string `json:"type"`
				Data any    `json:"data,omitempty"`
			}{kind, value})
		}
		_, err := fmt.Fprintln(stdout, message)
		return err
	}
	if err := output("invitation", "Open this link on the device you want to connect:\n"+invite.URL, invite); err != nil {
		return err
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		var status consolePairingStatus
		if err := call("DevicePairingStatus", &status, invite.LinkID); err != nil {
			return err
		}
		switch status.State {
		case "confirmed":
			confirmed = true
			return output("paired", "Device connected. The backend keeps running when this console closes.", nil)
		case "redeemed":
			if len(status.VerificationNumber) != 6 {
				return errors.New("the backend returned an invalid verification number")
			}
			if err := output("verification", fmt.Sprintf("%s is connecting. Compare %s on both devices, then enter those six digits here:", status.DeviceLabel, status.VerificationNumber), status); err != nil {
				return err
			}
			// The read of stdin cannot be canceled, so it stays unjoined: a
			// canceled pairing returns and the CLI process exits under it.
			answer := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(io.LimitReader(stdin, 256)).ReadString('\n')
				answer <- strings.TrimSpace(line)
			}()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case entered := <-answer:
				if entered != status.VerificationNumber {
					return errors.New("verification did not match; the pairing was canceled")
				}
			}
			// Another owner view may have allowed this invitation first,
			// after the person compared the same number here.
			if err := call("ConfirmDevicePairing", nil, invite.LinkID); err != nil && !pairingAlreadyAllowed(err) {
				return err
			}
			confirmed = true
			return output("paired", "Device connected. The backend keeps running when this console closes.", nil)
		case "accessEnded":
			return errors.New("this device was allowed, and its access has since ended or expired; run agent-overflow pair to pair it again")
		case "deviceRemoved":
			return errors.New("this device was allowed, and has since been removed in Devices; choose Restore or Forget on it there, then run agent-overflow pair again")
		case "pending":
		default:
			return fmt.Errorf("the pairing is %s; run agent-overflow pair to try again", status.State)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
