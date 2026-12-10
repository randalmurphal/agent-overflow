package boot

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	appservice "agent-overflow/internal/app"
	"agent-overflow/internal/identity"
)

// First-device enrollment from the serve console
// (docs/specs/remote-access.md §4; walkthrough in
// docs/architecture/serve-mode.md).
//
// The problem this solves exists only on a headless host. Pairing needs an
// OWNER SURFACE — something already trusted, that shows the operator the
// verification number the new device is displaying and takes their yes or
// no. Every other boot mode has one: a window. A serve host has a
// terminal, and nothing else.
//
// So the terminal becomes it, on exactly the same terms. Nothing here
// decides anything about identity: the flow calls MintOwnDevicePairing,
// DevicePairingStatus and ConfirmDevicePairing — the same four methods the
// settings screen calls, in the same order — and identity applies its own
// rules to each. The single-use link, the proof of possession, the
// five-minute window, the confirmation window, the verification number
// derived from the device's own key: all of it is unchanged and none of it
// is reachable from here.
//
// The one thing this DOES assert is that the caller is host-present, and
// it does not assert it by claiming anything. An in-process call carries
// no session context, and app_authz.go admits that caller by construction
// (its file header names the class). Holding a TTY on the machine is the
// same standing-at-it that the step-up requirement already recognises.
//
// Everything the console touches is injected — reader, writer, and the
// "is this a terminal" probe — so the whole exchange is driven by a test
// with no PTY anywhere.

const (
	// serveEnrollmentDeviceClass is argued at
	// appEnrollment.Mint. Spelled through identity's own constants so the
	// class this mode enrolls cannot drift from the declared vocabulary.
	serveEnrollmentDeviceClass = string(identity.DeviceBrowser)
)

// serveEnrollment is the slice of the owner surface the console drives.
// An interface rather than a *appservice.App so a test can supply a scripted pairing
// exchange; appEnrollment in serve.go is the production one and does
// nothing but forward.
type serveEnrollment interface {
	Enrolled() (bool, error)
	Mint() (appservice.PairingInvite, error)
	Status(linkID string) (appservice.PairingStatusView, error)
	Confirm(linkID string) error
	Cancel(linkID string) error
}

// serveConsole is the terminal, injected.
type serveConsole struct {
	in  *bufio.Reader
	out io.Writer
	// interactive answers whether a person is on the other end of in. It
	// is a func rather than a bool so production can ask the OS and a test
	// can answer either way without one.
	interactive func() bool
	// logf receives an outcome line the console could not take.
	logf func(format string, args ...any)
}

func defaultServeConsole() serveConsole {
	return serveConsole{
		in:          bufio.NewReader(os.Stdin),
		out:         os.Stdout,
		interactive: stdinIsTerminal,
		logf:        log.Printf,
	}
}

// say writes to the console. The pairing steps whose safety depends on the
// operator reading a link, a number or a prompt stop on its error.
func (c serveConsole) say(format string, args ...any) error {
	_, err := fmt.Fprintf(c.out, format, args...)
	return err
}

// report writes an outcome to the console. Nothing waits on an outcome
// line, so a console that cannot take it logs the line itself, with the
// pairing failure it may carry, beside the write error.
func (c serveConsole) report(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if err := c.say("%s", line); err != nil {
		c.logf("serve: the console could not take %q: %v", strings.TrimSpace(line), err)
	}
}

// stdinIsTerminal reports whether stdin is a character device.
//
// A character device is the property that matters, and it is what
// separates the two callers this mode has: a person at a terminal gets one,
// while systemd and launchd hand a service /dev/null or a socket. Deciding
// from the mode bits rather than an ioctl keeps this stdlib-only and
// correct on every platform the mode runs on — a pipe, a regular file and
// a redirected journal are all non-interactive, which is the right answer
// for each.
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		// Something is wrong with fd 0. Treat that as "nobody is there",
		// which fails toward printing a remedy instead of blocking a
		// service on a read that will never return.
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// runServeEnrollment offers the console as the owner surface when this
// backend has no device that could reach it, and returns immediately when
// it has one.
//
// Errors are printed, never fatal. A backend that refused to serve because
// it could not offer a pairing link would be strictly worse than one an
// operator has to enroll a different way — and the different way exists:
// the Settings → Access screen, from any device already paired.
func runServeEnrollment(ctx context.Context, console serveConsole, surface serveEnrollment, poll time.Duration) {
	enrolled, err := surface.Enrolled()
	if err != nil {
		console.report("Could not check which devices are paired with this backend: %v\n", err)
		return
	}
	if enrolled {
		return
	}
	if !console.interactive() {
		// One line, naming the remedy. A service manager's operator reads
		// this in the journal after wondering why they cannot sign in, so
		// it has to say what to do rather than what happened.
		console.report("%s\n",
			"No device is paired with this backend, and nothing here can confirm a new one: "+
				"run `agent-overflow pair --lan` from a terminal to pair a device while the service keeps running.")
		return
	}
	if err := enrollFirstDevice(ctx, console, surface, poll); err != nil {
		console.report("Pairing did not finish: %v\n", err)
	}
}

// enrollFirstDevice runs the exchange: mint, show, wait, compare, confirm.
func enrollFirstDevice(ctx context.Context, console serveConsole, surface serveEnrollment, poll time.Duration) error {
	invite, err := surface.Mint()
	if err != nil {
		return err
	}
	if err := console.say("\nNo device is paired with this backend yet.\n"+
		"Open this link on the device you want to use:\n\n"+
		"  %s\n\n"+
		"It works once, and it stops working in a few minutes.\n", invite.URL); err != nil {
		return cancelUnshown(surface, invite.LinkID, fmt.Errorf("show the link: %w", err))
	}

	status, err := awaitRedemption(ctx, surface, invite.LinkID, poll)
	if err != nil {
		return err
	}
	if status.Confirmed() {
		// Somebody confirmed from another surface while this waited. That
		// is a complete outcome, not a race to report as a failure.
		console.report("This link was confirmed somewhere else. That device is paired.\n")
		return nil
	}
	if !status.Redeemed() {
		return fmt.Errorf("the link is %s", status.State)
	}

	opener := "A device"
	if status.DeviceLabel != "" {
		opener = status.DeviceLabel
	}
	// The operator confirms by comparing this number, so a console that
	// cannot show it must not go on to ask.
	if err := console.say("\n%s opened the link and is showing a number.\n"+
		"This backend's number is: %s\n\n"+
		"Confirm only if the device shows the same number.\n", opener, status.VerificationNumber); err != nil {
		return cancelUnshown(surface, invite.LinkID, fmt.Errorf("show the verification number: %w", err))
	}

	confirm, err := askYesNo(console, "Do the numbers match? [y/N] ")
	if err != nil {
		// A closed or unreadable stdin is not a yes. Cancel, so a redeemed
		// link never sits waiting on an answer nobody can give.
		if cancelErr := surface.Cancel(invite.LinkID); cancelErr != nil {
			return fmt.Errorf("read the answer: %w (canceling the link also failed: %v)", err, cancelErr)
		}
		return fmt.Errorf("read the answer: %w", err)
	}
	if !confirm {
		if err := surface.Cancel(invite.LinkID); err != nil {
			return fmt.Errorf("cancel the link: %w", err)
		}
		console.report("Canceled. That device holds nothing, and the link is spent.\n")
		return nil
	}
	if err := surface.Confirm(invite.LinkID); err != nil {
		return fmt.Errorf("confirm the link: %w", err)
	}
	console.report("Paired. That device can now reach this backend.\n" +
		"Manage it, or add another, from Settings > Access.\n")
	return nil
}

// cancelUnshown cancels a link the operator could not be shown, so it is
// spent rather than left for whoever reads it elsewhere.
func cancelUnshown(surface serveEnrollment, linkID string, err error) error {
	if cancelErr := surface.Cancel(linkID); cancelErr != nil {
		return fmt.Errorf("%w (canceling the link also failed: %v)", err, cancelErr)
	}
	return err
}

// awaitRedemption polls one link until a device claims it or it settles.
//
// Polling rather than a subscription because there is nothing to subscribe
// to: redemption happens inside the session core on an HTTP request this
// process is serving, and the status read is one indexed row. A read
// failure ends the wait rather than retrying — the alternative is a loop
// that hides a broken store behind a spinner until the link expires.
func awaitRedemption(ctx context.Context, surface serveEnrollment, linkID string, poll time.Duration) (appservice.PairingStatusView, error) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		status, err := surface.Status(linkID)
		if err != nil {
			return appservice.PairingStatusView{}, err
		}
		if status.Redeemed() || status.Settled() {
			return status, nil
		}
		select {
		case <-ctx.Done():
			return appservice.PairingStatusView{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// askYesNo prompts once and reads one line.
//
// Once, not until-valid: this runs on a backend that is already serving,
// and a re-prompt loop on a stdin that has gone away would spin forever.
// Anything that is not an explicit yes is a no, which is the safe default
// for a question whose yes enrolls a device.
func askYesNo(console serveConsole, prompt string) (bool, error) {
	if err := console.say("%s", prompt); err != nil {
		return false, fmt.Errorf("show the prompt: %w", err)
	}
	line, err := console.in.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		// EOF with nothing typed is a closed stdin, not an answer. EOF
		// AFTER a word (a here-string, a pipe with no trailing newline) is
		// the answer somebody meant, so that case falls through.
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}
