//go:build !noremote

package deviceclient

import (
	"errors"
	"testing"
)

// The client's lock holders report a failed release the same way the
// profile functions do; they live behind the remote build tag with the
// backend fixture they need.
func TestClientLockHoldersReportAFailedRelease(t *testing.T) {
	t.Run("sessionTransaction", func(t *testing.T) {
		client, _ := openAgainst(t, newBackend(t), nil)
		failProfileLockRelease(t, "backend-a")
		err := client.sessionTransaction(t.Context(), func(string, *Session) error { return nil })
		if !errors.Is(err, errReleaseRefused) {
			t.Fatalf("sessionTransaction = %v", err)
		}
	})
}
