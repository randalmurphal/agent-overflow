package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"agent-overflow/internal/dispatchrefusal"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/transport"
	"github.com/google/uuid"
)

// remoteContextError marks an error that already carries its operation
// context, so a caller wrapping an inner call's result never repeats it.
type remoteContextError struct{ error }

func (e remoteContextError) Unwrap() error { return e.error }

// remoteRef is the computer and job an error is about. The model retries by
// id; a person knows the computer and the job by name, so a message names
// both when the names are known here.
type remoteRef struct {
	ComputerID   string
	ComputerName string
	RequestID    string
	Label        string
	// EarlierStart says an earlier start under RequestID may have run and
	// is not resolved, so a failure of this call says nothing about it.
	EarlierStart bool
}

// remoteRef resolves the names this computer holds for a computer and one of
// its jobs. Saved profiles and the watch table only; it never probes a peer.
func (a *App) remoteRef(computerID, requestID string) remoteRef {
	ref := remoteRef{ComputerID: computerID, RequestID: requestID}
	if !entityid.Valid(computerID) {
		return ref
	}
	ref.ComputerName = a.remoteComputerNames()[computerID]
	if entityid.Valid(requestID) && a.store != nil {
		if w, err := a.store.GetRemoteWatch(computerID, requestID); err == nil {
			ref.Label = w.Label
		}
	}
	return ref
}

// remoteOperationError names the operation, computer and job a tool refusal
// addressed and wraps err for the model. Names are resolved only for an
// actual error; wrapping is idempotent.
func (a *App) remoteOperationError(action, computerID, requestID string, err error) error {
	var done remoteContextError
	if err == nil || errors.As(err, &done) {
		return err
	}
	return remoteOperationErrorFor(action, a.remoteRef(computerID, requestID), err)
}

// Never infer acceptance from an RPC failure. The chosen request ID is the
// recovery handle even when the destination ran the command but lost its reply.
// Wrapping is idempotent: the innermost call names the operation.
func remoteOperationErrorFor(action string, ref remoteRef, err error) error {
	var done remoteContextError
	if err == nil || errors.As(err, &done) {
		return err
	}
	code, message, uncertain := remoteErrorDetails(action, err)
	prefix := "Remote " + action
	if entityid.Valid(ref.ComputerID) {
		if ref.ComputerName != "" {
			prefix += " on " + ref.ComputerName + " (computer " + ref.ComputerID + ")"
		} else {
			prefix += " on computer " + ref.ComputerID
		}
	}
	if entityid.Valid(ref.RequestID) {
		if ref.Label != "" {
			prefix += " for " + strconv.Quote(ref.Label) + " (request " + ref.RequestID + ")"
		} else {
			prefix += " for request " + ref.RequestID
		}
	}
	if entityid.Valid(ref.RequestID) {
		switch {
		case uncertain || ref.EarlierStart:
			if !uncertain {
				message += " An earlier attempt with this request_id may already have run."
			}
			message += " Check remote_status with these same IDs."
			if action == "run" {
				message += " If necessary, retry identical arguments with the SAME request_id; a new ID could run the command twice."
			}
			if action == "cancel" {
				message += " Cancellation is not confirmed; if the job is still running, retry remote_cancel with these IDs."
			}
		case remotePairingCode(code):
			message += " Keep these IDs and retry with them once the computer is reconnected."
		}
	}
	return remoteContextError{errorsx.Public(code, fmt.Sprintf("%s: %s", prefix, message), err)}
}

// remotePairingCode reports the refusals a reconnect resolves; the job, if
// accepted, is unaffected and keeps its ids.
func remotePairingCode(code string) bool {
	switch code {
	case "remote_not_paired", "remote_pairing_expired", "remote_pairing_pending", "remote_pairing_unavailable", "remote_pairing_replaced", "remote_connection_failed", "remote_request_timeout":
		return true
	}
	return false
}

// remoteErrorDetails is the public code and message for err, with no
// operation or id prefix: the text a person reads beside a row that already
// names the computer and the job. A cause with no reviewed public text stays
// in the host log behind a reference. uncertain means the destination may
// have acted on the request, which a call the carrier never sent
// (rpcclient.NotSent) rules out.
func remoteErrorDetails(action string, err error) (code, message string, uncertain bool) {
	var done remoteContextError
	if errors.As(err, &done) {
		code, message, _ = errorsx.PublicDetails(err)
		return code, message, false
	}
	var known bool
	code, message, known = errorsx.PublicDetails(err)
	var remote *rpcclient.Error
	if !known && errors.As(err, &remote) {
		code = remote.Code
		switch {
		case remote.DispatchRefusal() != nil:
			// The destination's dispatcher refused before any method ran:
			// it lacks the method or cannot read its arguments. The code
			// is this computer's own and the frame carries no dispatch
			// mark, so a reader never takes it for a refusal by the
			// computer it reached. What did not fit stays in the wrapped
			// cause, which the frame's detail lists.
			code, message = "remote_unsupported", dispatchrefusal.Forwarded(remote.DispatchRefusal().Kind)
		case strings.HasPrefix(code, "remote_"), code == "workspace_not_registered":
			message = remote.Message
		case code == transport.ErrCodeScopeRequired:
			message = "The pairing does not grant permission to run remote commands. Ask the user to reconnect with full device access."
		case code == transport.ErrCodeAuthFailed:
			message = "The destination refused this pairing's credentials. Reconnect the computer in Settings → Devices → Computers."
		case code == transport.ErrCodeBadParams:
			// A method there refused its arguments, or one of them did not
			// decode; either way nothing ran.
			message = remote.Message
		default:
			message = "The destination could not complete the request. Its reported error: " + remote.Message + ". If it is running an older AO build, update it for detailed command errors."
			uncertain = true
		}
	} else if !known {
		uncertain = !rpcclient.NotSent(err)
		code, message = remoteFailureText(err, uncertain)
		cid := uuid.NewString()
		log.Printf("remote %s failed (id: %s): %v", action, cid, err)
		message += " Reference: " + cid + "."
	}
	return code, message, uncertain
}

// remoteFailureText is the code and message for a failure with no reviewed
// text: a connection, a cancellation or a timeout, else an internal error.
// sent says whether the destination may have the call, which is what the
// person or model must check before trying again.
func remoteFailureText(err error, sent bool) (code, message string) {
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled) && sent:
		return "remote_request_canceled", "The request was canceled before a response was received. This does not cancel an accepted remote job."
	case errors.Is(err, context.Canceled):
		return "remote_request_canceled", "The request was canceled before it was sent."
	case errors.Is(err, context.DeadlineExceeded) && sent:
		return "remote_request_timeout", "Timed out waiting for the destination. Check its connection and try reading the job status again."
	case errors.Is(err, context.DeadlineExceeded):
		return "remote_request_timeout", "Timed out reaching the destination, so nothing was sent. Check its connection."
	case !errors.As(err, &network) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF):
		if sent {
			return "remote_internal_error", "Agent Overflow could not complete this request. Check the originating computer's logs using the reference below."
		}
		return "remote_internal_error", "Agent Overflow could not send this request, so nothing was sent. Check the originating computer's logs using the reference below."
	case sent:
		return "remote_connection_failed", "Could not get a response from the destination. Check that it is awake, Agent Overflow is running, and LAN or Tailscale connectivity is available."
	}
	return "remote_connection_failed", "Could not reach the destination, so nothing was sent. Check that it is awake, Agent Overflow is running, and LAN or Tailscale connectivity is available."
}

// remoteIssueText is the message a row shows for a failed check on its job.
// The row names the computer and the job itself, so the text carries neither
// ids nor a code.
func remoteIssueText(action string, err error) string {
	_, message, _ := remoteErrorDetails(action, err)
	return message
}

// remoteUserError is the failure of something a person did from the UI, in
// their words: what could not be done to which job on which computer.
func (a *App) remoteUserError(verb, computerID, requestID string, err error) error {
	if err == nil {
		return nil
	}
	ref := a.remoteRef(computerID, requestID)
	code, message, _ := remoteErrorDetails(verb, err)
	return errorsx.Public(code, remoteUserMessage(verb, ref.Label, ref.ComputerName, message), err)
}

// pageMessageLimit is how much of an RPC error's message a page shows: it
// clamps the rest (LOG_STRING_MAX in frontend/src/lib/transport/frames.ts,
// counted in UTF-16 code units), and internal/constgen generates its value
// there from this one.
const pageMessageLimit = 256

// remoteUserNameMax bounds the computer's name in a person's error, which
// the computer's owner chose.
const remoteUserNameMax = 40

// remoteUserMessage is "Could not <verb> <job> on <computer>: <message>",
// with the job's label shortened so the whole fits what a page shows and
// message, which says what to do, is never cut. A label with no room left
// reads as "the remote job".
func remoteUserMessage(verb, label, computer, message string) string {
	where := ""
	if computer != "" {
		where = " on " + truncateRunes(computer, remoteUserNameMax)
	}
	compose := func(subject string) string {
		return fmt.Sprintf("Could not %s %s%s: %s", verb, subject, where, message)
	}
	if label == "" {
		return compose("the remote job")
	}
	room := pageMessageLimit - utf16Len(compose(`""`))
	for runes := utf8.RuneCountInString(label); room > 1 && runes > 0; runes-- {
		subject := strconv.Quote(truncateRunes(label, runes))
		if utf16Len(subject)-2 <= room {
			return compose(subject)
		}
	}
	return compose("the remote job")
}

// utf16Len is text's length as a page counts it.
func utf16Len(text string) int {
	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

func remoteErrorText(err error) string {
	if code, message, ok := errorsx.PublicDetails(err); ok {
		return "[" + code + "] " + message
	}
	return err.Error()
}
