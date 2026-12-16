// Command keychain exercises the production adapter on a disposable macOS
// runner. Test binaries and harnesses always use the file backend.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
)

func main() {
	if runtime.GOOS != "darwin" || os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || !strings.HasPrefix(os.Getenv("USER"), "ao-ci-") {
		log.Fatal("requires the hosted macOS Keychain step")
	}
	if err := exercise(); err != nil {
		log.Fatal(err)
	}
}

func exercise() (retErr error) {
	dir, err := os.MkdirTemp("", "ao-credential-*")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(dir)) }()
	c, err := provideraccounts.NewCredentials(dir, provideraccounts.Policy{})
	if err != nil {
		return err
	}
	const name = "claude"
	if err := c.CreateDedicatedHome(name, "scope"); err != nil {
		return err
	}
	split, err := c.ReadCredentialSnapshot(name, "", true)
	if err != nil {
		return err
	}
	if !bytes.Contains(split.Bytes(), []byte("test-login")) {
		return errors.New("split login missing from the native credential")
	}
	current := split
	preserve := "split"
	for _, value := range []string{`quotes " and \`, "café 😀", strings.Repeat("x", 4096)} {
		data, err := json.MarshalIndent(map[string]string{"fixture": value}, "", "  ")
		if err != nil {
			return err
		}
		login, err := capture(c, data)
		if err != nil {
			return err
		}
		if err := c.WriteDedicatedCredential(name, "scope", login.Bytes()); err != nil {
			return err
		}
		got, err := c.ReadDedicatedCredential(context.Background(), name, "scope")
		if err != nil {
			return err
		}
		if !bytes.Equal(login.Bytes(), got.Bytes()) {
			return errors.New("dedicated login differs from captured login")
		}
		var parsed map[string]string
		if err := json.Unmarshal(got.Bytes(), &parsed); err != nil || parsed["fixture"] != value {
			return fmt.Errorf("Keychain round trip failed for %d bytes", len(data))
		}
		if err := c.WriteAccountCredential(name, "saved", got.Bytes()); err != nil {
			return err
		}
		change := provideraccounts.Activation{Current: current, PreserveID: preserve, TargetID: "saved", Target: got}
		if err := c.ApplyActivation(name, change); err != nil {
			return err
		}
		preserve = ""
		current, err = c.ReadCredentialSnapshot(name, "", true)
		if err != nil {
			return err
		}
		if !bytes.Equal(current.Bytes(), got.Bytes()) {
			return errors.New("activated login differs from source")
		}
	}
	restore := provideraccounts.Activation{Current: current, TargetID: "split", Target: split}
	if err := c.ApplyActivation(name, restore); err != nil {
		return err
	}
	// Sign-out compares both reassembled items with the original snapshot.
	if err := c.ApplyActivation(name, provideraccounts.Activation{Current: split}); err != nil {
		return err
	}
	if _, err := c.ReadCredential(name, "", true); !provideraccounts.IsCredentialMissing(err) {
		return fmt.Errorf("sign-out left an active login: %v", err)
	}
	if err := c.RemoveDedicatedHome(name, "scope"); err != nil {
		return err
	}
	if _, err := c.ReadDedicatedCredential(context.Background(), name, "scope"); !provideraccounts.IsCredentialMissing(err) {
		return fmt.Errorf("removed home still has a login: %v", err)
	}
	return errors.Join(c.RemoveAccount(name, "saved"), c.RemoveAccount(name, "split"))
}

// Capture the same bytes a sign-in would install, including normalization
// at the Keychain boundary. The launch must see the same temporary home.
func capture(c *provideraccounts.Credentials, data []byte) (login provideraccounts.CredentialSnapshot, retErr error) {
	home, err := c.NewEphemeralHomeWithCredential("claude", data, provideraccounts.EphemeralOwner{})
	if err != nil {
		return login, err
	}
	defer func() { retErr = errors.Join(retErr, home.Cleanup()) }()
	h, err := provider.DedicatedHome(provider.Claude, home.Path)
	if err != nil {
		return login, err
	}
	dir, named, err := h.ClaudeLaunchConfigDir()
	if err != nil {
		return login, err
	}
	if !named || dir != home.Path {
		return login, errors.New("sign-in and capture use different configuration directories")
	}
	return c.ReadEphemeralCredential(home)
}
