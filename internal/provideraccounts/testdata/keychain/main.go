// Command keychain exercises the production adapter on a disposable macOS
// runner. Test binaries and harnesses always use the file backend.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"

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
	var current provideraccounts.CredentialSnapshot
	for _, value := range []string{`quotes " and \`, "café 😀", strings.Repeat("x", 4096)} {
		data, err := json.MarshalIndent(map[string]string{"fixture": value}, "", "  ")
		if err != nil {
			return err
		}
		if err := c.WriteDedicatedCredential(name, "scope", data); err != nil {
			return err
		}
		got, err := c.ReadDedicatedCredential(name, "scope")
		if err != nil {
			return err
		}
		var parsed map[string]string
		if err := json.Unmarshal(got.Bytes(), &parsed); err != nil || parsed["fixture"] != value {
			return fmt.Errorf("Keychain round trip failed for %d bytes", len(data))
		}
		if err := c.WriteAccountCredential(name, "saved", got.Bytes()); err != nil {
			return err
		}
		change := provideraccounts.Activation{Current: current, TargetID: "saved", Target: got}
		if err := c.ApplyActivation(name, change); err != nil {
			return err
		}
		current, err = c.ReadCredentialSnapshot(name, "", true)
		if err != nil {
			return err
		}
		if !bytes.Equal(current.Bytes(), got.Bytes()) {
			return errors.New("activated login differs from source")
		}
	}
	if err := c.ApplyActivation(name, provideraccounts.Activation{Current: current}); err != nil {
		return err
	}
	if _, err := c.ReadCredential(name, "", true); !provideraccounts.IsCredentialMissing(err) {
		return fmt.Errorf("sign-out left an active login: %v", err)
	}
	if err := c.RemoveDedicatedHome(name, "scope"); err != nil {
		return err
	}
	if _, err := c.ReadDedicatedCredential(name, "scope"); !provideraccounts.IsCredentialMissing(err) {
		return fmt.Errorf("removed home still has a login: %v", err)
	}
	return c.RemoveAccount(name, "saved")
}
