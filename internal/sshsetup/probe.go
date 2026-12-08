package sshsetup

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/secret"
)

// Executable states a probe reports. A file that exists but cannot run is
// never reported missing: installing over it would hide the real fault.
const (
	ExecutableReady            = "ready"
	ExecutableMissing          = "missing"
	ExecutableLoaderError      = "loader_error"
	ExecutablePermissionDenied = "permission_denied"
	ExecutableUnsupportedCLI   = "unsupported_cli"
)

// Service states a probe reports.
const (
	ServiceRunning      = "running"
	ServiceStopped      = "stopped"
	ServiceNotInstalled = "not_installed"
	ServiceUnknown      = "unknown"
)

// Linger states a probe reports for a Linux host.
const (
	LingerEnabled  = "enabled"
	LingerDisabled = "disabled"
	LingerUnknown  = "unknown"
)

// Route values mirror the remote `network status` record.
const (
	RouteLocal   = "local"
	RouteLAN     = "lan"
	RouteTailnet = "tailnet"
	RouteHTTPS   = "https"
)

// Probe is what one read-only SSH command learned about a host.
type Probe struct {
	Target string `json:"target"`
	// OS is "linux", "darwin", or the remote `uname -s` lowercased.
	OS   string `json:"os"`
	Arch string `json:"arch"`
	WSL  bool   `json:"wsl"`
	// Path is the resolved remote executable, empty when none was found.
	Path       string `json:"path,omitempty"`
	Executable string `json:"executable"`
	// Detail is the executable's own scrubbed output when it could not run
	// the setup commands.
	Detail string `json:"detail,omitempty"`
	// Service is the background service's state; Backend reports whether an
	// app or service answers on the host right now, whichever runs it.
	Service string `json:"service"`
	Backend bool   `json:"backend"`
	Route   string `json:"route,omitempty"`
	URL     string `json:"url,omitempty"`
	HTTPS   bool   `json:"https"`
	Tailnet bool   `json:"tailnet"`
	// Linger is only meaningful on Linux.
	Linger string `json:"linger"`
	// Install says what setup can do about a missing executable: offer the
	// named release, or tell the person how to install it themselves.
	Install InstallOffer `json:"install"`
}

// InstallOffer is the answer for a host with no Agent Overflow.
type InstallOffer struct {
	// Version is the release setup can install; empty when it cannot.
	Version string `json:"version,omitempty"`
	// Manual tells the person how to install it by hand.
	Manual string `json:"manual,omitempty"`
}

// hostNetwork is the remote `network status --json` record.
type hostNetwork struct {
	Route        string `json:"route"`
	URL          string `json:"url"`
	HTTPS        bool   `json:"https"`
	Tailnet      bool   `json:"tailnet"`
	SignInURL    string `json:"signInUrl"`
	TailnetError string `json:"tailnetError"`
}

// InstallCommand installs the headless build on a Linux computer by hand.
const InstallCommand = `curl -fsSL https://github.com/randalmurphal/agent-overflow/releases/latest/download/install.sh | sh -s -- --headless`

// probeLimit bounds what a probe reads back.
const probeLimit = 16 * 1024

// ProbeTimeout bounds one probe's SSH command, and ReleaseCheckTimeout the
// release feed lookup a probe of a host with nothing installed adds.
const (
	ProbeTimeout        = 40 * time.Second
	ReleaseCheckTimeout = 30 * time.Second
)

// installable reports whether setup may install the headless binary here.
func (p Probe) installable() bool {
	return p.Executable == ExecutableMissing && p.OS == "linux" && p.Arch == "x86_64" && !p.WSL
}

// manualInstall is the instruction for a host setup does not install on.
func manualInstall(p Probe) string {
	switch {
	case p.OS == "darwin":
		return fmt.Sprintf("Install the Agent Overflow app on %s from the latest release, open it once, then check again.", p.Target)
	case p.WSL:
		return fmt.Sprintf("%s is Windows Subsystem for Linux. Install Agent Overflow for Windows on that PC, then connect to it.", p.Target)
	case p.OS == "linux" && p.Arch != "x86_64":
		return fmt.Sprintf("No Agent Overflow release is published for Linux %s. Build it from source on %s, then check again.", p.Arch, p.Target)
	case p.OS == "linux":
		return fmt.Sprintf("Install it on %s by running this there, then check again: %s", p.Target, InstallCommand)
	}
	return fmt.Sprintf("Install Agent Overflow on %s, then check again.", p.Target)
}

func runProbe(ctx context.Context, runner Runner, target string, binary remoteBinary) (Probe, error) {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	stdout := procutil.NewTailBuffer(probeLimit)
	diagnostic := procutil.NewTailBuffer(4096)
	if err := runner.Run(ctx, target, probeCommand(binary), nil, stdout, diagnostic); err != nil {
		// The probe is every setup's first SSH connection, so it is where a
		// refusal the person fixes outside the app shows.
		return Probe{}, fmt.Errorf("%w%s", commandError("check "+target, diagnostic, err), sshHint(target, diagnostic.String()))
	}
	probe := parseProbe(stdout.String())
	probe.Target = target
	if probe.OS == "" {
		return Probe{}, fmt.Errorf("check %s: the remote shell did not answer the setup check", target)
	}
	return probe, nil
}

func parseProbe(output string) Probe {
	probe := Probe{Executable: ExecutableUnsupportedCLI, Service: ServiceUnknown, Linger: LingerUnknown}
	values := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 4096), probeLimit)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if ok {
			values[key] = value
		}
	}
	probe.OS = strings.ToLower(strings.TrimSpace(values["os"]))
	probe.Arch = strings.TrimSpace(values["arch"])
	probe.WSL = values["wsl"] == "yes"
	probe.Path = boundedLine(values["path"], 1024)
	switch values["linger"] {
	case "Linger=yes":
		probe.Linger = LingerEnabled
	case "Linger=no":
		probe.Linger = LingerDisabled
	}
	detail := secret.ScrubText(boundedLine(values["detail"], 400))
	switch {
	case values["binary"] == ExecutableMissing:
		probe.Executable = ExecutableMissing
	case values["binary"] == ExecutablePermissionDenied:
		probe.Executable = ExecutablePermissionDenied
	case values["exec"] == "127":
		// The file exists and is executable, so 127 is the dynamic loader or
		// a missing interpreter, not a missing command.
		probe.Executable, probe.Detail = ExecutableLoaderError, detail
	case values["exec"] == "126" && strings.Contains(strings.ToLower(detail), "permission denied"):
		probe.Executable, probe.Detail = ExecutablePermissionDenied, detail
	case values["exec"] == "126":
		probe.Executable, probe.Detail = ExecutableLoaderError, detail
	case values["cli"] == "yes":
		probe.Executable = ExecutableReady
	default:
		probe.Detail = detail
	}
	if probe.Executable != ExecutableReady {
		return probe
	}
	var service struct {
		Installed bool `json:"installed"`
		Running   bool `json:"running"`
		Manager   string
	}
	if json.Unmarshal([]byte(values["service"]), &service) == nil && service.Manager != "" {
		switch {
		case service.Running:
			probe.Service = ServiceRunning
		case service.Installed:
			probe.Service = ServiceStopped
		default:
			probe.Service = ServiceNotInstalled
		}
	}
	var network hostNetwork
	if json.Unmarshal([]byte(values["network"]), &network) == nil && network.Route != "" {
		probe.Backend = true
		probe.Route = boundedLine(network.Route, 16)
		probe.URL = boundedLine(network.URL, 1024)
		probe.HTTPS = network.HTTPS
		probe.Tailnet = network.Tailnet
	}
	return probe
}

func boundedLine(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		value = value[:limit]
	}
	return strings.ToValidUTF8(value, "")
}

// commandError turns a failed remote command into a user-facing error with
// its scrubbed diagnostic.
func commandError(what string, diagnostic *procutil.TailBuffer, err error) error {
	if text := secret.ScrubText(strings.TrimSpace(diagnostic.String())); text != "" {
		return fmt.Errorf("%s: %s", what, text)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: the computer did not answer in time", what)
	}
	return fmt.Errorf("%s: %v", what, secret.ScrubText(err.Error()))
}

// sshHint is the remedy for an SSH refusal setup cannot fix itself.
func sshHint(target, diagnostic string) string {
	switch {
	case strings.Contains(diagnostic, "Host key verification failed"):
		return fmt.Sprintf(" Run `ssh %s` in a terminal once to accept its key, then try again.", target)
	case strings.Contains(diagnostic, "Permission denied"):
		return " Setup uses your SSH keys or agent; password logins are not supported."
	}
	return ""
}
