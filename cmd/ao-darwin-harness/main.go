//go:build darwin

// ao-darwin-harness creates a uniquely identified app bundle for one
// windowed harness run, then replaces itself with the copied executable.
// The replacement process verifies that its bundle id matches the root and
// nonce before Wails is initialized.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"agent-overflow/internal/harness/darwinbundle"
	"agent-overflow/internal/harness/instanceinfo"
	"agent-overflow/internal/harnessclient"
)

const runNonceEnv = "AO_HARNESS_BUNDLE_NONCE"
const expectedBundleIDEnv = "AO_EXPECTED_BUNDLE_ID"
const disclaimResponsibilityEnv = "AO_HARNESS_DISCLAIM_RESPONSIBILITY"
const supervisedPollInterval = 250 * time.Millisecond

func main() {
	flags := flag.NewFlagSet("ao-darwin-harness", flag.ExitOnError)
	binary := flags.String("binary", "", "path to the raw Agent Overflow executable")
	dataRoot := flags.String("data-root", "", "isolated harness data root")
	plist := flags.String("plist", "build/darwin/Info.dev.plist", "Info.plist template")
	driver := flags.String("driver", "", "path to the ao-harness driver")
	mockProvider := flags.String("mock-provider", "", "path to ao-mockprovider (default: beside --binary)")
	mockForge := flags.String("mock-forge", "", "path to ao-mockforge, the fake gh and glab (default: beside --binary when present)")
	memoryLimit := flags.Uint64("memory-limit-bytes", 0, "the run's memory limit, passed to `ao-harness up` (default: up's default)")
	if err := flags.Parse(os.Args[1:]); err != nil {
		fatal(err)
	}
	backendArgs := flags.Args()
	if len(backendArgs) == 0 {
		fatal(fmt.Errorf("arguments after -- are required"))
	}
	if strings.TrimSpace(*driver) == "" {
		fatal(fmt.Errorf("--driver is required"))
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		fatal(fmt.Errorf("generate run nonce: %w", err))
	}
	nonce := hex.EncodeToString(nonceBytes)
	appPath, err := darwinbundle.Create(*binary, *dataRoot, *plist, nonce)
	if err != nil {
		fatal(err)
	}
	executable := appPath + "/Contents/MacOS/agent-overflow"
	resolvedMock := strings.TrimSpace(*mockProvider)
	if resolvedMock == "" {
		resolvedMock = filepath.Join(filepath.Dir(*binary), "ao-mockprovider")
	}
	// The backend runs from inside the generated bundle, so it cannot find
	// ao-mockforge beside itself. Pass the sibling of --binary when it
	// exists; without one the backend runs with forge CLIs disabled.
	resolvedForge := strings.TrimSpace(*mockForge)
	if resolvedForge == "" {
		if sibling := filepath.Join(filepath.Dir(*binary), "ao-mockforge"); fileExists(sibling) {
			resolvedForge = sibling
		}
	}
	upArgs, err := supervisedUpArgs(backendArgs, executable, *dataRoot, resolvedMock, resolvedForge, *memoryLimit)
	if err != nil {
		fatal(err)
	}
	env := append([]string{}, os.Environ()...)
	env = append(env, runNonceEnv+"="+nonce, expectedBundleIDEnv+"="+darwinbundle.BundleID(*dataRoot, nonce), disclaimResponsibilityEnv+"=1")
	runErr := runSupervised(*driver, upArgs, env, *dataRoot)
	cleanupErr := darwinbundle.Cleanup(*dataRoot, appPath)
	if err := errors.Join(runErr, cleanupErr); err != nil {
		fatal(err)
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func supervisedUpArgs(backendArgs []string, executable, dataRoot, mockProvider, mockForge string, memoryLimit uint64) ([]string, error) {
	soak := slices.Contains(backendArgs, "--soak")
	autopilot := slices.Contains(backendArgs, "--autopilot")
	foreground := slices.Contains(backendArgs, "--foreground")
	for _, arg := range backendArgs {
		switch arg {
		case "--harness", "--soak", "--autopilot", "--window", "--foreground":
		default:
			return nil, fmt.Errorf("unsupported window backend argument %q", arg)
		}
	}
	if !soak && !slices.Contains(backendArgs, "--harness") {
		return nil, errors.New("window backend arguments must select --harness or --soak")
	}
	if autopilot && !soak {
		return nil, errors.New("--autopilot requires --soak")
	}
	args := []string{"up", "--window", "--binary", executable, "--data-dir", dataRoot}
	// Without --foreground the window opens invisible and never takes
	// focus (docs/architecture/agent-harness.md, windowed mode).
	if foreground {
		args = append(args, "--foreground")
	}
	if strings.TrimSpace(mockProvider) != "" {
		args = append(args, "--mock-provider", mockProvider)
	}
	if strings.TrimSpace(mockForge) != "" {
		args = append(args, "--mock-forge", mockForge)
	}
	if memoryLimit > 0 {
		args = append(args, "--memory-limit-bytes", strconv.FormatUint(memoryLimit, 10))
	}
	if soak {
		args = append(args, "--soak")
	}
	if autopilot {
		args = append(args, "--autopilot")
	}
	return args, nil
}

func runSupervised(driver string, upArgs []string, env []string, dataRoot string) error {
	ctx, stop := signalContext()
	defer stop()
	cmd := exec.CommandContext(ctx, driver, upArgs...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return stopSupervised(driver, dataRoot)
		}
		return fmt.Errorf("start supervised harness: %w", err)
	}
	root, err := instanceinfo.CanonicalPath(dataRoot)
	if err != nil {
		return fmt.Errorf("canonicalize supervised data root: %w", err)
	}
	dataDir := filepath.Join(root, "agent-overflow")
	bs, err := harnessclient.ReadInstanceFile(dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The backend already exited cleanly before supervision began.
			return nil
		}
		if ctx.Err() != nil {
			return stopSupervised(driver, dataRoot)
		}
		return fmt.Errorf("read supervised harness instance: %w", err)
	}
	if err := bs.ValidateFor(root, dataDir); err != nil {
		if ctx.Err() != nil {
			return stopSupervised(driver, dataRoot)
		}
		return fmt.Errorf("validate supervised harness instance: %w", err)
	}
	if bs.PID <= 0 || bs.ProcessStartTime == "" {
		return fmt.Errorf("supervised harness instance is missing process identity (pid=%d)", bs.PID)
	}
	waitErr := waitSupervisedProcess(ctx, bs.PID, bs.ProcessStartTime, supervisedPollInterval, instanceinfo.ProcessStart)
	if ctx.Err() != nil {
		if stopErr := stopSupervised(driver, dataRoot); stopErr != nil {
			return stopErr
		}
		return nil
	}
	return waitErr
}

// waitSupervisedProcess waits until the backend identified by (pid, birth)
// exits or ctx is cancelled, using kernel process-start queries instead of
// polling the backend over WebSocket.
func waitSupervisedProcess(
	ctx context.Context,
	pid int,
	birth string,
	pollInterval time.Duration,
	processStart func(int) (string, bool, error),
) error {
	if pollInterval <= 0 {
		pollInterval = supervisedPollInterval
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		start, alive, err := processStart(pid)
		if err != nil {
			return fmt.Errorf("check supervised harness process %d: %w", pid, err)
		}
		if !alive || start != birth {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func stopSupervised(driver, dataRoot string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, driver, "down", "--instance", dataRoot)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("stop supervised harness: %w", err)
	}
	return nil
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "darwin harness:", err)
	os.Exit(2)
}
