package aocli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/localcontrol"
	"agent-overflow/internal/serviceinstall"
	"agent-overflow/internal/supervise"
)

const (
	serviceUpdateCheckTimeout    = 30 * time.Second
	serviceUpdateDownloadTimeout = 20 * time.Minute
)

// serviceEnv is everything the service command needs to know about the machine
// it is running on. It is a PARAMETER rather than a set of calls inside the
// command, so the tests describe a host instead of running on one — and so
// there is no package-level seam a test has to remember to reset.
//
// The two lookups that can fail carry their error rather than being resolved
// eagerly: `service --help` must work on a host where os.Executable() does not.
type serviceEnv struct {
	goos          string
	goarch        string
	headless      bool
	executable    string
	executableErr error
	home          string
	homeErr       error
	configHome    string
	uid           string
	runner        serviceinstall.Runner
	// configRoot is the app-managed directory the backend keeps its data in,
	// and therefore where its launch state and staged versions live. Carried
	// with its error for the same reason executable is: `service --help` must
	// work on a host where it cannot be resolved.
	configRoot    string
	configRootErr error
	// releaseSource constructs the release feed for `service update --latest`
	// and `--version`. Production leaves this nil and constructs an
	// appupdate.ReleaseSource; tests inject a loopback server.
	releaseSource func(platform, arch, currentVersion string) (*appupdate.ReleaseSource, error)
	// desktopFiles overrides macOS bundle swap and in-use checks in tests.
	desktopFiles *supervise.DesktopFiles
}

// hostServiceEnv reads the real machine. lookupEnv supplies XDG_CONFIG_HOME,
// which is where systemd actually reads user units from.
func hostServiceEnv(lookupEnv func(string) (string, bool)) serviceEnv {
	env := serviceEnv{
		goos:     runtime.GOOS,
		goarch:   runtime.GOARCH,
		headless: appupdate.HeadlessBuild,
		uid:      strconv.Itoa(os.Getuid()),
		runner:   serviceinstall.ExecRunner{},
	}
	env.executable, env.executableErr = os.Executable()
	env.home, env.homeErr = os.UserHomeDir()
	env.configRoot, env.configRootErr = appdirs.Root()
	if configHome, ok := lookupEnv("XDG_CONFIG_HOME"); ok {
		env.configHome = configHome
	}
	return env
}

func serviceCommand(args []string, env serviceEnv, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return fail(stderr, exitError, serviceUsage)
	}
	switch args[0] {
	case "help", "--help", "-h":
		if err := writeOutput(stdout, serviceUsage); err != nil {
			return operationalError(stderr, err)
		}
		return exitOK
	case "install":
		return serviceInstall(args[1:], env, stdout, stderr)
	case "start", "stop":
		return serviceControl(args[0], args[1:], env, stdout, stderr)
	case "update":
		return serviceUpdate(args[1:], env, stdout, stderr)
	case "uninstall":
		return serviceUninstall(args[1:], env, stdout, stderr)
	case "status":
		return serviceStatus(args[1:], env, stdout, stderr)
	}
	return fail(stderr, exitError, fmt.Sprintf("agent-overflow service: unknown command %q\n", args[0])+serviceUsage)
}

// Control an already installed service without rewriting its unit or data.
func serviceControl(action string, args []string, env serviceEnv, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-overflow service "+action, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	usage := "Usage: agent-overflow service " + action + "\n"
	if code, done := parseServiceFlags(flags, args, usage, stdout, stderr); done {
		return code
	}
	if action == "start" && env.configRootErr == nil && env.configRoot != "" {
		// A desktop app may already own this data root. Reuse its backend;
		// starting a service alongside it would create a second provider owner.
		if endpoint, err := localcontrol.Read(env.configRoot); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			client, err := localcontrol.Dial(ctx, endpoint)
			cancel()
			if err == nil {
				client.Close()
				return succeed(stdout, stderr, "Agent Overflow is already running. Use agent-overflow pair to connect.\n")
			}
		}
	}
	manager, _, code := serviceManager(env, "", "", stderr)
	if manager == nil {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status, err := manager.Status(ctx)
	if err != nil {
		return operationalError(stderr, err)
	}
	if !status.Installed {
		return operationalError(stderr, fmt.Errorf("no service is installed; run agent-overflow service install first"))
	}
	if action == "start" {
		err = manager.Start(ctx)
	} else {
		err = manager.Stop(ctx)
	}
	if err != nil {
		return operationalError(stderr, err)
	}
	if action == "start" {
		return succeed(stdout, stderr, "Started the Agent Overflow service.\n")
	}
	return succeed(stdout, stderr, "Stopped the Agent Overflow service. It remains installed for the next login.\n")
}

func serviceInstall(args []string, env serviceEnv, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-overflow service install", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	listen := flags.String("listen", "", "bind address to pass to serve")
	binary := flags.String("binary", "", "path to the agent-overflow binary the service starts")
	if code, done := parseServiceFlags(flags, args, serviceInstallUsage, stdout, stderr); done {
		return code
	}

	manager, config, code := serviceManager(env, *binary, *listen, stderr)
	if manager == nil {
		return code
	}
	if err := manager.Install(context.Background()); err != nil {
		return operationalError(stderr, err)
	}

	var text strings.Builder
	text.WriteString("Installed the Agent Overflow service.\n")
	fmt.Fprintf(&text, "  Manager: %s\n", manager.Name())
	fmt.Fprintf(&text, "  Unit:    %s\n", manager.UnitPath())
	fmt.Fprintf(&text, "  Starts:  %s\n", strings.Join(serviceStartCommand(config), " "))
	for _, note := range manager.Notes() {
		fmt.Fprintf(&text, "\n%s\n", note)
	}
	return succeed(stdout, stderr, text.String())
}

// serviceUpdate is the LOCAL update path: the operator is standing at the
// machine, so there is no trial, no snapshot and no automatic rollback.
//
// The sequence is t3code's local command and the order is the point. Stop the
// unit FIRST: staging a version and moving the durable selection are exactly
// the two things a running supervisor is reading, and a selection written
// underneath one would be read on its next restart with no way to tell when.
// Then stage, then select, then start — so a failure at any step leaves the
// service stopped on a state that still names a version that works.
//
// This is also how a supervisor is replaced, which is the other half of the
// protocol boundary: a target that needs a newer update protocol than the
// installed supervisor is refused over the wire, and this is the command that
// refusal names.
func serviceUpdate(args []string, env serviceEnv, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-overflow service update", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var (
		binaryFlag  onceStringFlag
		versionFlag onceStringFlag
		latestFlag  onceBoolFlag
	)
	flags.Var(&binaryFlag, "binary", "the binary to install as the new version")
	flags.Var(&latestFlag, "latest", "download and install the newest published release")
	flags.Var(&versionFlag, "version", "download and install a specific release tag (e.g. v0.1.0 or 0.1.0)")
	if code, done := parseServiceFlags(flags, args, serviceUpdateUsage, stdout, stderr); done {
		return code
	}

	modeCount := 0
	if binaryFlag.set {
		modeCount++
	}
	if latestFlag.value {
		modeCount++
	}
	if versionFlag.set {
		modeCount++
	}
	if modeCount > 1 {
		return fail(stderr, exitError, "agent-overflow service update: --latest, --version, and --binary are mutually exclusive\n"+serviceUpdateUsage)
	}
	if binaryFlag.set && strings.TrimSpace(binaryFlag.value) == "" {
		return fail(stderr, exitError, "agent-overflow service update: --binary requires a path\n"+serviceUpdateUsage)
	}
	var releaseTag string
	if versionFlag.set {
		releaseTag = strings.TrimSpace(versionFlag.value)
		if releaseTag == "" {
			return fail(stderr, exitError, "agent-overflow service update: --version requires a release tag\n"+serviceUpdateUsage)
		}
		if !appupdate.ValidReleaseTag(releaseTag) {
			return fail(stderr, exitError, fmt.Sprintf("agent-overflow service update: invalid release tag %q\n", releaseTag)+serviceUpdateUsage)
		}
		if !strings.HasPrefix(releaseTag, "v") {
			releaseTag = "v" + releaseTag
		}
	}

	manager, config, code := serviceManager(env, binaryFlag.value, "", stderr)
	if manager == nil {
		return code
	}
	if env.configRootErr != nil {
		return fail(stderr, exitError, fmt.Sprintf("agent-overflow service: cannot find the config root: %v\n", env.configRootErr))
	}
	layout, err := supervise.NewLayout(env.configRoot)
	if err != nil {
		return operationalError(stderr, err)
	}

	if latestFlag.value || versionFlag.set {
		return serviceUpdateFromRelease(env, manager, config, layout, releaseTag, stdout, stderr)
	}

	// Ask the binary what it is, in its own process. It is the only thing that
	// can answer, and an answer that comes back also proves the file runs on
	// this host at all — which is worth learning before the service is stopped
	// rather than after.
	answer, err := servicePreflight(config.Executable, env.runner)
	if err != nil {
		return operationalError(stderr, err)
	}
	if err := supervise.ValidVersion(answer.Version); err != nil {
		return fail(stderr, exitError, fmt.Sprintf("agent-overflow service: %s reports version %q, which cannot name a directory: %v\n",
			config.Executable, answer.Version, err))
	}

	if err := manager.Stop(context.Background()); err != nil {
		return operationalError(stderr, err)
	}
	if err := supervise.StageBinary(layout, answer.Version, config.Executable); err != nil {
		return operationalError(stderr, err)
	}
	state, err := supervise.Adopt(answer.Version)
	if err != nil {
		return operationalError(stderr, err)
	}
	if err := supervise.SaveState(layout, state); err != nil {
		return operationalError(stderr, err)
	}
	if err := manager.Start(context.Background()); err != nil {
		return operationalError(stderr, err)
	}

	return succeed(stdout, stderr, fmt.Sprintf("Updated the Agent Overflow service to version %s.\n", answer.Version)+
		fmt.Sprintf("  Manager: %s\n", manager.Name())+
		fmt.Sprintf("  Staged:  %s\n", filepath.Join(mustVersionDir(layout, answer.Version), supervise.BinaryName))+
		fmt.Sprintf("  Starts:  %s\n", strings.Join(serviceStartCommand(config), " ")))
}

// serviceUpdateFromRelease resolves a published release (the newest stable one
// when tag is empty, or the named tag), verifies its SHA-256 checksum, unpacks
// it, preflights it, and stages the supervisor replacement beside
// config.Executable BEFORE stopping the running service.
func serviceUpdateFromRelease(
	env serviceEnv,
	manager serviceinstall.Manager,
	config serviceinstall.Config,
	layout supervise.Layout,
	tag string,
	stdout, stderr io.Writer,
) int {
	platform := appupdate.ServiceArtifactPlatformFor(env.goos, env.headless)
	if platform == "" || strings.TrimSpace(env.goarch) == "" {
		return operationalError(stderr, fmt.Errorf(
			"no release artifact is published for %s/%s (headless=%t); update with --binary <path>",
			env.goos, env.goarch, env.headless))
	}

	// Confirm the service is installed and starts THIS executable before
	// downloading anything: replacing an unrelated copy leaves the real
	// supervisor untouched while adopting the new version.
	statusCtx, cancelStatus := context.WithTimeout(context.Background(), 30*time.Second)
	status, err := manager.Status(statusCtx)
	cancelStatus()
	if err != nil {
		return operationalError(stderr, err)
	}
	if !status.Installed {
		return operationalError(stderr, errors.New("no service is installed; run agent-overflow service install first"))
	}
	installedExec, err := serviceinstall.InstalledExecutable(manager.UnitPath(), env.goos)
	if err != nil {
		return operationalError(stderr, err)
	}
	if canonicalPath(installedExec) != canonicalPath(config.Executable) {
		modeFlag := "--latest"
		if tag != "" {
			modeFlag = "--version " + tag
		}
		return operationalError(stderr, fmt.Errorf(
			"the installed service starts %s, not %s; run %s service update %s (or reinstall the service with %s service install)",
			installedExec, config.Executable, installedExec, modeFlag, config.Executable))
	}

	if err := supervise.CheckInstallTarget(config.Executable, env.goos, env.goos == "darwin"); err != nil {
		return operationalError(stderr, err)
	}

	var currentVersion string
	if tag == "" {
		// Only `--latest` compares against the active version; an explicit
		// `--version <tag>` always installs that tag and can recover a host
		// whose service-state.json is corrupt.
		if state, found, err := supervise.LoadState(layout); err != nil {
			return operationalError(stderr, err)
		} else if found {
			currentVersion = state.ActiveVersion
		}
	}

	source, err := serviceReleaseSource(env, platform, env.goarch, currentVersion)
	if err != nil {
		return operationalError(stderr, err)
	}

	prepCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if tag == "" {
		checkCtx, cancelCheck := context.WithTimeout(prepCtx, serviceUpdateCheckTimeout)
		releases, err := source.List(checkCtx)
		cancelCheck()
		if err != nil {
			return operationalError(stderr, fmt.Errorf("checking latest release: %w", err))
		}
		var newest *appupdate.ReleaseSummary
		for i := range releases {
			if releases[i].IsLatest {
				newest = &releases[i]
				break
			}
		}
		if newest == nil {
			return operationalError(stderr, fmt.Errorf("no published release has an installable artifact for %s/%s", platform, env.goarch))
		}
		if newest.IsCurrent {
			return succeed(stdout, stderr, fmt.Sprintf(
				"Agent Overflow service is already on the latest version (%s). Pass --version %s to reinstall or replace the supervisor.\n",
				currentVersion, newest.Tag))
		}
		if newest.IsOlder {
			return succeed(stdout, stderr, fmt.Sprintf(
				"Agent Overflow service is running %s, which is ahead of the latest published release (%s). Pass --version %s to downgrade explicitly.\n",
				currentVersion, newest.Tag, newest.Tag))
		}
		tag = newest.Tag
	}

	if err := os.MkdirAll(layout.Root(), 0o700); err != nil {
		return operationalError(stderr, fmt.Errorf("preparing download directory: %w", err))
	}
	file, err := os.CreateTemp(layout.Root(), "download-*")
	if err != nil {
		return operationalError(stderr, fmt.Errorf("preparing download: %w", err))
	}
	downloaded := file.Name()
	defer func() {
		if rmErr := os.Remove(downloaded); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			_, _ = fmt.Fprintf(stderr, "agent-overflow service: warning: could not remove download %s: %v\n", downloaded, rmErr)
		}
	}()
	if err := file.Chmod(0o700); err != nil {
		return operationalError(stderr, fmt.Errorf("preparing download: %w", errors.Join(err, file.Close())))
	}

	_, _ = fmt.Fprintf(stderr, "Downloading %s...\n", tag)
	downloadCtx, cancelDownload := context.WithTimeout(prepCtx, serviceUpdateDownloadTimeout)
	defer cancelDownload()
	resolved, err := source.Fetch(downloadCtx, tag, file, nil)
	if closeErr := file.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		return operationalError(stderr, fmt.Errorf("downloading %s: %w", tag, err))
	}

	artifact, err := supervise.PrepareArtifact(downloadCtx, downloaded, resolved.AssetName, resolved.Digest)
	if err != nil {
		return operationalError(stderr, fmt.Errorf("preparing %s: %w", resolved.AssetName, err))
	}
	defer artifact.Close()

	answer, err := servicePreflight(artifact.Binary, env.runner)
	if err != nil {
		return operationalError(stderr, err)
	}
	if err := supervise.ValidVersion(answer.Version); err != nil {
		return fail(stderr, exitError, fmt.Sprintf("agent-overflow service: %s reports version %q, which cannot name a directory: %v\n",
			resolved.AssetName, answer.Version, err))
	}

	prepared, err := artifact.PrepareInstall(downloadCtx, config.Executable, env.goos, env.desktopFiles)
	if err != nil {
		return operationalError(stderr, err)
	}
	defer func() {
		if closeErr := prepared.Close(); closeErr != nil {
			_, _ = fmt.Fprintf(stderr, "agent-overflow service: warning: %v\n", closeErr)
		}
	}()

	// Check whether Ctrl-C arrived before cutting over. Leave signal
	// interception active via defer stopSignals() through the brief
	// stop/stage/publish/save/start cutover (which uses non-canceled contexts)
	// so SIGINT cannot abruptly terminate the process mid-cutover and leak
	// deferred cleanup.
	if err := prepCtx.Err(); err != nil {
		return operationalError(stderr, fmt.Errorf("update canceled before stopping the service: %w", err))
	}

	if err := manager.Stop(context.Background()); err != nil {
		return operationalError(stderr, err)
	}
	if err := artifact.Stage(layout, answer.Version); err != nil {
		return operationalError(stderr, fmt.Errorf("the service is stopped; staging version %s failed: %w", answer.Version, err))
	}
	if err := prepared.Publish(context.Background(), func(msg string) {
		_, _ = fmt.Fprintf(stderr, "agent-overflow service: warning: %s\n", msg)
	}); err != nil {
		return operationalError(stderr, fmt.Errorf("the service is stopped; replacing supervisor failed: %w", err))
	}
	state, err := supervise.Adopt(answer.Version)
	if err != nil {
		return operationalError(stderr, fmt.Errorf("the service is stopped; adopting version %s failed: %w", answer.Version, err))
	}
	if err := supervise.SaveState(layout, state); err != nil {
		return operationalError(stderr, fmt.Errorf("the service is stopped; saving service state failed: %w", err))
	}
	if err := manager.Start(context.Background()); err != nil {
		return operationalError(stderr, fmt.Errorf("the service is stopped; starting updated service failed: %w", err))
	}

	return succeed(stdout, stderr, fmt.Sprintf("Updated the Agent Overflow service to version %s.\n", answer.Version)+
		fmt.Sprintf("  Release: %s (%s)\n", resolved.Tag, resolved.AssetName)+
		fmt.Sprintf("  Manager: %s\n", manager.Name())+
		fmt.Sprintf("  Staged:  %s\n", filepath.Join(mustVersionDir(layout, answer.Version), supervise.BinaryName))+
		fmt.Sprintf("  Starts:  %s\n", strings.Join(serviceStartCommand(config), " ")))
}

func serviceReleaseSource(env serviceEnv, platform, arch, currentVersion string) (*appupdate.ReleaseSource, error) {
	if env.releaseSource != nil {
		return env.releaseSource(platform, arch, currentVersion)
	}
	if testing.Testing() {
		return nil, errors.New("tests must inject a release source")
	}
	if appupdate.ReleaseProjectLinked() {
		return nil, errors.New(
			"this build updates from a private GitLab release project that requires an authenticated session; " +
				"download the release artifact and run `agent-overflow service update --binary <path>`")
	}
	// No global HTTP client timeout: the same client streams tens of MB, and
	// each phase sets its own context deadline.
	return appupdate.NewReleaseSource(appupdate.Config{
		CurrentVersion: currentVersion,
		Platform:       platform,
		Arch:           arch,
		HTTPClient:     &http.Client{},
	})
}

func canonicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

type onceStringFlag struct {
	value string
	set   bool
}

func (f *onceStringFlag) String() string { return f.value }

func (f *onceStringFlag) Set(value string) error {
	if f.set {
		return errors.New("flag may only be provided once")
	}
	f.value = value
	f.set = true
	return nil
}

type onceBoolFlag struct {
	value bool
	set   bool
}

func (f *onceBoolFlag) String() string { return strconv.FormatBool(f.value) }

func (f *onceBoolFlag) IsBoolFlag() bool { return true }

func (f *onceBoolFlag) Set(value string) error {
	if f.set {
		return errors.New("flag may only be provided once")
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return err
	}
	f.value = parsed
	f.set = true
	return nil
}

// servicePreflight runs the staged binary's own answer through the injected
// Runner, so a `service update` test describes a binary rather than executing
// one — the same posture every other command this host verb runs already has.
func servicePreflight(binary string, runner serviceinstall.Runner) (supervise.Preflight, error) {
	output, code, err := runner.Run(context.Background(), binary, supervise.PreflightSubcommand)
	if err != nil {
		return supervise.Preflight{}, fmt.Errorf("running %s %s: %w", binary, supervise.PreflightSubcommand, err)
	}
	if code != 0 {
		return supervise.Preflight{}, fmt.Errorf(
			"%s %s exited %d, so it is not an Agent Overflow binary this can install%s",
			binary, supervise.PreflightSubcommand, code, indentedDetail(output))
	}
	return supervise.ParsePreflight(output)
}

func indentedDetail(output string) string {
	if strings.TrimSpace(output) == "" {
		return ""
	}
	return ":\n  " + strings.ReplaceAll(strings.TrimSpace(output), "\n", "\n  ")
}

// mustVersionDir is for printing only: the version was validated above, so the
// error branch is unreachable and an empty path is a better outcome than a
// second failure path in the success message.
func mustVersionDir(layout supervise.Layout, version string) string {
	dir, err := layout.VersionDir(version)
	if err != nil {
		return ""
	}
	return dir
}

func serviceUninstall(args []string, env serviceEnv, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-overflow service uninstall", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if code, done := parseServiceFlags(flags, args, serviceUninstallUsage, stdout, stderr); done {
		return code
	}

	manager, _, code := serviceManager(env, "", "", stderr)
	if manager == nil {
		return code
	}
	if err := manager.Uninstall(context.Background()); err != nil {
		return operationalError(stderr, err)
	}
	return succeed(stdout, stderr, fmt.Sprintf("Removed the Agent Overflow service (%s).\n", manager.UnitPath())+
		"Nothing else was touched: the config root, its data and its credentials are still there.\n")
}

// serviceStatus exits 1 when the service is not running. That is this CLI's
// documented "the asked-about thing said no", and it is what makes `service
// status` usable in a shell conditional.
func serviceStatus(args []string, env serviceEnv, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent-overflow service status", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	machine := flags.Bool("json", false, "emit one JSON status record")
	if code, done := parseServiceFlags(flags, args, serviceStatusUsage, stdout, stderr); done {
		return code
	}

	manager, _, code := serviceManager(env, "", "", stderr)
	if manager == nil {
		return code
	}
	status, err := manager.Status(context.Background())
	if err != nil {
		return operationalError(stderr, err)
	}

	if *machine {
		// The SSH setup's probe reads this record; the manager's own words
		// (Detail) stay out of it.
		if err := json.NewEncoder(stdout).Encode(struct {
			Manager   string `json:"manager"`
			Installed bool   `json:"installed"`
			Enabled   bool   `json:"enabled"`
			Running   bool   `json:"running"`
		}{status.Manager, status.Installed, status.Enabled, status.Running}); err != nil {
			return operationalError(stderr, err)
		}
	} else {
		running := yesNo(status.Running)
		if status.Detail != "" {
			running += " (" + status.Detail + ")"
		}
		text := fmt.Sprintf("Manager:   %s\nUnit:      %s (%s)\nStarts up: %s\nRunning:   %s\n",
			status.Manager, status.UnitPath, presentAbsent(status.Installed), yesNo(status.Enabled), running)
		if err := writeOutput(stdout, text); err != nil {
			return operationalError(stderr, err)
		}
	}
	if !status.Running {
		return exitFindings
	}
	return exitOK
}

// serviceManager builds the manager for this host, or reports why it cannot
// and returns the exit code to use. A nil manager means "return code".
func serviceManager(env serviceEnv, binary, listen string, stderr io.Writer) (serviceinstall.Manager, serviceinstall.Config, int) {
	config := serviceinstall.Config{
		GOOS:       env.goos,
		Executable: binary,
		ConfigHome: env.configHome,
		UID:        env.uid,
		Listen:     listen,
	}
	if config.Executable == "" {
		if env.executableErr != nil {
			return nil, config, fail(stderr, exitError, fmt.Sprintf("agent-overflow service: cannot find this binary's own path (%v). "+
				"Name it with --binary.\n", env.executableErr))
		}
		config.Executable = env.executable
	}
	if env.homeErr != nil {
		return nil, config, fail(stderr, exitError, fmt.Sprintf("agent-overflow service: cannot find your home directory: %v\n", env.homeErr))
	}
	config.HomeDir = env.home

	manager, err := serviceinstall.New(config, env.runner)
	if err != nil {
		// An unsupported host is not a usage mistake and not a failure of
		// this machine: it is an answer. It still exits non-zero, because a
		// script that asked for a service did not get one.
		code := exitError
		if errors.Is(err, serviceinstall.ErrUnsupported) {
			code = exitFindings
		}
		return nil, config, fail(stderr, code, fmt.Sprintf("agent-overflow service: %v\n", err))
	}
	return manager, config, exitOK
}

// serviceStartCommand is what the unit runs, for printing back to a person.
// The verb comes from serviceinstall rather than a literal, so this cannot
// print one thing while the unit file says another.
func serviceStartCommand(config serviceinstall.Config) []string {
	args := []string{config.Executable, serviceinstall.SuperviseVerb}
	if config.Listen != "" {
		args = append(args, "--listen", config.Listen)
	}
	return args
}

// parseServiceFlags folds the shared parse/help/positional handling. done
// reports whether the caller should return code immediately.
func parseServiceFlags(flags *flag.FlagSet, args []string, usage string, stdout, stderr io.Writer) (int, bool) {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if writeErr := writeOutput(stdout, usage); writeErr != nil {
				return operationalError(stderr, writeErr), true
			}
			return exitOK, true
		}
		return fail(stderr, exitError, fmt.Sprintf("%s: %v\n", flags.Name(), err)+usage), true
	}
	if flags.NArg() != 0 {
		return fail(stderr, exitError, fmt.Sprintf("%s: unexpected positional arguments\n", flags.Name())+usage), true
	}
	return exitOK, false
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func presentAbsent(value bool) string {
	if value {
		return "installed"
	}
	return "not installed"
}
