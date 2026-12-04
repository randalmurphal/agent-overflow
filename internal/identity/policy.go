package identity

import (
	"time"

	"agent-overflow/internal/store"
)

// Credential windows for paired devices and pending enrollment.
const (
	// PairingLinkTTL is the window a pairing link may be redeemed in (§4
	// "Pairing" step 3). Five minutes is the spec's number: long enough to
	// walk a phone to a laptop, short enough that a link left in a chat
	// message is dead by the time anyone scrolls back.
	PairingLinkTTL = 5 * time.Minute

	// PairingConfirmWindow is how long a redeemed-but-unconfirmed session
	// stays presentable. It bounds the state where a credential exists and
	// admits nothing: past it the device needs a fresh link, which is the
	// same answer the owner would give by refusing the number.
	PairingConfirmWindow = 10 * time.Minute

	// browserAccessTTL is the short window the spec names for the browser
	// class. A browser profile is the only client with a script-execution
	// surface, so access tokens rotate often on purpose.
	browserAccessTTL = 15 * time.Minute
	// browserBearerRefreshTTL keeps a plain-HTTP bearer browser signed in
	// across a working day and no further. Key-bound browsers bind refresh
	// to a non-extractable device key and use nativeRefreshTTL.
	browserBearerRefreshTTL = 12 * time.Hour

	// nativeAccessTTL / nativeRefreshTTL cover native clients (desktop,
	// phone, CLI, peer-backend) and the sliding refresh window for
	// key-bound browsers whose refresh secret cannot be used without the
	// device's private key.
	nativeAccessTTL  = time.Hour
	nativeRefreshTTL = 30 * 24 * time.Hour
)

// TokenPolicy contains the access and refresh windows for paired devices.
type TokenPolicy struct {
	Access  time.Duration
	Refresh time.Duration
}

func (p TokenPolicy) Renewable() bool { return p.Refresh > 0 }

// RenewablePolicyForDevice returns the paired credential windows for a device
// row. Key-bound browsers get the 30-day sliding refresh window while keeping
// the 15-minute access window; bearer browsers keep the 12-hour refresh window.
func RenewablePolicyForDevice(device store.Device) TokenPolicy {
	return RenewablePolicyForProof(DeviceClass(device.Class), proofKindOf(device))
}

// RenewablePolicyForProof returns the paired credential windows for a device
// class and proof kind.
func RenewablePolicyForProof(device DeviceClass, proof ProofKind) TokenPolicy {
	if device == DeviceBrowser {
		refresh := browserBearerRefreshTTL
		if proof == ProofSignedKey {
			refresh = nativeRefreshTTL
		}
		return TokenPolicy{Access: browserAccessTTL, Refresh: refresh}
	}
	return TokenPolicy{Access: nativeAccessTTL, Refresh: nativeRefreshTTL}
}

// RenewablePolicyFor is used only by paired credential issuance when only the
// device class is known. Callers holding a device row should call
// RenewablePolicyForDevice so key-bound browsers get their refresh window.
func RenewablePolicyFor(device DeviceClass) TokenPolicy {
	return RenewablePolicyForProof(device, ProofBearer)
}
