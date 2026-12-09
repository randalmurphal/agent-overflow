//go:build !noremote

package tailnet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agent-overflow/internal/atomicfile"
)

const (
	// hostnameFile records, inside the state directory, the name the node
	// was enrolled under. Written once before the first start; every
	// later start presents the same name.
	hostnameFile = "hostname"

	// stateFile is the file tsnet keeps the node's identity in. Its
	// presence without hostnameFile marks a node enrolled before names
	// were persisted, which registered as DefaultHostname.
	stateFile = "tailscaled.state"

	// hostnamePrefix marks a node name derived from the machine's name.
	hostnamePrefix = "ao-"

	// maxLabelLen is the RFC 1123 limit on one DNS label, which the
	// node name becomes under the tailnet's MagicDNS domain.
	maxLabelLen = 63
)

// nodeHostname returns the name the node in dir presents to the
// coordination server, choosing and persisting it the first time.
//
// tsnet sends its Hostname on every start, so presenting a different
// name over existing state renames the node and breaks its ts.net URL
// and certificate. The choice is therefore made once per state
// directory: a persisted name is reused as is, a node enrolled before
// names were persisted keeps DefaultHostname, and a fresh directory
// records hostnameFor(machine) before tsnet writes anything. A failed
// machine lookup records DefaultHostname for good rather than leaving
// the choice open, since choosing later would rename the enrolled node.
// Forget removes the directory, so a later enrollment chooses again.
func nodeHostname(dir string, machine func() (string, error)) (string, error) {
	path := filepath.Join(dir, hostnameFile)
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		name := strings.TrimSpace(string(data))
		if !validLabel(name) {
			return "", fmt.Errorf("tailnet: the node name recorded in %s is not a DNS label (%q); forget the node to choose a new one", path, name)
		}
		return name, nil
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("tailnet: read the node name: %w", err)
	}

	if _, err := os.Stat(filepath.Join(dir, stateFile)); err == nil {
		return DefaultHostname, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("tailnet: inspect node state: %w", err)
	}

	// A machine name that cannot be read is not worth refusing to start
	// over: DefaultHostname is a working name, and recording it keeps
	// the node from being renamed once the lookup succeeds.
	name := DefaultHostname
	if machineName, err := machine(); err == nil {
		name = hostnameFor(machineName)
	}
	if err := atomicfile.Write(path, []byte(name+"\n")); err != nil {
		return "", fmt.Errorf("tailnet: record the node name: %w", err)
	}
	return name, nil
}

// hostnameFor derives a node name from the machine's hostname: its first
// DNS label, lowercased, with every run of characters outside [a-z0-9]
// collapsed to one hyphen, prefixed with "ao-" and capped at one DNS
// label. A name that leaves nothing distinctive (empty, all punctuation,
// localhost) falls back to DefaultHostname.
func hostnameFor(machine string) string {
	label, _, _ := strings.Cut(machine, ".")
	var b strings.Builder
	pendingHyphen := false
	for _, r := range strings.ToLower(label) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pendingHyphen && b.Len() > 0 {
				b.WriteByte('-')
			}
			pendingHyphen = false
			b.WriteRune(r)
			continue
		}
		pendingHyphen = true
	}
	label = b.String()
	if label == "" || label == "localhost" {
		return DefaultHostname
	}
	name := hostnamePrefix + label
	if len(name) > maxLabelLen {
		name = strings.TrimRight(name[:maxLabelLen], "-")
	}
	return name
}

// validLabel reports whether name is one RFC 1123 DNS label in the
// lowercase form hostnameFor produces.
func validLabel(name string) bool {
	if name == "" || len(name) > maxLabelLen || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
