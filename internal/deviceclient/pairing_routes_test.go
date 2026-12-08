//go:build !noremote

package deviceclient

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/computerroute"
)

func TestPairingRoutesRejectWrongIdentityAndPinBeforeRedemption(t *testing.T) {
	unexpected := func(http.ResponseWriter, *http.Request) { t.Error("route selection sent a credential-bearing request") }
	_, good := candidateServer(t, "target", unexpected)
	_, wrong := candidateServer(t, "other", unexpected)
	badPin := good
	badPin.CertFingerprint = "sha256:" + strings.Repeat("0", 64)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := SelectPairingRoute(ctx, "target", "Target", []computerroute.Route{wrong, badPin}); err == nil {
		t.Fatal("wrong identity or pin accepted")
	} else if want := "Target did not answer at any verified address"; !strings.Contains(err.Error(), want) {
		t.Fatalf("no verified route = %q, want it to name the computer: %q", err, want)
	}
	// An invitation without a name still reads as a sentence.
	if _, err := SelectPairingRoute(ctx, "target", "  ", []computerroute.Route{wrong}); err == nil || !strings.Contains(err.Error(), "The computer did not answer") {
		t.Fatalf("nameless no verified route = %v", err)
	}
	chosen, err := SelectPairingRoute(ctx, "target", "Target", []computerroute.Route{wrong, badPin, good})
	if err != nil || chosen != good {
		t.Fatalf("verified alternate not selected: %+v %v", chosen, err)
	}
}
